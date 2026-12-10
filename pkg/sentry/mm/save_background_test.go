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

package mm

import (
	"bytes"
	"errors"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/memutil"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/state/stateio"
	"gvisor.dev/gvisor/pkg/sync"
	"gvisor.dev/gvisor/pkg/usermem"
)

const (
	pageSize     = uint64(hostarch.PageSize)
	pageSizeAddr = hostarch.Addr(hostarch.PageSize)
	pageSizeInt  = int(hostarch.PageSize)
)

// pmaAt returns the offset in mm's MemoryFile of the page that is mapped at
// addr, and whether that page is copy-on-write in mm.
func pmaAt(t *testing.T, mm *MemoryManager, addr hostarch.Addr) (uint64, bool) {
	t.Helper()
	mm.activeMu.RLock()
	defer mm.activeMu.RUnlock()
	pseg := mm.pmas.FindSegment(addr)
	if !pseg.Ok() {
		t.Fatalf("no pma for addr %#x", addr)
	}
	fr := pseg.fileRangeOf(hostarch.AddrRange{
		Start: addr,
		End:   addr + pageSizeAddr,
	})
	return fr.Start, pseg.ValuePtr().needCOW
}

// gatedPagesFile is a pages file that accepts one page per write, and only
// as many bytes in total as the test has allowed so far, like a disk that
// stalls. It lets tests decide exactly which pages a background save has
// written when the application touches its memory.
type gatedPagesFile struct {
	stateio.AsyncOffsetWriter

	path string

	// If maxParallel is not 0, it is the number of writes that the save may
	// have issued and not seen complete. Writes that the save has issued
	// are in progress as far as it knows, whether or not they have been
	// passed on.
	maxParallel int

	// deferred are writes that have not been passed on to AsyncOffsetWriter,
	// in the order in which they were issued. deferred is used only by the
	// goroutine that writes pages.
	deferred []deferredWrite

	mu sync.Mutex

	// budget is the number of bytes that may be passed on, and passed is the
	// number that have been. inFlight is the number of writes that have
	// been passed on and haven't completed. All are protected by mu.
	budget   uint64
	passed   uint64
	inFlight int

	// raised is closed when budget is next raised. stalled is closed when
	// Wait next finds that it can do nothing until then, at which point all
	// writes that were passed on have completed and the save knows that
	// they have; isStalled is true if that has happened since budget was
	// last raised. All are protected by mu.
	raised    chan struct{}
	stalled   chan struct{}
	isStalled bool
}

type deferredWrite struct {
	n     uint64
	issue func()
}

func newGatedPagesFile(t *testing.T, budget uint64) *gatedPagesFile {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pages.img")
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY, 0600)
	if err != nil {
		t.Fatalf("open(%q): %v", path, err)
	}
	return &gatedPagesFile{
		AsyncOffsetWriter: stateio.NewPagesFileFDWriterDefault(int32(fd)),
		path:              path,
		budget:            budget,
		raised:            make(chan struct{}),
		stalled:           make(chan struct{}),
	}
}

// MaxWriteBytes implements stateio.AsyncWriter.MaxWriteBytes.
func (w *gatedPagesFile) MaxWriteBytes() uint64 {
	return pageSize
}

// MaxParallel implements stateio.AsyncWriter.MaxParallel.
func (w *gatedPagesFile) MaxParallel() int {
	if w.maxParallel != 0 {
		return w.maxParallel
	}
	return w.AsyncOffsetWriter.MaxParallel()
}

// AddWriteAt implements stateio.AsyncOffsetWriter.AddWriteAt.
func (w *gatedPagesFile) AddWriteAt(id int, off int64, src []byte) {
	w.deferred = append(w.deferred, deferredWrite{
		n:     uint64(len(src)),
		issue: func() { w.AsyncOffsetWriter.AddWriteAt(id, off, src) },
	})
}

// AddWritevAt implements stateio.AsyncOffsetWriter.AddWritevAt.
func (w *gatedPagesFile) AddWritevAt(id int, off int64, total uint64, srcs []unix.Iovec) {
	w.deferred = append(w.deferred, deferredWrite{
		n:     total,
		issue: func() { w.AsyncOffsetWriter.AddWritevAt(id, off, total, srcs) },
	})
}

// Wait implements stateio.AsyncWriter.Wait.
func (w *gatedPagesFile) Wait(cs []stateio.Completion, minCompletions int) ([]stateio.Completion, error) {
	for {
		w.mu.Lock()
		for len(w.deferred) != 0 && w.deferred[0].n <= w.budget-w.passed {
			d := w.deferred[0]
			w.deferred = w.deferred[1:]
			d.issue()
			w.passed += d.n
			w.inFlight++
		}
		if w.inFlight != 0 || len(w.deferred) == 0 {
			w.mu.Unlock()
			break
		}
		if !w.isStalled {
			w.isStalled = true
			close(w.stalled)
		}
		raised := w.raised
		w.mu.Unlock()
		<-raised
	}
	before := len(cs)
	cs, err := w.AsyncOffsetWriter.Wait(cs, minCompletions)
	w.mu.Lock()
	w.inFlight -= len(cs) - before
	w.mu.Unlock()
	return cs, err
}

// allow lets n more bytes be written.
func (w *gatedPagesFile) allow(n uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if n > math.MaxUint64-w.budget {
		n = math.MaxUint64 - w.budget
	}
	w.budget += n
	w.isStalled = false
	w.stalled = make(chan struct{})
	close(w.raised)
	w.raised = make(chan struct{})
}

