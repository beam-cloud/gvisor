// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package pgalloc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"runtime"
	"sort"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/memutil"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/state/stateio"
	"gvisor.dev/gvisor/pkg/sync"
)

// newSaveTestMemoryFileWithOpts returns a MemoryFile backed by a memfd.
func newSaveTestMemoryFileWithOpts(t *testing.T, opts MemoryFileOpts) *MemoryFile {
	t.Helper()
	fd, err := memutil.CreateMemFD("pgalloc-save-test", 0)
	if err != nil {
		t.Fatalf("CreateMemFD: %v", err)
	}
	file := os.NewFile(uintptr(fd), "pgalloc-save-test")
	opts.DelayedEviction = DelayedEvictionDisabled
	opts.DisableMemoryAccounting = true
	f, err := NewMemoryFile(file, opts)
	if err != nil {
		file.Close()
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(f.Destroy)
	return f
}

// newSaveTestMemoryFile returns a MemoryFile backed by a memfd.
func newSaveTestMemoryFile(t *testing.T) *MemoryFile {
	t.Helper()
	return newSaveTestMemoryFileWithOpts(t, MemoryFileOpts{})
}

// bgTestWriter is a stateio.AsyncOffsetWriter that keeps the file in memory.
// Like a slow disk, it does nothing with a write until Wait is called, and
// Wait can be made to block.
type bgTestWriter struct {
	stateio.NoRegisterClientFD

	maxWriteBytes uint64
	maxRanges     int
	maxParallel   int

	mu sync.Mutex

	// data is the content of the file. written[i] is true if page i of the
	// file has been written.
	data    []byte
	written []bool

	// off is the offset of the next appending write.
	off int64

	pending []bgTestWrite

	// executedBytes is the number of bytes written so far. Once it is at
	// least blockAfter, Wait waits for gate to be closed before writing more,
	// if gate is not nil.
	executedBytes uint64
	blockAfter    uint64
	gate          chan struct{}

	// blocked is closed when Wait first waits for gate. It is replaced when
	// gate is.
	blocked chan struct{}

	// order holds the offset of each write, in the order in which they were
	// executed.
	order []int64

	// If failOff is not negative, the write that includes that offset fails.
	failOff int64

	// errs are violations of the stateio.AsyncOffsetWriter contract.
	errs []error

	closed    bool
	finalized bool
}

type bgTestWrite struct {
	id   int
	off  int64
	srcs [][]byte
}

func newBGTestWriter(maxWritePages, maxRanges, maxParallel int) *bgTestWriter {
	return &bgTestWriter{
		maxWriteBytes: uint64(maxWritePages) * uint64(hostarch.PageSize),
		maxRanges:     maxRanges,
		maxParallel:   maxParallel,
		blocked:       make(chan struct{}),
		failOff:       -1,
	}
}

// blockAfterBytes makes Wait block, once n bytes have been written, until the
// returned function is called.
func (w *bgTestWriter) blockAfterBytes(n uint64) (unblock func()) {
	gate := make(chan struct{})
	w.mu.Lock()
	w.blockAfter = n
	w.gate = gate
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.gate != nil {
			close(w.gate)
			w.gate = nil
		}
	}
}

// blockAfterMoreBytes lets a Wait that is blocked continue, and makes Wait
// block again once n more bytes have been written than were when Wait
// blocked.
//
// Preconditions: blockAfterBytes has been called, and the function that it
// returned has not.
func (w *bgTestWriter) blockAfterMoreBytes(n uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	close(w.gate)
	w.gate = make(chan struct{})
	w.blocked = make(chan struct{})
	w.blockAfter = w.executedBytes + n
}

func (w *bgTestWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	return nil
}

func (w *bgTestWriter) MaxWriteBytes() uint64 { return w.maxWriteBytes }
func (w *bgTestWriter) MaxRanges() int        { return w.maxRanges }
func (w *bgTestWriter) MaxParallel() int      { return w.maxParallel }

func (w *bgTestWriter) add(id int, off int64, srcs [][]byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.finalized {
		w.errs = append(w.errs, fmt.Errorf("write at %#x after close or finalize", off))
	}
	for _, p := range w.pending {
		if p.id == id {
			w.errs = append(w.errs, fmt.Errorf("write ID %d reused while in flight", id))
		}
	}
	w.pending = append(w.pending, bgTestWrite{id: id, off: off, srcs: srcs})
}

func (w *bgTestWriter) AddWrite(id int, _ stateio.SourceFile, _ memmap.FileRange, srcMap []byte) {
	off := w.off
	w.off += int64(len(srcMap))
	w.add(id, off, [][]byte{srcMap})
}

func (w *bgTestWriter) AddWritev(id int, total uint64, _ stateio.SourceFile, _ []memmap.FileRange, srcMaps []unix.Iovec) {
	off := w.off
	w.off += int64(total)
	w.add(id, off, slicesFromIovecs(srcMaps))
}

func (w *bgTestWriter) AddWriteAt(id int, off int64, src []byte) {
	w.add(id, off, [][]byte{src})
}

func (w *bgTestWriter) AddWritevAt(id int, off int64, total uint64, srcs []unix.Iovec) {
	bss := slicesFromIovecs(srcs)
	n := uint64(0)
	for _, bs := range bss {
		n += uint64(len(bs))
	}
	if n != total {
		w.mu.Lock()
		w.errs = append(w.errs, fmt.Errorf("vectored write at %#x has total %d, but its sources hold %d bytes", off, total, n))
		w.mu.Unlock()
	}
	w.add(id, off, bss)
}

func slicesFromIovecs(iovs []unix.Iovec) [][]byte {
	bss := make([][]byte, 0, len(iovs))
	for _, iov := range iovs {
		bss = append(bss, stateio.SliceFromIovec(iov))
	}
	return bss
}

func (w *bgTestWriter) Wait(cs []stateio.Completion, minCompletions int) ([]stateio.Completion, error) {
	w.mu.Lock()
	for w.gate != nil && w.executedBytes >= w.blockAfter {
		gate := w.gate
		select {
		case <-w.blocked:
		default:
			close(w.blocked)
		}
		w.mu.Unlock()
		<-gate
		w.mu.Lock()
	}
	defer w.mu.Unlock()
	if len(w.pending) < minCompletions {
		w.errs = append(w.errs, fmt.Errorf("Wait for %d completions with %d writes in flight", minCompletions, len(w.pending)))
	}
	pageSize := int64(hostarch.PageSize)
	for _, p := range w.pending {
		n := int64(0)
		for _, src := range p.srcs {
			n += int64(len(src))
		}
		if p.off%pageSize != 0 || n%pageSize != 0 || n == 0 || uint64(n) > w.maxWriteBytes || len(p.srcs) > w.maxRanges {
			w.errs = append(w.errs, fmt.Errorf("invalid write of %d bytes in %d ranges at %#x", n, len(p.srcs), p.off))
		}
		if w.failOff >= p.off && w.failOff < p.off+n {
			cs = append(cs, stateio.Completion{ID: p.id, Err: unix.EIO})
			continue
		}
		if end := p.off + n; end > int64(len(w.data)) {
			w.data = append(w.data, make([]byte, end-int64(len(w.data)))...)
			w.written = append(w.written, make([]bool, end/pageSize-int64(len(w.written)))...)
		}
		for pg := p.off / pageSize; pg < (p.off+n)/pageSize; pg++ {
			if w.written[pg] {
				w.errs = append(w.errs, fmt.Errorf("page at %#x written twice", pg*pageSize))
			}
			w.written[pg] = true
		}
		off := p.off
		for _, src := range p.srcs {
			off += int64(copy(w.data[off:], src))
		}
		w.executedBytes += uint64(n)
		w.order = append(w.order, p.off)
		cs = append(cs, stateio.Completion{ID: p.id, N: uint64(n)})
	}
	w.pending = w.pending[:0]
	return cs, nil
}