// stalledC returns a channel that is closed when everything that has been
// allowed so far has been written, and more remains.
func (w *gatedPagesFile) stalledC() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stalled
}

func newTestMemoryFileWithLimit(t *testing.T, limit uint64) *pgalloc.MemoryFile {
	t.Helper()
	memfd, err := memutil.CreateMemFD("mm-test-memory", 0)
	if err != nil {
		t.Fatalf("CreateMemFD: got err %v, want nil", err)
	}
	memfile := os.NewFile(uintptr(memfd), "mm-test-memory")
	mf, err := pgalloc.NewMemoryFile(memfile, pgalloc.MemoryFileOpts{
		MemoryLimit:             limit,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
	})
	if err != nil {
		memfile.Close()
		t.Fatalf("NewMemoryFile: got err %v, want nil", err)
	}
	t.Cleanup(mf.Destroy)
	return mf
}

// bgTestPlatform is the test context's platform, except that its address
// spaces map nothing. These tests act on memory as the sentry does on behalf
// of the application and don't run application code, so their
// MemoryManagers don't need address spaces that use host resources.
type bgTestPlatform struct {
	platform.Platform
}

// NewAddressSpace implements platform.Platform.NewAddressSpace.
func (bgTestPlatform) NewAddressSpace() (platform.AddressSpace, error) {
	return bgTestAddressSpace{}, nil
}

// bgTestAddressSpace is an address space that maps nothing.
type bgTestAddressSpace struct {
	platform.NoAddressSpaceIO
}

// MapFile implements platform.AddressSpace.MapFile.
func (bgTestAddressSpace) MapFile(hostarch.Addr, memmap.File, memmap.FileRange, hostarch.AccessType, bool) error {
	return nil
}

// Unmap implements platform.AddressSpace.Unmap.
func (bgTestAddressSpace) Unmap(hostarch.Addr, uint64) {}

// Release implements platform.AddressSpace.Release.
func (bgTestAddressSpace) Release() {}

// PreFork implements platform.AddressSpace.PreFork.
func (bgTestAddressSpace) PreFork() {}

// PostFork implements platform.AddressSpace.PostFork.
func (bgTestAddressSpace) PostFork() {}

// PrepareForPtrace implements platform.AddressSpace.PrepareForPtrace.
func (bgTestAddressSpace) PrepareForPtrace(context.Context, platform.MemoryManager) error {
	return nil
}

// UserModifiedGS implements platform.AddressSpace.UserModifiedGS.
func (bgTestAddressSpace) UserModifiedGS(context.Context, platform.MemoryManager) error {
	return nil
}

// bgSaveTest saves the memory of MemoryManagers that share a MemoryFile in
// the background.
type bgSaveTest struct {
	t   *testing.T
	ctx context.Context
	mf  *pgalloc.MemoryFile

	// If maxParallelWrites is not 0, saves issue at most that many writes
	// at a time, rather than as many as the pages file takes. A save can
	// only give up pages that it has not issued writes for, and only writes
	// those that the application replaces before others if it has not
	// issued writes for the others.
	maxParallelWrites int
}

func newBGSaveTest(t *testing.T, memoryLimit uint64) *bgSaveTest {
	mf := newTestMemoryFileWithLimit(t, memoryLimit)
	ctx := context.WithValue(contexttest.Context(t), pgalloc.CtxMemoryFile, mf)
	ctx = context.WithValue(ctx, platform.CtxPlatform, bgTestPlatform{platform.FromContext(ctx)})
	return &bgSaveTest{
		t:   t,
		ctx: ctx,
		mf:  mf,
	}
}

func (st *bgSaveTest) newMM() *MemoryManager {
	mm := testMemoryManager(st.ctx, st.t)
	st.t.Cleanup(func() { mm.DecUsers(st.ctx) })
	return mm
}

// region maps npages pages of private memory in mm with the given
// permissions, far enough from other regions that nothing mm does to one
// region extends to another, and fills page i with fill+i. If usertrapTable
// is true, the mapping is named as the usertrap table is.
func (st *bgSaveTest) region(mm *MemoryManager, index, npages int, perms hostarch.AccessType, usertrapTable bool, fill byte) hostarch.AddrRange {
	st.t.Helper()
	opts := memmap.MMapOpts{
		Length:   uint64(npages) * pageSize,
		Addr:     hostarch.Addr(uint64(16+2*index) * uint64(hostarch.HugePageSize)),
		Fixed:    true,
		Private:  true,
		Perms:    perms,
		MaxPerms: hostarch.AnyAccess,
	}
	if usertrapTable {
		opts.Name = memmap.UsertrapTableName
	}
	addr, err := mm.MMap(st.ctx, opts)
	if err != nil {
		st.t.Fatalf("MMap: %v", err)
	}
	ar := hostarch.AddrRange{Start: addr, End: addr + hostarch.Addr(npages)*pageSizeAddr}
	for i := 0; i < npages; i++ {
		st.write(mm, pageAddr(ar, i), fill+byte(i))
	}
	return ar
}

func pageAddr(ar hostarch.AddrRange, i int) hostarch.Addr {
	return ar.Start + hostarch.Addr(i)*pageSizeAddr
}

// write fills the page at addr with b, as the sentry does on behalf of the
// application.
func (st *bgSaveTest) write(mm *MemoryManager, addr hostarch.Addr, b byte) {
	st.t.Helper()
	if _, err := mm.CopyOut(st.ctx, addr, bytes.Repeat([]byte{b}, pageSizeInt), usermem.IOOpts{IgnorePermissions: true}); err != nil {
		st.t.Fatalf("CopyOut(%#x): %v", addr, err)
	}
}

// read returns the contents of the page at addr.
func (st *bgSaveTest) read(mm *MemoryManager, addr hostarch.Addr) []byte {
	st.t.Helper()
	buf := make([]byte, pageSizeInt)
	if _, err := mm.CopyIn(st.ctx, addr, buf, usermem.IOOpts{IgnorePermissions: true}); err != nil {
		st.t.Fatalf("CopyIn(%#x): %v", addr, err)
	}
	return buf
}

// wantPage checks that the application sees a page filled with b at addr.
func (st *bgSaveTest) wantPage(mm *MemoryManager, addr hostarch.Addr, b byte) {
	st.t.Helper()
	if got := st.read(mm, addr); !bytes.Equal(got, bytes.Repeat([]byte{b}, pageSizeInt)) {
		st.t.Errorf("application reads %q... at %#x, want %q", got[:4], addr, b)
	}
}

// pageState describes the memory that backs a page of an address space.
type pageState struct {
	// off is the offset of the page in the MemoryFile.
	off uint64
	// needCOW is true if the page must be copied or owned before it is
	// written.
	needCOW bool
	// sharing is who else has a reference on the page.
	sharing pgalloc.Sharing
}

func (st *bgSaveTest) pageState(mm *MemoryManager, addr hostarch.Addr) pageState {
	st.t.Helper()
	off, needCOW := pmaAt(st.t, mm, addr)
	return pageState{
		off:     off,
		needCOW: needCOW,
		sharing: st.mf.Sharing(memmap.FileRange{Start: off, End: off + pageSize}),
	}
}

// wantPageState checks the memory that backs the page at addr. If moved is
// true, the page must no longer be at offset was.
func (st *bgSaveTest) wantPageState(what string, mm *MemoryManager, addr hostarch.Addr, was uint64, moved, needCOW bool, sharing pgalloc.Sharing) {
	st.t.Helper()
	got := st.pageState(mm, addr)
	if (got.off != was) != moved || got.needCOW != needCOW || got.sharing != sharing {
		st.t.Errorf("%s: page at %#x is at offset %#x (was %#x), copy-on-write: %t, sharing: %d; want moved: %t, copy-on-write: %t, sharing: %d", what, addr, got.off, was, got.needCOW, got.sharing, moved, needCOW, sharing)
	}
}

// memorySnapshot is what a MemoryManager mapped in a range of addresses, and
// where, when its memory was saved.
type memorySnapshot struct {
	ar   hostarch.AddrRange
	data []byte
	// offs are the offsets in the MemoryFile of the pages in ar.
	offs []uint64
}

func (st *bgSaveTest) snapshot(mm *MemoryManager, ar hostarch.AddrRange) *memorySnapshot {
	st.t.Helper()
	snap := &memorySnapshot{ar: ar}
	for addr := ar.Start; addr < ar.End; addr += pageSizeAddr {
		snap.data = append(snap.data, st.read(mm, addr)...)
		off, _ := pmaAt(st.t, mm, addr)
		snap.offs = append(snap.offs, off)
	}
	return snap
}

// off returns the offset in the MemoryFile that page i had.
func (snap *memorySnapshot) off(i int) uint64 {
	return snap.offs[i]
}

// checkIn checks that mf, which was restored from a save taken when snap
// was, holds the memory that snap describes.
func (snap *memorySnapshot) checkIn(t *testing.T, mf *pgalloc.MemoryFile) {
	t.Helper()
	got := make([]byte, pageSizeInt)
	for i, off := range snap.offs {
		if _, err := unix.Pread(mf.FD(), got, int64(off)); err != nil {
			t.Fatalf("Pread: %v", err)
		}
		if want := snap.data[i*pageSizeInt : (i+1)*pageSizeInt]; !bytes.Equal(got, want) {
			t.Errorf("saved page for address %#x holds %q..., want %q...", pageAddr(snap.ar, i), got[:4], want[:4])
		}
	}
}

// bgSave is a save in progress.
type bgSave struct {
	st          *bgSaveTest
	apfs        *pgalloc.AsyncPagesFileSave
	w           *gatedPagesFile
	metadata    []byte
	wantStopped uint64
}

// start saves the memory of mms in the background, as the kernel does while
// the application is stopped, and returns when the application could resume:
// the stoppedPages pages that the save doesn't hold have been written, and
// none of the others have.
func (st *bgSaveTest) start(maxOrphanBytes uint64, stoppedPages int, mms ...*MemoryManager) *bgSave {
	st.t.Helper()
	s := &bgSave{st: st, wantStopped: uint64(stoppedPages) * pageSize}
	s.w = newGatedPagesFile(st.t, s.wantStopped)
	s.w.maxParallel = st.maxParallelWrites
	st.t.Cleanup(func() { s.w.allow(math.MaxUint64) })
	apfs, err := pgalloc.NewBackgroundPagesFileSave(s.w)
	if err != nil {
		st.t.Fatalf("NewBackgroundPagesFileSave: %v", err)
	}
	s.apfs = apfs
	var metadata bytes.Buffer
	if err := st.mf.SaveTo(st.ctx, &metadata, &pgalloc.SaveOpts{PagesFile: apfs}); err != nil {
		apfs.Abort()
		st.t.Fatalf("SaveTo: %v", err)
	}
	s.metadata = metadata.Bytes()
	if err := apfs.BeginHolds(st.mf, maxOrphanBytes); err != nil {
		apfs.Abort()
		st.t.Fatalf("BeginHolds: %v", err)
	}
	for _, mm := range mms {
		mm.WriteProtectPrivatePages(apfs.Hold)
	}
	started := make(chan error, 1)
	go func() { started <- apfs.StartBackground() }()
	select {
	case err := <-started:
		if err != nil {
			st.t.Fatalf("StartBackground: %v", err)
		}
	case <-time.After(30 * time.Second):
		st.t.Fatalf("StartBackground did not return after %d pages were written; more pages than that are not held", stoppedPages)
	}
	if !s.waitStalled() {
		st.t.Fatalf("background page save ended without writing any held pages: %v", apfs.Err())
	}
	return s
}