func (w *bgTestWriter) Reserve(n uint64) {}

func (w *bgTestWriter) Finalize() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) != 0 {
		w.errs = append(w.errs, fmt.Errorf("Finalize with %d writes in flight", len(w.pending)))
	}
	for pg, written := range w.written {
		if !written {
			w.errs = append(w.errs, fmt.Errorf("Finalize with a hole at %#x", pg*int(hostarch.PageSize)))
			break
		}
	}
	w.finalized = true
	return nil
}

// result returns the content of the file, which must have been written
// according to the rules for stateio.AsyncOffsetWriter.
func (w *bgTestWriter) result(t *testing.T, wantFinalized bool) []byte {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, err := range w.errs {
		t.Errorf("pages file writer misused: %v", err)
	}
	if !w.closed {
		t.Errorf("pages file writer was not closed")
	}
	if w.finalized != wantFinalized {
		t.Errorf("pages file writer finalized: got %t, want %t", w.finalized, wantFinalized)
	}
	return w.data
}

// bgTestPages is a set of allocations whose contents the test knows.
type bgTestPages struct {
	t   *testing.T
	f   *MemoryFile
	rng *rand.Rand

	// frs are the allocations on which the test holds a reference.
	frs []memmap.FileRange
}

func newBGTestPages(t *testing.T, f *MemoryFile) *bgTestPages {
	return &bgTestPages{t: t, f: f, rng: rand.New(rand.NewSource(1))}
}

func (p *bgTestPages) allocate(pages int, opts AllocOpts) memmap.FileRange {
	p.t.Helper()
	fr, err := p.f.Allocate(uint64(pages)*uint64(hostarch.PageSize), opts)
	if err != nil {
		p.t.Fatalf("Allocate(%d pages, %+v): %v", pages, opts, err)
	}
	p.frs = append(p.frs, fr)
	return fr
}

// fill writes random bytes to each page in fr, except that it leaves a page
// zero-filled with probability zeroProb.
func (p *bgTestPages) fill(fr memmap.FileRange, zeroProb float64) {
	p.t.Helper()
	buf := make([]byte, hostarch.PageSize)
	for off := fr.Start; off < fr.End; off += uint64(hostarch.PageSize) {
		if p.rng.Float64() < zeroProb {
			continue
		}
		p.rng.Read(buf)
		buf[0] |= 1 // never a zero page
		if _, err := unix.Pwrite(p.f.FD(), buf, int64(off)); err != nil {
			p.t.Fatalf("Pwrite: %v", err)
		}
	}
}

func (p *bgTestPages) read(fr memmap.FileRange) []byte {
	p.t.Helper()
	buf := make([]byte, fr.Length())
	if _, err := unix.Pread(p.f.FD(), buf, int64(fr.Start)); err != nil {
		p.t.Fatalf("Pread: %v", err)
	}
	return buf
}

// nonZeroBytes returns the number of bytes in pages of fr that are not
// zero-filled, which are those that a save writes.
func (p *bgTestPages) nonZeroBytes(fr memmap.FileRange) uint64 {
	p.t.Helper()
	zero := make([]byte, hostarch.PageSize)
	buf := p.read(fr)
	n := uint64(0)
	for off := 0; off < len(buf); off += int(hostarch.PageSize) {
		if !bytes.Equal(buf[off:off+int(hostarch.PageSize)], zero) {
			n += uint64(hostarch.PageSize)
		}
	}
	return n
}

// free drops the test's reference on fr, which must be one of p.frs.
func (p *bgTestPages) free(fr memmap.FileRange) {
	p.t.Helper()
	for i, have := range p.frs {
		if have == fr {
			p.frs = append(p.frs[:i], p.frs[i+1:]...)
			p.f.DecRef(fr)
			return
		}
	}
	p.t.Fatalf("free of unknown allocation %v", fr)
}

// replace does what an application's write to pages that a save holds does:
// it copies fr to a new allocation, drops the reference on fr, and returns
// the new allocation.
func (p *bgTestPages) replace(fr memmap.FileRange) memmap.FileRange {
	p.t.Helper()
	old := p.read(fr)
	nfr, err := p.f.Allocate(fr.Length(), AllocOpts{Mode: AllocateUncommitted, ReplacesSaveHeld: true})
	if err != nil {
		p.t.Fatalf("Allocate replacement for %v: %v", fr, err)
	}
	if _, err := unix.Pwrite(p.f.FD(), old, int64(nfr.Start)); err != nil {
		p.t.Fatalf("Pwrite: %v", err)
	}
	p.frs = append(p.frs, nfr)
	p.free(fr)
	return nfr
}

// allocateFilledPages allocates n single pages, fills them, and returns them
// in increasing order of offset, which is the order in which a save writes
// them.
func (p *bgTestPages) allocateFilledPages(n int) []memmap.FileRange {
	p.t.Helper()
	var frs []memmap.FileRange
	for i := 0; i < n; i++ {
		fr := p.allocate(1, AllocOpts{Mode: AllocateUncommitted})
		p.fill(fr, 0)
		frs = append(frs, fr)
	}
	sort.Slice(frs, func(i, j int) bool { return frs[i].Start < frs[j].Start })
	return frs
}

func (p *bgTestPages) freeAll() {
	for len(p.frs) != 0 {
		p.free(p.frs[0])
	}
}

func waitForNoWaste(f *MemoryFile) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for f.haveWaste {
		f.mu.Unlock()
		runtime.Gosched()
		f.mu.Lock()
	}
}

// heldRanges returns the pages in f that a background page save holds.
func heldRanges(f *MemoryFile) []memmap.FileRange {
	var frs []memmap.FileRange
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, unfree := range []*unfreeSet{&f.unfreeSmall, &f.unfreeHuge} {
		for ufseg := unfree.FirstSegment(); ufseg.Ok(); ufseg = ufseg.NextSegment() {
			if ufseg.ValuePtr().held {
				frs = append(frs, ufseg.Range())
			}
		}
	}
	return frs
}

func saveHoldsState(f *MemoryFile) (held, orphans uint64, canceled, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saveHolds == nil {
		return 0, 0, false, false
	}
	return f.saveHolds.heldBytes, f.saveHolds.orphanBytes, f.saveHolds.canceled, true
}

func allocatedBytes(f *MemoryFile) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.allocatedBytes
}

// ordinarySave saves f as a save that keeps the application stopped does.
func ordinarySave(t *testing.T, f *MemoryFile) (metadata, pages []byte) {
	t.Helper()
	w := newBGTestWriter(4, 3, 2)
	var md bytes.Buffer
	saveDone := make(chan error, 1)
	apfs, err := StartAsyncPagesFileSave(w, func(err error) { saveDone <- err })
	if err != nil {
		t.Fatalf("StartAsyncPagesFileSave: %v", err)
	}
	saveErr := f.SaveTo(context.Background(), &md, &SaveOpts{PagesFile: apfs})
	apfs.MemoryFilesDone()
	asyncErr := <-saveDone
	if saveErr != nil {
		t.Fatalf("SaveTo: %v", saveErr)
	}
	if asyncErr != nil {
		t.Fatalf("asynchronous page save: %v", asyncErr)
	}
	return md.Bytes(), w.result(t, true /* wantFinalized */)
}

// beginBackgroundSave saves everything but the pages of f to the returned
// metadata, and returns the save, for which BeginHolds has been called.
func beginBackgroundSave(t *testing.T, f *MemoryFile, w stateio.AsyncWriter, maxOrphanBytes uint64) (*AsyncPagesFileSave, []byte) {
	t.Helper()
	apfs, err := NewBackgroundPagesFileSave(w)
	if err != nil {
		t.Fatalf("NewBackgroundPagesFileSave: %v", err)
	}
	var md bytes.Buffer
	if err := f.SaveTo(context.Background(), &md, &SaveOpts{PagesFile: apfs}); err != nil {
		apfs.Abort()
		t.Fatalf("SaveTo: %v", err)
	}
	if err := apfs.BeginHolds(f, maxOrphanBytes); err != nil {
		apfs.Abort()
		t.Fatalf("BeginHolds: %v", err)
	}
	return apfs, md.Bytes()
}