// waitStalled waits until the save has written everything that it was
// allowed to. It returns false if the save ended instead.
func (s *bgSave) waitStalled() bool {
	s.st.t.Helper()
	select {
	case <-s.w.stalledC():
		return true
	case <-s.apfs.Done():
		return false
	case <-time.After(30 * time.Second):
		s.st.t.Fatalf("background page save made no progress")
		return false
	}
}

// writePages lets the save write n more of the pages that it holds, in the
// order of their offsets in the MemoryFile, and waits until it has. It
// returns false if the save ended instead.
func (s *bgSave) writePages(n int) bool {
	s.st.t.Helper()
	s.w.allow(uint64(n) * pageSize)
	return s.waitStalled()
}

// finish lets the save write the rest of the pages that it holds, and
// returns its result.
func (s *bgSave) finish() error {
	s.st.t.Helper()
	s.w.allow(math.MaxUint64)
	select {
	case <-s.apfs.Done():
	case <-time.After(30 * time.Second):
		s.st.t.Fatalf("background page save did not end")
	}
	err := s.apfs.Err()
	if got := s.apfs.Stats().StoppedBytes; err == nil && got != s.wantStopped {
		s.st.t.Errorf("save wrote %d pages before the application resumed, want %d", got/pageSize, s.wantStopped/pageSize)
	}
	return err
}

// restore loads what the save wrote into a new MemoryFile.
func (s *bgSave) restore() *pgalloc.MemoryFile {
	t := s.st.t
	t.Helper()
	pages, err := os.Open(s.w.path)
	if err != nil {
		t.Fatalf("opening pages file: %v", err)
	}
	t.Cleanup(func() { pages.Close() })
	mf := newTestMemoryFileWithLimit(t, 0)
	loadDone := make(chan error, 1)
	apfl, err := pgalloc.StartAsyncPagesFileLoad(stateio.NewIOReader(pages, 1<<20, 1, 2), func(err error) { loadDone <- err }, nil)
	if err != nil {
		t.Fatalf("StartAsyncPagesFileLoad: %v", err)
	}
	loadErr := mf.LoadFrom(s.st.ctx, bytes.NewReader(s.metadata), &pgalloc.LoadOpts{PagesFile: apfl})
	apfl.MemoryFilesDone()
	if asyncErr := <-loadDone; loadErr != nil || asyncErr != nil {
		t.Fatalf("LoadFrom: %v; asynchronous page load: %v", loadErr, asyncErr)
	}
	return mf
}

func countPMAs(mm *MemoryManager, ar hostarch.AddrRange) int {
	mm.activeMu.RLock()
	defer mm.activeMu.RUnlock()
	n := 0
	for pseg := mm.pmas.LowerBoundSegment(ar.Start); pseg.Ok() && pseg.Start() < ar.End; pseg = pseg.NextSegment() {
		n++
	}
	return n
}