func waitDone(t *testing.T, apfs *AsyncPagesFileSave) {
	t.Helper()
	select {
	case <-apfs.Done():
	case <-time.After(30 * time.Second):
		t.Fatalf("background page save did not end")
	}
}

func waitBlocked(t *testing.T, w *bgTestWriter) {
	t.Helper()
	w.mu.Lock()
	blocked := w.blocked
	w.mu.Unlock()
	select {
	case <-blocked:
	case <-time.After(30 * time.Second):
		t.Fatalf("background page save did not reach the point at which its writes wait")
	}
}

// writtenBytes returns the number of bytes in the pages of the pages file
// range [off, off+n) that have been written.
func (w *bgTestWriter) writtenBytes(off, n uint64) uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	pageSize := uint64(hostarch.PageSize)
	written := uint64(0)
	for pg := off / pageSize; pg < (off+n)/pageSize; pg++ {
		if pg < uint64(len(w.written)) && w.written[pg] {
			written += pageSize
		}
	}
	return written
}

// TestBackgroundSaveMatchesOrdinarySave checks that a background save writes
// what an ordinary save of the same MemoryFile writes, whatever the
// application does to its memory after it resumes, and that the result
// restores to the memory as it was when the application was stopped.
func TestBackgroundSaveMatchesOrdinarySave(t *testing.T) {
	for _, tc := range []struct {
		name  string
		huge  bool
		limit uint64
	}{
		{name: "small pages"},
		{name: "huge pages", huge: true},
		{name: "memory limit", limit: 1 << 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSaveTestMemoryFileWithOpts(t, MemoryFileOpts{
				ExpectHugepages:      tc.huge,
				MemoryLimit:          tc.limit,
				DisableIMAWorkAround: true,
			})
			p := newBGTestPages(t, f)
			defer p.freeAll()

			// Lay out allocations of various sizes with gaps between them,
			// about a quarter of whose pages are zero-filled.
			opts := AllocOpts{Mode: AllocateUncommitted, Huge: tc.huge}
			pagesPerHuge := int(hostarch.HugePageSize / hostarch.PageSize)
			var all []memmap.FileRange
			for i := 0; i < 24; i++ {
				n := 1 + p.rng.Intn(8)
				if tc.huge {
					n = pagesPerHuge * (1 + i%2)
				}
				fr := p.allocate(n, opts)
				if tc.huge {
					// Only write to a few pages of each huge page.
					for j := 0; j < 12; j++ {
						start := fr.Start + uint64(p.rng.Intn(n))*uint64(hostarch.PageSize)
						p.fill(memmap.FileRange{start, start + uint64(hostarch.PageSize)}, 0)
					}
				} else {
					p.fill(fr, 0.25)
				}
				all = append(all, fr)
			}
			var live []memmap.FileRange
			for i, fr := range all {
				if i%5 == 4 {
					p.free(fr)
				} else {
					live = append(live, fr)
				}
			}
			waitForNoWaste(f)

			// The first save changes what the MemoryFile knows about which
			// pages are committed, and so what later saves write as metadata.
			ordinarySave(t, f)
			wantMetadata, wantPages := ordinarySave(t, f)
			if len(wantPages) == 0 {
				t.Fatalf("ordinary save wrote no pages")
			}
			before := make(map[memmap.FileRange][]byte)
			for _, fr := range live {
				before[fr] = p.read(fr)
			}

			// Save again, holding two in three allocations, the first of
			// them only in part.
			w := newBGTestWriter(4, 3, 2)
			apfs, metadata := beginBackgroundSave(t, f, w, NoOrphanLimit)
			var held, unheld []memmap.FileRange
			for i, fr := range live {
				switch {
				case i%3 == 0:
					unheld = append(unheld, fr)
				case len(held) == 0 && fr.Length() >= 2*uint64(hostarch.PageSize):
					mid := fr.Start + hostarch.PageRoundDown(fr.Length()/2)
					apfs.Hold(memmap.FileRange{fr.Start, mid})
					held = append(held, memmap.FileRange{fr.Start, mid})
					unheld = append(unheld, memmap.FileRange{mid, fr.End})
				default:
					apfs.Hold(fr)
					held = append(held, fr)
				}
			}
			// Holding pages again, as happens when two address spaces map
			// them, changes nothing.
			apfs.Hold(held[len(held)-1])
			var wantStopped, wantBackground uint64
			for _, fr := range unheld {
				wantStopped += p.nonZeroBytes(fr)
			}
			for _, fr := range held {
				wantBackground += p.nonZeroBytes(fr)
			}
			if wantStopped == 0 || wantBackground == 0 {
				t.Fatalf("test saves %d bytes while stopped and %d bytes in the background, want both to be non-zero", wantStopped, wantBackground)
			}
			unblock := w.blockAfterBytes(wantStopped)
			defer unblock()
			if err := apfs.StartBackground(); err != nil {
				t.Fatalf("StartBackground: %v", err)
			}
			waitBlocked(t, w)
			for _, fr := range unheld {
				if got := f.Sharing(fr); got != NotShared {
					t.Errorf("Sharing(%v) of pages that are not held: got %v, want %v", fr, got, NotShared)
				}
			}
			for _, fr := range held {
				want := SharedWithSave
				if p.nonZeroBytes(fr) == 0 {
					// Pages that aren't saved aren't held.
					want = NotShared
				}
				if got := f.Sharing(fr); got != want {
					t.Errorf("Sharing(%v) of held pages: got %v, want %v", fr, got, want)
				}
			}

			// The application resumes. It may write in place to pages that
			// are not held, and must replace those that are. It may free
			// either.
			for i, fr := range live {
				switch i % 6 {
				case 0, 3:
					// Not held, or held only in part.
					garbage := bytes.Repeat([]byte{0xa5}, int(fr.Length()))
					for _, ufr := range unheld {
						if sub := ufr.Intersect(fr); sub.Length() != 0 {
							if _, err := unix.Pwrite(f.FD(), garbage[:sub.Length()], int64(sub.Start)); err != nil {
								t.Fatalf("Pwrite: %v", err)
							}
						}
					}
				case 1:
					nfr := p.replace(fr)
					if _, err := unix.Pwrite(f.FD(), bytes.Repeat([]byte{0x5a}, int(nfr.Length())), int64(nfr.Start)); err != nil {
						t.Fatalf("Pwrite: %v", err)
					}
				case 2:
					p.free(fr)
				}
			}
			for i := 0; i < 4; i++ {
				n := 3
				if tc.huge {
					n = pagesPerHuge
				}
				nfr := p.allocate(n, opts)
				p.fill(memmap.FileRange{nfr.Start, nfr.Start + 3*uint64(hostarch.PageSize)}, 0)
			}
			if _, orphans, _, ok := saveHoldsState(f); !ok || orphans == 0 {
				t.Errorf("save keeps %d bytes that the application no longer uses (holds present: %t), want more than 0", orphans, ok)
			}

			unblock()
			waitDone(t, apfs)
			if err := apfs.Err(); err != nil {
				t.Fatalf("background page save failed: %v", err)
			}
			pages := w.result(t, true /* wantFinalized */)
			if !bytes.Equal(metadata, wantMetadata) {
				t.Errorf("background save wrote different metadata from an ordinary save")
			}
			if !bytes.Equal(pages, wantPages) {
				t.Errorf("background save wrote different pages from an ordinary save (%d bytes, want %d bytes)", len(pages), len(wantPages))
			}
			stats := apfs.Stats()
			if stats.StoppedBytes != wantStopped || stats.BackgroundBytes != wantBackground {
				t.Errorf("save wrote %d bytes while stopped and %d bytes in the background, want %d and %d", stats.StoppedBytes, stats.BackgroundBytes, wantStopped, wantBackground)
			}
			if stats.PeakOrphanBytes == 0 {
				t.Errorf("save reports that it kept no pages only for itself")
			}
			if frs := heldRanges(f); len(frs) != 0 {
				t.Errorf("pages %v are still held after the save ended", frs)
			}
			if _, _, _, ok := saveHoldsState(f); ok {
				t.Errorf("MemoryFile still has save holds after the save ended")
			}

			// What was saved is the memory as it was when the application
			// was stopped.
			restored := newSaveTestMemoryFileWithOpts(t, MemoryFileOpts{ExpectHugepages: tc.huge})
			loadDone := make(chan error, 1)
			apfl, err := StartAsyncPagesFileLoad(
				stateio.NewIOReader(bytes.NewReader(pages), uint64(hostarch.PageSize), 1 /* maxRanges */, 2 /* maxParallel */),
				func(err error) { loadDone <- err },
				nil,
			)
			if err != nil {
				t.Fatalf("StartAsyncPagesFileLoad: %v", err)
			}
			loadErr := restored.LoadFrom(context.Background(), bytes.NewReader(metadata), &LoadOpts{PagesFile: apfl})
			apfl.MemoryFilesDone()
			if asyncErr := <-loadDone; loadErr != nil || asyncErr != nil {
				t.Fatalf("LoadFrom: %v; asynchronous page load: %v", loadErr, asyncErr)
			}
			rp := &bgTestPages{t: t, f: restored}
			for _, fr := range live {
				if !bytes.Equal(rp.read(fr), before[fr]) {
					t.Errorf("restored pages %v differ from those that were saved", fr)
				}
				restored.DecRef(fr)
			}
		})
	}
}

// TestBackgroundSaveMemoryBudget checks that pages kept only for a background
// save use no more than the memory that the application may use but doesn't,
// plus the save's allowance, and that the save gives way when the application
// needs that memory.
func TestBackgroundSaveMemoryBudget(t *testing.T) {
	page := uint64(hostarch.PageSize)
	const limitPages = 16
	f := newSaveTestMemoryFileWithOpts(t, MemoryFileOpts{
		MemoryLimit:          limitPages * page,
		DisableIMAWorkAround: true,
	})
	p := newBGTestPages(t, f)
	defer func() {
		p.freeAll()
		if got := allocatedBytes(f); got != 0 {
			t.Errorf("%d bytes are still charged to the application after it freed everything", got)
		}
	}()
	opts := AllocOpts{Mode: AllocateUncommitted}
	saved := p.allocateFilledPages(12)
	_, wantPages := ordinarySave(t, f)

	// Hold everything, and allow the save two pages of its own.
	w := newBGTestWriter(1, 1, 2)
	unblock := w.blockAfterBytes(0)
	defer unblock()
	apfs, _ := beginBackgroundSave(t, f, w, 2*page)
	for _, fr := range saved {
		apfs.Hold(fr)
	}
	if err := apfs.StartBackground(); err != nil {
		t.Fatalf("StartBackground: %v", err)
	}
	// The writer now has the first two pages, and waits.
	waitBlocked(t, w)
	check := func(when string, wantHeld, wantOrphans, wantAllocated uint64, wantCanceled bool) {
		t.Helper()
		held, orphans, canceled, ok := saveHoldsState(f)
		if !ok {
			t.Fatalf("%s: MemoryFile has no save holds", when)
		}
		if held != wantHeld*page || orphans != wantOrphans*page || canceled != wantCanceled {
			t.Errorf("%s: save holds %d pages, of which %d only for itself, canceled: %t; want %d, %d, %t", when, held/page, orphans/page, canceled, wantHeld, wantOrphans, wantCanceled)
		}
		if got := allocatedBytes(f); got != wantAllocated*page {
			t.Errorf("%s: %d pages are charged to the application, want %d", when, got/page, wantAllocated)
		}
	}
	check("after resuming", 12, 0, 12, false)

	// The application uses the rest of its memory. That costs the save
	// nothing, since it keeps no pages of its own yet.
	var extra []memmap.FileRange
	for i := 0; i < limitPages-12; i++ {
		extra = append(extra, p.allocate(1, opts))
	}
	if _, err := f.Allocate(page, opts); err != linuxerr.ENOMEM {
		t.Fatalf("Allocate beyond the memory limit: got %v, want %v", err, linuxerr.ENOMEM)
	}
	check("at the memory limit", 12, 0, limitPages, false)

	// Writing to held pages replaces them even at the memory limit, and the
	// pages that were replaced are charged to the save.
	p.replace(saved[11])
	p.replace(saved[10])
	check("after replacing two pages", 12, 2, limitPages, false)

	// Memory that the application gives up is available to the save.
	p.free(extra[0])
	p.replace(saved[9])
	check("after replacing a third page", 12, 3, limitPages-1, false)

	// When the application takes that memory back, the save is canceled, and
	// gives up everything that it isn't writing at that moment.
	p.allocate(1, opts)
	check("after the application needed the memory", 2, 0, limitPages, true)
	if got := f.Sharing(saved[0]); got != SharedWithSave {
		t.Errorf("Sharing of a page that is being written: got %v, want %v", got, SharedWithSave)
	}
	if got := f.Sharing(saved[5]); got != NotShared {
		t.Errorf("Sharing of a page that the canceled save had not begun to write: got %v, want %v", got, NotShared)
	}
	select {
	case <-apfs.Done():
		t.Fatalf("save ended while it was still writing")
	default:
	}

	unblock()
	waitDone(t, apfs)
	if err := apfs.Err(); !errors.Is(err, ErrBackgroundSaveOverBudget) {
		t.Errorf("save ended with %v, want %v", err, ErrBackgroundSaveOverBudget)
	}
	if got := apfs.Stats().PeakOrphanBytes; got != 3*page {
		t.Errorf("save reports keeping at most %d pages only for itself, want 3", got/page)
	}
	if frs := heldRanges(f); len(frs) != 0 {
		t.Errorf("pages %v are still held after the save ended", frs)
	}
	// The pages file is incomplete, but nothing in it is wrong.
	got := w.result(t, false /* wantFinalized */)
	if len(got) > len(wantPages) || !bytes.Equal(got, wantPages[:len(got)]) {
		t.Errorf("canceled save wrote pages that an ordinary save does not")
	}

	// The MemoryFile can be saved again.
	if _, pages := ordinarySave(t, f); len(pages) == 0 {
		t.Errorf("ordinary save after a canceled background save wrote no pages")
	}
}