// TestBackgroundSaveOfPrivateMemory checks that memory which is saved after
// the application has resumed is saved as it was while the application was
// stopped, whatever the application does with it in the meantime, and that
// the application's own view of its memory is unaffected.
func TestBackgroundSaveOfPrivateMemory(t *testing.T) {
	st := newBGSaveTest(t, 0)
	mm := st.newMM()
	rw := hostarch.ReadWrite

	written := st.region(mm, 0, 2, rw, false, 'a')
	untouched := st.region(mm, 1, 2, rw, false, 'c')
	pinned := st.region(mm, 2, 3, rw, false, 'e')
	pinnedLater := st.region(mm, 3, 2, rw, false, 'h')
	unmapped := st.region(mm, 4, 2, rw, false, 'j')
	discarded := st.region(mm, 5, 2, rw, false, 'l')
	// The usertrap table: left as it is by a save, and written by the
	// sentry although the application can't.
	usertrap := st.region(mm, 6, 2, hostarch.ReadExecute, true, 'n')
	readOnly := st.region(mm, 7, 2, hostarch.Read, false, 'p')
	reprotected := st.region(mm, 8, 2, rw, false, 'r')
	regions := []hostarch.AddrRange{written, untouched, pinned, pinnedLater, unmapped, discarded, usertrap, readOnly, reprotected}

	// The middle page of pinned is pinned before the save.
	prs, err := mm.Pin(st.ctx, hostarch.AddrRange{Start: pageAddr(pinned, 1), End: pageAddr(pinned, 2)}, hostarch.ReadWrite, false /* ignorePermissions */)
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	defer func() { Unpin(prs) }()

	var snaps []*memorySnapshot
	for _, ar := range regions {
		snaps = append(snaps, st.snapshot(mm, ar))
	}
	snapOf := func(ar hostarch.AddrRange) *memorySnapshot {
		for _, snap := range snaps {
			if snap.ar == ar {
				return snap
			}
		}
		t.Fatalf("no snapshot of %v", ar)
		return nil
	}

	// The pinned page and the two that are never copy-on-write can still be
	// written in place, so they are saved before the application resumes.
	save := st.start(pgalloc.NoOrphanLimit, 3, mm)

	for _, snap := range snaps {
		for i := range snap.offs {
			addr := pageAddr(snap.ar, i)
			switch {
			case snap.ar == pinned && i == 1:
				st.wantPageState("pinned page", mm, addr, snap.off(i), false, false, pgalloc.Shared)
			case snap.ar == usertrap:
				st.wantPageState("page of the usertrap table", mm, addr, snap.off(i), false, false, pgalloc.NotShared)
			default:
				st.wantPageState("page being saved", mm, addr, snap.off(i), false, true, pgalloc.SharedWithSave)
			}
		}
	}

	// The application resumes.

	// A write to a page that is being saved goes to a copy, which the
	// application owns. Nearby pages are copied with it, as after a fork.
	st.write(mm, pageAddr(written, 0), 'A')
	st.wantPage(mm, pageAddr(written, 0), 'A')
	st.wantPage(mm, pageAddr(written, 1), 'b')
	for i := 0; i < 2; i++ {
		st.wantPageState("written region", mm, pageAddr(written, i), snapOf(written).off(i), true, false, pgalloc.NotShared)
	}

	// Writes to the pinned page happen in place, where whoever pinned it
	// sees them. Its neighbors are saved like any other page.
	st.write(mm, pageAddr(pinned, 1), 'P')
	st.wantPageState("pinned page after a write", mm, pageAddr(pinned, 1), snapOf(pinned).off(1), false, false, pgalloc.Shared)
	if got := readPinnedRange(t, prs[0]); !bytes.Equal(got, bytes.Repeat([]byte{'P'}, pageSizeInt)) {
		t.Errorf("pinned page contains %q..., want the application's write", got[:4])
	}
	st.write(mm, pageAddr(pinned, 0), 'E')
	st.wantPageState("page before the pinned page after a write", mm, pageAddr(pinned, 0), snapOf(pinned).off(0), true, false, pgalloc.NotShared)
	st.wantPageState("page after the pinned page", mm, pageAddr(pinned, 2), snapOf(pinned).off(2), false, true, pgalloc.SharedWithSave)

	// Pinning pages that are being saved pins the application's copy, not
	// the save's, even if they are only pinned for reading.
	prs2, err := mm.Pin(st.ctx, hostarch.AddrRange{Start: pageAddr(pinnedLater, 0), End: pageAddr(pinnedLater, 1)}, hostarch.Read, false /* ignorePermissions */)
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	st.wantPageState("page pinned during the save", mm, pageAddr(pinnedLater, 0), snapOf(pinnedLater).off(0), true, false, pgalloc.Shared)
	st.write(mm, pageAddr(pinnedLater, 0), 'H')
	if got := readPinnedRange(t, prs2[0]); !bytes.Equal(got, bytes.Repeat([]byte{'H'}, pageSizeInt)) {
		t.Errorf("page pinned during the save contains %q..., want the application's write", got[:4])
	}
	Unpin(prs2)

	// Pages that the application unmaps or discards remain for the save.
	if err := mm.MUnmap(st.ctx, unmapped.Start, uint64(unmapped.Length())); err != nil {
		t.Fatalf("MUnmap: %v", err)
	}
	if err := mm.Decommit(discarded.Start, uint64(discarded.Length())); err != nil {
		t.Fatalf("Decommit: %v", err)
	}
	st.wantPage(mm, pageAddr(discarded, 0), 0)
	st.wantPage(mm, pageAddr(discarded, 1), 0)

	// Pages of the usertrap table are written in place.
	st.write(mm, pageAddr(usertrap, 0), 'N')
	st.wantPageState("page of the usertrap table after a write", mm, pageAddr(usertrap, 0), snapOf(usertrap).off(0), false, false, pgalloc.NotShared)

	// Changing the protection of pages that are being saved doesn't make
	// them writable in place.
	if err := mm.MProtect(reprotected.Start, uint64(reprotected.Length()), hostarch.Read, false); err != nil {
		t.Fatalf("MProtect: %v", err)
	}
	if err := mm.MProtect(reprotected.Start, uint64(reprotected.Length()), hostarch.ReadWrite, false); err != nil {
		t.Fatalf("MProtect: %v", err)
	}
	st.wantPageState("reprotected page", mm, pageAddr(reprotected, 0), snapOf(reprotected).off(0), false, true, pgalloc.SharedWithSave)
	if _, err := mm.CopyOut(st.ctx, pageAddr(reprotected, 1), []byte{'S'}, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut to a reprotected page: %v", err)
	}
	st.wantPageState("reprotected page after a write", mm, pageAddr(reprotected, 1), snapOf(reprotected).off(1), true, false, pgalloc.NotShared)

	// A read-only page is saved in the background too, and stays read-only.
	if _, err := mm.CopyOut(st.ctx, readOnly.Start, []byte{1}, usermem.IOOpts{}); err == nil {
		t.Errorf("write to a read-only page succeeded while it was being saved")
	}

	if err := save.finish(); err != nil {
		t.Fatalf("background page save failed: %v", err)
	}
	stats := save.apfs.Stats()
	// Everything but the pinned page and the pages that are never
	// copy-on-write.
	if want := uint64(2+2+2+2+2+2+2+2) * pageSize; stats.BackgroundBytes != want {
		t.Errorf("save wrote %d pages in the background, want %d", stats.BackgroundBytes/pageSize, want/pageSize)
	}
	// The pages that the application replaced, unmapped or discarded.
	if want := uint64(2+1+2+2+2+2) * pageSize; stats.PeakOrphanBytes != want {
		t.Errorf("save kept at most %d pages only for itself, want %d", stats.PeakOrphanBytes/pageSize, want/pageSize)
	}
	restored := save.restore()
	for _, snap := range snaps {
		snap.checkIn(t, restored)
	}

	// Once pages have been written, the application owns them again, and
	// writes to them in place.
	st.write(mm, pageAddr(untouched, 0), 'C')
	for i := 0; i < 2; i++ {
		st.wantPageState("untouched region after the save", mm, pageAddr(untouched, i), snapOf(untouched).off(i), false, false, pgalloc.NotShared)
	}
	st.write(mm, pageAddr(pinned, 2), 'G')
	st.wantPageState("page after the pinned page after the save", mm, pageAddr(pinned, 2), snapOf(pinned).off(2), false, false, pgalloc.NotShared)
	if _, err := mm.CopyOut(st.ctx, readOnly.Start, []byte{1}, usermem.IOOpts{}); err == nil {
		t.Errorf("write to a read-only page succeeded after it was saved")
	}
	st.write(mm, pageAddr(readOnly, 1), 'Q')
	st.wantPageState("read-only page written by the sentry after the save", mm, pageAddr(readOnly, 1), snapOf(readOnly).off(1), false, false, pgalloc.NotShared)
	if _, err := mm.CopyOut(st.ctx, readOnly.Start, []byte{1}, usermem.IOOpts{}); err == nil {
		t.Errorf("write to a read-only page succeeded after the sentry wrote to it")
	}

	for _, want := range []struct {
		ar    hostarch.AddrRange
		pages string
	}{
		{written, "Ab"},
		{untouched, "Cd"},
		{pinned, "EPG"},
		{pinnedLater, "Hi"},
		{discarded, "\x00\x00"},
		{usertrap, "No"},
		{readOnly, "pQ"},
	} {
		for i := range want.pages {
			st.wantPage(mm, pageAddr(want.ar, i), want.pages[i])
		}
	}
	if got := st.read(mm, pageAddr(reprotected, 1)); got[0] != 'S' || got[1] != 's' {
		t.Errorf("application reads %q... in the reprotected page that it wrote to, want \"Ss\"", got[:2])
	}
	st.wantPage(mm, pageAddr(reprotected, 0), 'r')
}