// TestBackgroundSaveBudgetWithoutMemoryLimit checks that, when the
// application has no memory limit, the application and the pages kept only
// for the save may together use what the application was using when it was
// saved, plus the save's allowance.
func TestBackgroundSaveBudgetWithoutMemoryLimit(t *testing.T) {
	page := uint64(hostarch.PageSize)
	opts := AllocOpts{Mode: AllocateUncommitted}
	type state struct {
		p      *bgTestPages
		saved  []memmap.FileRange // held
		unheld memmap.FileRange   // two pages
	}
	for _, tc := range []struct {
		name         string
		allowance    uint64
		resumed      func(s *state)
		wantCanceled bool
	}{
		{
			name:      "freed pages need no allowance",
			allowance: 0,
			resumed: func(s *state) {
				s.p.free(s.saved[7])
				s.p.free(s.saved[6])
				s.p.free(s.saved[5])
			},
		},
		{
			name:      "replaced pages within allowance",
			allowance: 2 * page,
			resumed: func(s *state) {
				s.p.replace(s.saved[7])
				s.p.replace(s.saved[6])
			},
		},
		{
			name:      "replaced pages over allowance",
			allowance: 2 * page,
			resumed: func(s *state) {
				s.p.replace(s.saved[7])
				s.p.replace(s.saved[6])
				s.p.replace(s.saved[5])
			},
			wantCanceled: true,
		},
		{
			name:      "replaced pages use memory that was freed",
			allowance: page,
			resumed: func(s *state) {
				s.p.free(s.unheld)
				s.p.replace(s.saved[7])
				s.p.replace(s.saved[6])
				s.p.replace(s.saved[5])
			},
		},
		{
			name:      "replaced pages over memory that was freed",
			allowance: page,
			resumed: func(s *state) {
				s.p.free(s.unheld)
				s.p.replace(s.saved[7])
				s.p.replace(s.saved[6])
				s.p.replace(s.saved[5])
				s.p.replace(s.saved[4])
			},
			wantCanceled: true,
		},
		{
			name:      "new memory uses the allowance",
			allowance: 3 * page,
			resumed: func(s *state) {
				s.p.allocate(2, opts)
				s.p.replace(s.saved[7])
				s.p.replace(s.saved[6])
			},
			wantCanceled: true,
		},
		{
			name:      "new memory is not refused",
			allowance: page,
			resumed: func(s *state) {
				s.p.replace(s.saved[7])
				s.p.allocate(4, opts)
			},
			wantCanceled: true,
		},
		{
			name:      "new memory without replaced pages",
			allowance: 0,
			resumed: func(s *state) {
				s.p.allocate(4, opts)
			},
		},
		{
			name:      "no limit",
			allowance: NoOrphanLimit,
			resumed: func(s *state) {
				s.p.allocate(4, opts)
				for _, fr := range s.saved[1:] {
					s.p.replace(fr)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSaveTestMemoryFile(t)
			p := newBGTestPages(t, f)
			defer func() {
				p.freeAll()
				if got := allocatedBytes(f); got != 0 {
					t.Errorf("%d bytes are still counted as in use by the application after it freed everything", got)
				}
			}()
			st := &state{p: p}
			st.saved = p.allocateFilledPages(8)
			st.unheld = p.allocate(2, opts)
			p.fill(st.unheld, 0)
			if got, want := allocatedBytes(f), 10*page; got != want {
				t.Fatalf("%d bytes are counted as in use by the application, want %d", got, want)
			}
			_, wantPages := ordinarySave(t, f)

			w := newBGTestWriter(1, 1, 1)
			unblock := w.blockAfterBytes(st.unheld.Length())
			defer unblock()
			apfs, _ := beginBackgroundSave(t, f, w, tc.allowance)
			for _, fr := range st.saved {
				apfs.Hold(fr)
			}
			if err := apfs.StartBackground(); err != nil {
				t.Fatalf("StartBackground: %v", err)
			}
			// The first held page is being written.
			waitBlocked(t, w)
			tc.resumed(st)
			if _, _, canceled, _ := saveHoldsState(f); canceled != tc.wantCanceled {
				t.Errorf("save canceled: got %t, want %t", canceled, tc.wantCanceled)
			}
			unblock()
			waitDone(t, apfs)
			if frs := heldRanges(f); len(frs) != 0 {
				t.Errorf("pages %v are still held after the save ended", frs)
			}
			if tc.wantCanceled {
				if err := apfs.Err(); !errors.Is(err, ErrBackgroundSaveOverBudget) {
					t.Errorf("save ended with %v, want %v", err, ErrBackgroundSaveOverBudget)
				}
				w.result(t, false /* wantFinalized */)
				return
			}
			if err := apfs.Err(); err != nil {
				t.Fatalf("background page save failed: %v", err)
			}
			if pages := w.result(t, true /* wantFinalized */); !bytes.Equal(pages, wantPages) {
				t.Errorf("background save wrote different pages from an ordinary save")
			}
		})
	}
}

// bgTestOrderedPages allocates n allocations of the given number of pages,
// fills them, and returns them in increasing order of offset together with
// the offset of each in the pages file of a save that writes all of them and
// nothing else.
func bgTestOrderedPages(p *bgTestPages, n, pages int) (frs []memmap.FileRange, offs map[memmap.FileRange]uint64) {
	p.t.Helper()
	for i := 0; i < n; i++ {
		fr := p.allocate(pages, AllocOpts{Mode: AllocateUncommitted})
		p.fill(fr, 0)
		frs = append(frs, fr)
	}
	sort.Slice(frs, func(i, j int) bool { return frs[i].Start < frs[j].Start })
	offs = make(map[memmap.FileRange]uint64)
	off := uint64(0)
	for _, fr := range frs {
		offs[fr] = off
		off += fr.Length()
	}
	return frs, offs
}

// TestBackgroundSaveWritesOrphansFirst checks that pages which the
// application replaces or frees are written before other held pages, so that
// the memory they use is released as fast as it can be written rather than
// when their turn comes.
func TestBackgroundSaveWritesOrphansFirst(t *testing.T) {
	page := uint64(hostarch.PageSize)
	const (
		allocs     = 16
		allocPages = 8
		batchPages = 4 // written in order at a time
	)
	f := newSaveTestMemoryFile(t)
	p := newBGTestPages(t, f)
	defer p.freeAll()
	saved, offs := bgTestOrderedPages(p, allocs, allocPages)
	_, wantPages := ordinarySave(t, f)

	// The save may keep one allocation's worth of pages that the application
	// no longer uses.
	w := newBGTestWriter(1, 1, 1)
	unblock := w.blockAfterBytes(0)
	defer unblock()
	apfs, _ := beginBackgroundSave(t, f, w, allocPages*page)
	apfs.bg.maxInOrderBytes = batchPages * page
	for _, fr := range saved {
		apfs.Hold(fr)
	}
	if err := apfs.StartBackground(); err != nil {
		t.Fatalf("StartBackground: %v", err)
	}
	// The first page is being written, and the rest of the first batch is
	// next.
	waitBlocked(t, w)

	orphans := func() uint64 {
		t.Helper()
		_, orphans, canceled, ok := saveHoldsState(f)
		if !ok || canceled {
			t.Fatalf("save was canceled or has ended (holds present: %t, canceled: %t)", ok, canceled)
		}
		return orphans
	}
	// The application replaces an allocation near the end, which uses up the
	// save's allowance, and whose turn would come last but one.
	first := saved[allocs-2]
	p.replace(first)
	if got := orphans(); got != first.Length() {
		t.Fatalf("save keeps %d bytes that the application no longer uses, want %d", got, first.Length())
	}
	// Once the batch in progress and the replaced pages have been written,
	// the save has given their memory back.
	w.blockAfterMoreBytes(batchPages*page + first.Length())
	waitBlocked(t, w)
	if got := w.writtenBytes(offs[first], first.Length()); got != first.Length() {
		t.Errorf("%d bytes of the replaced pages have been written, want all %d", got, first.Length())
	}
	if got := w.writtenBytes(batchPages*page, offs[first]-batchPages*page); got != 0 {
		t.Errorf("%d bytes of pages that the application still uses were written before those it replaced", got)
	}
	if got := orphans(); got != 0 {
		t.Fatalf("save keeps %d bytes that the application no longer uses after writing them, want 0", got)
	}
	if got := f.Sharing(saved[allocs-1]); got != SharedWithSave {
		t.Errorf("Sharing of pages that have not been written: got %v, want %v", got, SharedWithSave)
	}

	// So the application can replace as much again without the save being
	// canceled: here, the allocations before and after the one that was
	// written early.
	second := []memmap.FileRange{saved[allocs-3], saved[allocs-1]}
	half := allocPages / 2 * page
	p.replace(second[0])
	if got := orphans(); got != second[0].Length() {
		t.Fatalf("save keeps %d bytes that the application no longer uses, want %d", got, second[0].Length())
	}
	// Let the batch in progress and half of the replaced pages be written.
	// Pages that the application frees need no allowance.
	w.blockAfterMoreBytes(batchPages*page + half)
	waitBlocked(t, w)
	p.free(second[1])
	if got, want := orphans(), second[0].Length()-half+second[1].Length(); got != want {
		t.Fatalf("save keeps %d bytes that the application no longer uses, want %d", got, want)
	}

	unblock()
	waitDone(t, apfs)
	if err := apfs.Err(); err != nil {
		t.Fatalf("background page save failed: %v", err)
	}
	if pages := w.result(t, true /* wantFinalized */); !bytes.Equal(pages, wantPages) {
		t.Errorf("background save wrote different pages from an ordinary save")
	}
	stats := apfs.Stats()
	if want := 3 * allocPages * page; stats.OrphanedBytes != want {
		t.Errorf("save reports that the application replaced or freed %d bytes before they were written, want %d", stats.OrphanedBytes, want)
	}
	if want := allocPages*page - half + allocPages*page; stats.PeakOrphanBytes != want {
		t.Errorf("save reports keeping at most %d bytes only for itself, want %d", stats.PeakOrphanBytes, want)
	}
	if frs := heldRanges(f); len(frs) != 0 {
		t.Errorf("pages %v are still held after the save ended", frs)
	}
}

// TestBackgroundSaveCancelWithOrphans checks that a canceled save gives up
// the pages that it was going to write early, at once, as it does those that
// it was going to write in order.
func TestBackgroundSaveCancelWithOrphans(t *testing.T) {
	page := uint64(hostarch.PageSize)
	const (
		allocs     = 8
		allocPages = 4
	)
	f := newSaveTestMemoryFile(t)
	p := newBGTestPages(t, f)
	defer func() {
		p.freeAll()
		if got := allocatedBytes(f); got != 0 {
			t.Errorf("%d bytes are still counted as in use by the application after it freed everything", got)
		}
	}()
	saved, offs := bgTestOrderedPages(p, allocs, allocPages)
	_, wantPages := ordinarySave(t, f)

	w := newBGTestWriter(1, 1, 1)
	unblock := w.blockAfterBytes(0)
	defer unblock()
	apfs, _ := beginBackgroundSave(t, f, w, NoOrphanLimit)
	apfs.bg.maxInOrderBytes = 2 * page
	for _, fr := range saved {
		apfs.Hold(fr)
	}
	if err := apfs.StartBackground(); err != nil {
		t.Fatalf("StartBackground: %v", err)
	}
	waitBlocked(t, w)
	// Two allocations are to be written early. Let the first page of one of
	// them be written, and the second begin to be.
	p.free(saved[5])
	p.replace(saved[3])
	w.blockAfterMoreBytes(2*page + page)
	waitBlocked(t, w)
	if got := w.writtenBytes(offs[saved[5]], saved[5].Length()); got != page {
		t.Fatalf("%d bytes of the pages that were freed first have been written, want %d", got, page)
	}
	if held, orphans, _, _ := saveHoldsState(f); held != (allocs*allocPages-3)*page || orphans != (2*allocPages-1)*page {
		t.Fatalf("save holds %d pages, of which %d only for itself; want %d and %d", held/page, orphans/page, allocs*allocPages-3, 2*allocPages-1)
	}

	errCanceled := errors.New("canceled by test")
	apfs.Cancel(errCanceled)
	// Only the page that is being written is still held.
	if held, orphans, canceled, ok := saveHoldsState(f); !ok || held != page || orphans != page || !canceled {
		t.Errorf("after cancellation, save holds %d pages, of which %d only for itself, canceled: %t (holds present: %t); want 1, 1, true", held/page, orphans/page, canceled, ok)
	}
	for i, fr := range saved {
		if i == 3 || i == 5 {
			continue
		}
		if got := f.Sharing(fr); got != NotShared {
			t.Errorf("Sharing of allocation %d after cancellation: got %v, want %v", i, got, NotShared)
		}
	}
	// Pages that become unused now are not the save's concern.
	p.free(saved[7])
	unblock()
	waitDone(t, apfs)
	if err := apfs.Err(); !errors.Is(err, errCanceled) {
		t.Errorf("save ended with %v, want %v", err, errCanceled)
	}
	if frs := heldRanges(f); len(frs) != 0 {
		t.Errorf("pages %v are still held after the save ended", frs)
	}
	pages := w.result(t, false /* wantFinalized */)
	for _, off := range []uint64{0, page, offs[saved[5]], offs[saved[5]] + page} {
		if uint64(len(pages)) < off+page || !bytes.Equal(pages[off:off+page], wantPages[off:off+page]) {
			t.Errorf("canceled save did not write the page at %#x as an ordinary save does", off)
		}
	}
}

// TestBackgroundSaveCancelTooLate checks that a save which has issued writes
// for all of its pages, and so has nothing to give up, completes when it is
// canceled: its pages file is complete, so it must not be reported as failed,
// nor can it release memory sooner by failing.
func TestBackgroundSaveCancelTooLate(t *testing.T) {
	page := uint64(hostarch.PageSize)
	const allocs = 8
	f := newSaveTestMemoryFile(t)
	p := newBGTestPages(t, f)
	defer p.freeAll()
	saved, _ := bgTestOrderedPages(p, allocs, 1)
	_, wantPages := ordinarySave(t, f)

	// The save may not keep any page that the application replaces.
	w := newBGTestWriter(1, 1, allocs)
	unblock := w.blockAfterBytes(0)
	defer unblock()
	apfs, _ := beginBackgroundSave(t, f, w, 0)
	for _, fr := range saved {
		apfs.Hold(fr)
	}
	if err := apfs.StartBackground(); err != nil {
		t.Fatalf("StartBackground: %v", err)
	}
	waitBlocked(t, w)

	apfs.Cancel(errors.New("canceled by test"))
	// The application replaces a page and frees another, which the save has
	// no memory for.
	p.replace(saved[2])
	p.free(saved[5])
	if held, orphans, canceled, ok := saveHoldsState(f); !ok || held != allocs*page || orphans != 2*page || canceled {
		t.Errorf("while its last writes are in progress, save holds %d pages, of which %d only for itself, canceled: %t (holds present: %t); want %d, 2, false", held/page, orphans/page, canceled, ok, allocs)
	}
	unblock()
	waitDone(t, apfs)
	if err := apfs.Err(); err != nil {
		t.Fatalf("save that had issued all of its writes when it was canceled failed: %v", err)
	}
	if pages := w.result(t, true /* wantFinalized */); !bytes.Equal(pages, wantPages) {
		t.Errorf("background save wrote different pages from an ordinary save")
	}
	if frs := heldRanges(f); len(frs) != 0 {
		t.Errorf("pages %v are still held after the save ended", frs)
	}
	if stats := apfs.Stats(); stats.OrphanedBytes != 2*page || stats.PeakOrphanBytes != 2*page {
		t.Errorf("save reports that the application replaced or freed %d pages, of which it kept %d at a time; want 2 and 2", stats.OrphanedBytes/page, stats.PeakOrphanBytes/page)
	}
}

// TestBackgroundSaveRandom checks background saves against ordinary saves
// while the application replaces and frees held pages at random, the pages
// file is written a few pages at a time, and saves are canceled at random.
func TestBackgroundSaveRandom(t *testing.T) {
	page := uint64(hostarch.PageSize)
	for seed := int64(1); seed <= 40; seed++ {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			f := newSaveTestMemoryFile(t)
			p := newBGTestPages(t, f)
			p.rng = rng
			defer func() {
				p.freeAll()
				if got := allocatedBytes(f); got != 0 {
					t.Errorf("%d bytes are still counted as in use by the application after it freed everything", got)
				}
			}()
			var live []memmap.FileRange
			for i := 0; i < 24; i++ {
				fr := p.allocate(1+rng.Intn(6), AllocOpts{Mode: AllocateUncommitted})
				p.fill(fr, 0.2)
				live = append(live, fr)
			}
			// Leave gaps, so that held pages are in several ranges.
			for i := 0; i < 5; i++ {
				j := rng.Intn(len(live))
				p.free(live[j])
				live = append(live[:j], live[j+1:]...)
			}
			waitForNoWaste(f)
			ordinarySave(t, f)
			_, wantPages := ordinarySave(t, f)

			w := newBGTestWriter(1+rng.Intn(3), 1+rng.Intn(3), 1+rng.Intn(3))
			unblock := w.blockAfterBytes(0)
			defer unblock()
			allowance := uint64(NoOrphanLimit)
			if rng.Intn(3) == 0 {
				allowance = uint64(rng.Intn(12)) * page
			}
			apfs, _ := beginBackgroundSave(t, f, w, allowance)
			apfs.bg.maxInOrderBytes = uint64(1+rng.Intn(4)) * page
			for _, fr := range live {
				// Hold most allocations, some of them in part.
				switch rng.Intn(6) {
				case 0:
				case 1:
					apfs.Hold(memmap.FileRange{fr.Start, fr.Start + page})
				default:
					apfs.Hold(fr)
				}
			}
			started := make(chan error, 1)
			go func() { started <- apfs.StartBackground() }()

			// The application runs once pages that are not held have been
			// written, which is when StartBackground returns.
			resumed := false
			cancelErr := errors.New("canceled by test")
			canceledByTest := false
			for step := 0; step < 60; step++ {
				if !resumed {
					select {
					case err := <-started:
						if err != nil {
							t.Fatalf("StartBackground: %v", err)
						}
						resumed = true
					default:
					}
				}
				switch op := rng.Intn(10); {
				case op < 4:
					// Let some writes complete.
					w.mu.Lock()
					if w.gate != nil {
						close(w.gate)
						w.gate = make(chan struct{})
						w.blocked = make(chan struct{})
						w.blockAfter = w.executedBytes + uint64(1+rng.Intn(8))*page
					}
					w.mu.Unlock()
					runtime.Gosched()
				case !resumed:
					runtime.Gosched()
				case op < 7 && len(live) != 0:
					j := rng.Intn(len(live))
					switch f.Sharing(live[j]) {
					case NotShared:
						// Not held, or already written: the application
						// writes in place.
						p.fill(live[j], 0.2)
					default:
						live[j] = p.replace(live[j])
						p.fill(live[j], 0.2)
					}
				case op < 9 && len(live) != 0:
					j := rng.Intn(len(live))
					p.free(live[j])
					live = append(live[:j], live[j+1:]...)
				case op == 9 && rng.Intn(8) == 0:
					apfs.Cancel(cancelErr)
					canceledByTest = true
				default:
					fr := p.allocate(1+rng.Intn(4), AllocOpts{Mode: AllocateUncommitted})
					p.fill(fr, 0.2)
					live = append(live, fr)
				}
			}
			if !resumed {
				unblock()
				if err := <-started; err != nil {
					t.Fatalf("StartBackground: %v", err)
				}
			}
			unblock()
			waitDone(t, apfs)
			if frs := heldRanges(f); len(frs) != 0 {
				t.Errorf("pages %v are still held after the save ended", frs)
			}
			if _, _, _, ok := saveHoldsState(f); ok {
				t.Errorf("MemoryFile still has save holds after the save ended")
			}
			err := apfs.Err()
			switch {
			case err == nil:
				if pages := w.result(t, true /* wantFinalized */); !bytes.Equal(pages, wantPages) {
					t.Errorf("background save wrote different pages from an ordinary save")
				}
			case errors.Is(err, ErrBackgroundSaveOverBudget) && allowance != NoOrphanLimit, errors.Is(err, cancelErr) && canceledByTest:
				// What was written before the save was canceled is what
				// an ordinary save writes there.
				pages := w.result(t, false /* wantFinalized */)
				if len(pages) > len(wantPages) {
					t.Fatalf("canceled save wrote %d bytes, but an ordinary save writes %d", len(pages), len(wantPages))
				}
				w.mu.Lock()
				for pg, written := range w.written {
					off := pg * int(page)
					if written && !bytes.Equal(pages[off:off+int(page)], wantPages[off:off+int(page)]) {
						t.Errorf("canceled save wrote a page at %#x that differs from an ordinary save", off)
						break
					}
				}
				w.mu.Unlock()
			default:
				t.Errorf("save ended with %v (allowance %d, canceled by test: %t)", err, allowance, canceledByTest)
			}
			// The MemoryFile can be saved again, in either way.
			waitForNoWaste(f)
			ordinarySave(t, f)
			wantMetadata2, wantPages2 := ordinarySave(t, f)
			w2 := newBGTestWriter(2, 2, 2)
			apfs2, metadata2 := beginBackgroundSave(t, f, w2, NoOrphanLimit)
			for _, fr := range live {
				apfs2.Hold(fr)
			}
			if err := apfs2.StartBackground(); err != nil {
				t.Fatalf("second StartBackground: %v", err)
			}
			waitDone(t, apfs2)
			if err := apfs2.Err(); err != nil {
				t.Fatalf("second background page save failed: %v", err)
			}
			if pages2 := w2.result(t, true /* wantFinalized */); !bytes.Equal(metadata2, wantMetadata2) || !bytes.Equal(pages2, wantPages2) {
				t.Errorf("second background save wrote different metadata or pages from an ordinary save")
			}
		})
	}
}

// TestBackgroundSaveCancel checks that a canceled save releases its pages
// without waiting for writes that it has not issued, and reports the reason
// that it was canceled.
func TestBackgroundSaveCancel(t *testing.T) {
	page := uint64(hostarch.PageSize)
	f := newSaveTestMemoryFile(t)
	p := newBGTestPages(t, f)
	defer p.freeAll()
	saved := p.allocateFilledPages(8)
	unheld := p.allocate(2, AllocOpts{Mode: AllocateUncommitted})
	p.fill(unheld, 0)

	w := newBGTestWriter(1, 1, 1)
	unblock := w.blockAfterBytes(unheld.Length())
	defer unblock()
	apfs, _ := beginBackgroundSave(t, f, w, NoOrphanLimit)
	for _, fr := range saved {
		apfs.Hold(fr)
	}
	if err := f.SaveTo(context.Background(), &bytes.Buffer{}, &SaveOpts{}); err == nil {
		t.Errorf("SaveTo succeeded while a background page save held pages")
	}
	if err := apfs.StartBackground(); err != nil {
		t.Fatalf("StartBackground: %v", err)
	}
	waitBlocked(t, w)
	if err := f.SaveTo(context.Background(), &bytes.Buffer{}, &SaveOpts{}); err == nil {
		t.Errorf("SaveTo succeeded while a background page save held pages")
	}
	p.free(saved[7])

	errCanceled := errors.New("canceled by test")
	apfs.Cancel(errCanceled)
	apfs.Cancel(errors.New("canceled again"))
	if held, orphans, canceled, ok := saveHoldsState(f); !ok || held != page || orphans != 0 || !canceled {
		t.Errorf("after cancellation, save holds %d pages, of which %d only for itself, canceled: %t (holds present: %t); want 1, 0, true", held/page, orphans/page, canceled, ok)
	}
	// The page that the save kept only for itself is free again.
	waitForNoWaste(f)
	select {
	case <-apfs.Done():
		t.Fatalf("save ended while it was still writing")
	default:
	}
	unblock()
	waitDone(t, apfs)
	if err := apfs.Err(); !errors.Is(err, errCanceled) {
		t.Errorf("save ended with %v, want %v", err, errCanceled)
	}
	if frs := heldRanges(f); len(frs) != 0 {
		t.Errorf("pages %v are still held after the save ended", frs)
	}
	w.result(t, false /* wantFinalized */)
	// Canceling a save that has ended does nothing.
	apfs.Cancel(errors.New("canceled after the end"))
	if err := apfs.Err(); !errors.Is(err, errCanceled) {
		t.Errorf("after a late cancellation, save reports %v, want %v", err, errCanceled)
	}

	// A later save is unaffected, and is not canceled by the earlier one.
	_, wantPages := ordinarySave(t, f)
	w2 := newBGTestWriter(1, 1, 1)
	apfs2, _ := beginBackgroundSave(t, f, w2, NoOrphanLimit)
	for _, fr := range saved[:7] {
		apfs2.Hold(fr)
	}
	if err := apfs2.StartBackground(); err != nil {
		t.Fatalf("second StartBackground: %v", err)
	}
	apfs.Cancel(errors.New("canceled by the earlier save"))
	waitDone(t, apfs2)
	if err := apfs2.Err(); err != nil {
		t.Fatalf("second background page save failed: %v", err)
	}
	if pages := w2.result(t, true /* wantFinalized */); !bytes.Equal(pages, wantPages) {
		t.Errorf("second background save wrote different pages from an ordinary save")
	}
}