// TestBackgroundSaveProgress checks that the application takes back each
// page as soon as it has been written, rather than when the save ends, and
// that doing so leaves its address space no more fragmented once the next
// save begins.
func TestBackgroundSaveProgress(t *testing.T) {
	st := newBGSaveTest(t, 0)
	mm := st.newMM()
	// Pages of an executable mapping are copied one at a time.
	const npages = 8
	ar := st.region(mm, 0, npages, hostarch.AnyAccess, false, 'A')
	if got := countPMAs(mm, ar); got != 1 {
		t.Fatalf("mapping consists of %d pmas before it is saved, want 1", got)
	}

	snap := st.snapshot(mm, ar)
	save := st.start(pgalloc.NoOrphanLimit, 0, mm)
	if !save.writePages(npages / 2) {
		t.Fatalf("background page save ended early: %v", save.apfs.Err())
	}
	var written, held []int
	for i := 0; i < npages; i++ {
		switch got := st.pageState(mm, pageAddr(ar, i)); {
		case !got.needCOW || got.off != snap.off(i):
			t.Errorf("page %d changed before the application wrote to it: %+v", i, got)
		case got.sharing == pgalloc.NotShared:
			written = append(written, i)
		case got.sharing == pgalloc.SharedWithSave:
			held = append(held, i)
		default:
			t.Errorf("page %d is shared with something other than the save", i)
		}
	}
	if len(written) != npages/2 || len(held) != npages/2 {
		t.Fatalf("pages %v have been written and pages %v are held, want %d of each", written, held, npages/2)
	}
	// The application writes to the pages that have been written, which are
	// its own again although the rest of the mapping is not.
	for _, i := range written {
		st.write(mm, pageAddr(ar, i), 'a'+byte(i))
		st.wantPageState("written page after a write", mm, pageAddr(ar, i), snap.off(i), false, false, pgalloc.NotShared)
	}
	for _, i := range held {
		st.wantPageState("held page", mm, pageAddr(ar, i), snap.off(i), false, true, pgalloc.SharedWithSave)
	}
	if got := countPMAs(mm, ar); got < 2 {
		t.Errorf("mapping consists of %d pmas while the application owns only part of it, want at least 2", got)
	}
	if err := save.finish(); err != nil {
		t.Fatalf("background page save failed: %v", err)
	}
	snap.checkIn(t, save.restore())
	wrote := make(map[int]bool)
	for _, i := range written {
		wrote[i] = true
	}
	for i := 0; i < npages; i++ {
		want := 'A' + byte(i)
		if wrote[i] {
			want = 'a' + byte(i)
		}
		st.wantPage(mm, pageAddr(ar, i), want)
	}

	// The next save finds one mapping to protect, not the pieces that the
	// application took back one at a time.
	snap = st.snapshot(mm, ar)
	save = st.start(pgalloc.NoOrphanLimit, 0, mm)
	if got := countPMAs(mm, ar); got != 1 {
		t.Errorf("mapping consists of %d pmas while it is being saved again, want 1", got)
	}
	// This time, the application writes to a page that is still held.
	if !save.writePages(1) {
		t.Fatalf("second background page save ended early: %v", save.apfs.Err())
	}
	st.write(mm, pageAddr(ar, held[len(held)-1]), '!')
	st.wantPageState("held page after a write", mm, pageAddr(ar, held[len(held)-1]), snap.off(held[len(held)-1]), true, false, pgalloc.NotShared)
	if err := save.finish(); err != nil {
		t.Fatalf("second background page save failed: %v", err)
	}
	snap.checkIn(t, save.restore())
	st.wantPage(mm, pageAddr(ar, held[len(held)-1]), '!')
}