// TestBackgroundSaveAbort checks that a save that is abandoned before it
// starts writing releases its pages.
func TestBackgroundSaveAbort(t *testing.T) {
	f := newSaveTestMemoryFile(t)
	p := newBGTestPages(t, f)
	defer p.freeAll()
	fr := p.allocate(4, AllocOpts{Mode: AllocateUncommitted})
	p.fill(fr, 0)

	// Before any pages are held.
	w := newBGTestWriter(1, 1, 1)
	apfs, err := NewBackgroundPagesFileSave(w)
	if err != nil {
		t.Fatalf("NewBackgroundPagesFileSave: %v", err)
	}
	if err := f.SaveTo(context.Background(), &bytes.Buffer{}, &SaveOpts{PagesFile: apfs}); err != nil {
		t.Fatalf("SaveTo: %v", err)
	}
	apfs.Abort()
	waitDone(t, apfs)
	if apfs.Err() == nil {
		t.Errorf("aborted save reports success")
	}
	if got := w.result(t, false /* wantFinalized */); len(got) != 0 {
		t.Errorf("aborted save wrote %d bytes", len(got))
	}

	// After pages are held.
	w = newBGTestWriter(1, 1, 1)
	apfs, _ = beginBackgroundSave(t, f, w, NoOrphanLimit)
	apfs.Hold(fr)
	if got := f.Sharing(fr); got != SharedWithSave {
		t.Errorf("Sharing of held pages: got %v, want %v", got, SharedWithSave)
	}
	apfs.Abort()
	waitDone(t, apfs)
	if apfs.Err() == nil {
		t.Errorf("aborted save reports success")
	}
	if got := f.Sharing(fr); got != NotShared {
		t.Errorf("Sharing of pages after the save was aborted: got %v, want %v", got, NotShared)
	}
	if _, _, _, ok := saveHoldsState(f); ok {
		t.Errorf("MemoryFile still has save holds after the save was aborted")
	}
	w.result(t, false /* wantFinalized */)
	if _, pages := ordinarySave(t, f); uint64(len(pages)) != fr.Length() {
		t.Errorf("ordinary save after an aborted background save wrote %d bytes, want %d", len(pages), fr.Length())
	}
}