// TestBackgroundSaveOfForkedMemory checks that pages which address spaces
// share are saved once, as they were, whichever of them writes to the pages
// and whether they were forked before or during the save.
func TestBackgroundSaveOfForkedMemory(t *testing.T) {
	st := newBGSaveTest(t, 0)
	parent := st.newMM()
	// Pages of an executable mapping are copied one at a time.
	const npages = 6
	ar := st.region(parent, 0, npages, hostarch.AnyAccess, false, 'A')
	page := func(i int) hostarch.Addr { return pageAddr(ar, i) }
	child, err := parent.Fork(st.ctx)
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	defer child.DecUsers(st.ctx)
	// The child has a page of its own.
	st.write(child, page(5), 'c')

	parentSnap := st.snapshot(parent, ar)
	childSnap := st.snapshot(child, ar)
	save := st.start(pgalloc.NoOrphanLimit, 0, parent, child)
	for i := 0; i < 5; i++ {
		st.wantPageState("page shared by parent and child", parent, page(i), parentSnap.off(i), false, true, pgalloc.Shared)
	}
	st.wantPageState("page of the parent alone", parent, page(5), parentSnap.off(5), false, true, pgalloc.SharedWithSave)
	st.wantPageState("page of the child alone", child, page(5), childSnap.off(5), false, true, pgalloc.SharedWithSave)

	// Each writes to a shared page, and both write to another.
	st.write(parent, page(0), 'p')
	st.write(child, page(1), 'q')
	st.write(parent, page(2), 'r')
	st.write(child, page(2), 's')
	st.write(child, page(5), 'd')
	// A process forked while its memory is being saved shares it like any
	// other.
	grandchild, err := child.Fork(st.ctx)
	if err != nil {
		t.Fatalf("Fork during the save: %v", err)
	}
	defer grandchild.DecUsers(st.ctx)
	st.write(grandchild, page(3), 't')
	st.write(child, page(4), 'u')
	for _, want := range []struct {
		name  string
		mm    *MemoryManager
		pages string
	}{
		{"parent", parent, "pBrDEF"},
		{"child", child, "AqsDud"},
		{"grandchild", grandchild, "AqstEd"},
	} {
		for i := range want.pages {
			if got := st.read(want.mm, page(i)); got[0] != want.pages[i] || got[pageSizeInt-1] != want.pages[i] {
				t.Errorf("%s reads %q in page %d, want %q", want.name, got[0], i, want.pages[i])
			}
		}
	}
	// The parent exits.
	if err := parent.MUnmap(st.ctx, ar.Start, uint64(ar.Length())); err != nil {
		t.Fatalf("MUnmap: %v", err)
	}

	if err := save.finish(); err != nil {
		t.Fatalf("background page save failed: %v", err)
	}
	// Six pages of the parent, and the child's own.
	if got, want := save.apfs.Stats().BackgroundBytes, uint64(npages+1)*pageSize; got != want {
		t.Errorf("save wrote %d pages in the background, want %d", got/pageSize, want/pageSize)
	}
	restored := save.restore()
	parentSnap.checkIn(t, restored)
	childSnap.checkIn(t, restored)
	st.wantPage(child, page(3), 'D')
	st.wantPage(grandchild, page(4), 'E')
}

// TestBackgroundSaveAtMemoryLimit checks that an application which has used
// all of the memory that it may use can still write to all of it while it is
// being saved, and that the save gives way when it has no memory of its own
// to keep the pages that the application replaces.
func TestBackgroundSaveAtMemoryLimit(t *testing.T) {
	const npages = 16
	for _, tc := range []struct {
		name         string
		allowance    uint64
		wantCanceled bool
	}{
		{name: "save may keep every page", allowance: npages * pageSize},
		{name: "save may keep all but one page", allowance: (npages - 1) * pageSize, wantCanceled: true},
		{name: "save may keep no pages", allowance: 0, wantCanceled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newBGSaveTest(t, npages*pageSize)
			// A save that has issued writes for all of its pages has
			// nothing to give up.
			st.maxParallelWrites = 1
			mm := st.newMM()
			// Pages of an executable mapping are copied one at a time.
			ar := st.region(mm, 0, npages, hostarch.AnyAccess, false, 'A')
			// The application has no memory left.
			if _, err := st.mf.Allocate(pageSize, pgalloc.AllocOpts{}); err == nil {
				t.Fatalf("Allocate succeeded beyond the memory limit")
			}
			snap := st.snapshot(mm, ar)
			save := st.start(tc.allowance, 0, mm)

			// Every write succeeds.
			for i := 0; i < npages; i++ {
				st.write(mm, pageAddr(ar, i), 'a'+byte(i))
			}
			for i := 0; i < npages; i++ {
				st.wantPage(mm, pageAddr(ar, i), 'a'+byte(i))
			}

			err := save.finish()
			if tc.wantCanceled {
				if !errors.Is(err, pgalloc.ErrBackgroundSaveOverBudget) {
					t.Errorf("save ended with %v, want %v", err, pgalloc.ErrBackgroundSaveOverBudget)
				}
			} else {
				if err != nil {
					t.Fatalf("background page save failed: %v", err)
				}
				snap.checkIn(t, save.restore())
			}

			// The application has exactly the memory that it had: it can
			// still write to all of it and has no more, and gets all of it
			// back when it frees it.
			for i := 0; i < npages; i++ {
				st.write(mm, pageAddr(ar, i), 'k'+byte(i))
				st.wantPage(mm, pageAddr(ar, i), 'k'+byte(i))
			}
			if _, err := st.mf.Allocate(pageSize, pgalloc.AllocOpts{}); err == nil {
				t.Errorf("Allocate succeeded beyond the memory limit after the save")
			}
			if err := mm.MUnmap(st.ctx, ar.Start, uint64(ar.Length())); err != nil {
				t.Fatalf("MUnmap: %v", err)
			}
			fr, err := st.mf.Allocate(npages*pageSize, pgalloc.AllocOpts{})
			if err != nil {
				t.Fatalf("Allocate of all memory after the application freed it: %v", err)
			}
			defer st.mf.DecRef(fr)
			if _, err := st.mf.Allocate(pageSize, pgalloc.AllocOpts{}); err == nil {
				t.Errorf("Allocate succeeded beyond the memory limit after the application freed and reallocated its memory")
			}
		})
	}
}

// TestBackgroundSaveRandomWrites checks saves taken one after another, as
// periodic saves are, of memory that the application writes to at random
// before, during and after each of them: each save that completes must hold
// the memory as it was when that save began, and the application must always
// read what it last wrote.
func TestBackgroundSaveRandomWrites(t *testing.T) {
	st := newBGSaveTest(t, 0)
	// Pages that the application replaces are written before others.
	st.maxParallelWrites = 4
	mm := st.newMM()
	rng := rand.New(rand.NewSource(1))

	// Pages of an executable mapping are copied one at a time, and those of
	// other mappings along with the pages around them.
	const npages = 96
	regions := []hostarch.AddrRange{
		st.region(mm, 0, npages, hostarch.AnyAccess, false, 1),
		st.region(mm, 1, npages, hostarch.ReadWrite, false, 1),
	}
	// model[r][i] is the byte that fills page i of region r.
	model := make([][]byte, len(regions))
	for r := range regions {
		model[r] = make([]byte, npages)
		for i := range model[r] {
			model[r][i] = 1 + byte(i)
		}
	}
	randomWrites := func(n int) {
		t.Helper()
		for ; n > 0; n-- {
			r, i, b := rng.Intn(len(regions)), rng.Intn(npages), byte(1+rng.Intn(250))
			st.write(mm, pageAddr(regions[r], i), b)
			model[r][i] = b
		}
	}
	checkModel := func(when string) {
		t.Helper()
		for r, ar := range regions {
			for i := 0; i < npages; i++ {
				if got := st.read(mm, pageAddr(ar, i)); got[0] != model[r][i] || got[pageSizeInt-1] != model[r][i] {
					t.Fatalf("%s: application reads %#x in page %d of region %d, want %#x", when, got[0], i, r, model[r][i])
				}
			}
		}
	}

	errSuperseded := errors.New("superseded")
	completed := 0
	for round := 0; round < 12; round++ {
		randomWrites(rng.Intn(40))
		var snaps []*memorySnapshot
		for _, ar := range regions {
			snaps = append(snaps, st.snapshot(mm, ar))
		}
		save := st.start(pgalloc.NoOrphanLimit, 0, mm)
		// Saves that take longer than the interval between them are
		// superseded, here while at least half of the pages are unwritten.
		superseded := round%4 == 3
		steps, maxStepPages := 4, npages
		if superseded {
			steps, maxStepPages = 2, npages/2
		}
		// The application writes while the save makes progress, both at
		// known points in it and at the same time as it.
		ended := false
		for step := 0; step < steps && !ended; step++ {
			randomWrites(rng.Intn(30))
			save.w.allow(uint64(1+rng.Intn(maxStepPages)) * pageSize)
			randomWrites(rng.Intn(30))
			ended = !save.waitStalled()
		}
		checkModel("during the save")
		if superseded {
			if ended {
				t.Fatalf("round %d: save ended after writing at most half of the pages", round)
			}
			save.apfs.Cancel(errSuperseded)
		}
		err := save.finish()
		if superseded {
			if !errors.Is(err, errSuperseded) {
				t.Errorf("round %d: canceled save ended with %v, want %v", round, err, errSuperseded)
			}
		} else {
			if err != nil {
				t.Fatalf("round %d: background page save failed: %v", round, err)
			}
			restored := save.restore()
			for _, snap := range snaps {
				snap.checkIn(t, restored)
			}
			completed++
		}
		randomWrites(rng.Intn(40))
		checkModel("after the save")
	}
	if completed < 6 {
		t.Errorf("only %d saves completed", completed)
	}
}