// TestBackgroundSaveWriteError checks that a save that can't write the pages
// file fails, in StartBackground if the application is still stopped, and
// releases its pages.
func TestBackgroundSaveWriteError(t *testing.T) {
	for _, tc := range []struct {
		name        string
		failHeld    bool
		wantStopped bool
	}{
		{name: "while stopped"},
		{name: "in the background", failHeld: true, wantStopped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSaveTestMemoryFile(t)
			p := newBGTestPages(t, f)
			defer p.freeAll()
			// Pages are stored in the order of their offsets.
			unheld := p.allocate(4, AllocOpts{Mode: AllocateUncommitted})
			held := p.allocate(4, AllocOpts{Mode: AllocateUncommitted})
			p.fill(unheld, 0)
			p.fill(held, 0)
			if held.Start < unheld.Start {
				unheld, held = held, unheld
			}

			w := newBGTestWriter(1, 1, 2)
			w.failOff = int64(2 * hostarch.PageSize)
			if tc.failHeld {
				w.failOff += int64(unheld.Length())
			}
			apfs, _ := beginBackgroundSave(t, f, w, NoOrphanLimit)
			apfs.Hold(held)
			err := apfs.StartBackground()
			if tc.wantStopped {
				if err != nil {
					t.Fatalf("StartBackground: %v", err)
				}
			} else if err == nil {
				t.Errorf("StartBackground succeeded although pages could not be written")
			}
			waitDone(t, apfs)
			if err := apfs.Err(); !errors.Is(err, unix.EIO) {
				t.Errorf("save ended with %v, want %v", err, unix.EIO)
			}
			if frs := heldRanges(f); len(frs) != 0 {
				t.Errorf("pages %v are still held after the save failed", frs)
			}
			if _, _, _, ok := saveHoldsState(f); ok {
				t.Errorf("MemoryFile still has save holds after the save failed")
			}
			w.result(t, false /* wantFinalized */)
		})
	}
}

// TestBackgroundSaveNeedsOffsetWriter checks that a pages file that can only
// be appended to is refused.
func TestBackgroundSaveNeedsOffsetWriter(t *testing.T) {
	var pages bytes.Buffer
	if _, err := NewBackgroundPagesFileSave(stateio.NewIOWriter(&pages, uint64(hostarch.PageSize), 1, 1)); err == nil {
		t.Errorf("NewBackgroundPagesFileSave succeeded with a writer that can't write at offsets")
	}
}

// TestSharing checks MemoryFile.Sharing against each kind of reference.
func TestSharing(t *testing.T) {
	page := uint64(hostarch.PageSize)
	f := newSaveTestMemoryFile(t)
	p := newBGTestPages(t, f)
	defer p.freeAll()
	fr := p.allocate(4, AllocOpts{Mode: AllocateUncommitted})
	p.fill(fr, 0)
	first := memmap.FileRange{fr.Start, fr.Start + page}
	last := memmap.FileRange{fr.End - page, fr.End}

	if got := f.Sharing(fr); got != NotShared {
		t.Errorf("Sharing of unshared pages: got %v, want %v", got, NotShared)
	}
	f.IncRef(last, 0)
	if got := f.Sharing(fr); got != Shared {
		t.Errorf("Sharing of pages of which one is shared: got %v, want %v", got, Shared)
	}
	if got := f.Sharing(first); got != NotShared {
		t.Errorf("Sharing of the unshared page: got %v, want %v", got, NotShared)
	}

	apfs, _ := beginBackgroundSave(t, f, newBGTestWriter(1, 1, 1), NoOrphanLimit)
	defer func() {
		apfs.Abort()
		f.DecRef(last)
	}()
	apfs.Hold(memmap.FileRange{fr.Start, fr.Start + 2*page})
	apfs.Hold(last)
	if got := f.Sharing(first); got != SharedWithSave {
		t.Errorf("Sharing of a held page: got %v, want %v", got, SharedWithSave)
	}
	if got := f.Sharing(memmap.FileRange{fr.Start, fr.End - page}); got != SharedWithSave {
		t.Errorf("Sharing of pages of which some are held: got %v, want %v", got, SharedWithSave)
	}
	if got := f.Sharing(last); got != Shared {
		t.Errorf("Sharing of a page that is both held and shared: got %v, want %v", got, Shared)
	}
	if got := f.Sharing(fr); got != Shared {
		t.Errorf("Sharing of pages of which one is held and shared: got %v, want %v", got, Shared)
	}
}
