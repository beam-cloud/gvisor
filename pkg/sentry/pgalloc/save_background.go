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

// Background page saving lets the sandbox resume while most of the pages file
// is still being written, so that the time for which the application is
// stopped by a checkpoint does not grow with the amount of memory it uses.
//
// A background save writes the same bytes at the same pages file offsets as an
// ordinary save, and nothing else in the checkpoint differs, so a checkpoint
// taken either way restores identically. What changes is when each page is
// written:
//
//   - While the application is stopped, MemoryFile.SaveTo() queues the pages to
//     be written as usual, but no writes are issued.
//
//   - Once the rest of the checkpoint has been written, callers make memory
//     copy-on-write (see mm.MemoryManager.WriteProtectPrivatePages) and call
//     AsyncPagesFileSave.Hold() for each range of pages that the application
//     can consequently no longer modify in place. Hold() takes a reference
//     (a "hold") on the queued pages in that range, which keeps them allocated
//     and intact after the application stops using them.
//
//   - AsyncPagesFileSave.StartBackground() writes all queued pages that are
//     not held, which may still be modified in place by the application,
//     before returning; the application must remain stopped until then.
//
//   - Held pages are written after StartBackground() returns, while the
//     application runs. The hold on each page is dropped once it is written.
//
// A hold costs memory only if the application replaces or frees a held page
// before it is written, since the page then remains allocated only for the
// save; such pages are called orphans. Orphans are written before other held
// pages, so that they exist for as long as it takes to write them rather than
// until their turn comes: how many there are at a time depends on how fast
// the application replaces memory compared to how fast it can be written, and
// not on how much it replaces while the save lasts.
//
// Orphans are not the application's memory, so they are not counted against
// MemoryFileOpts.MemoryLimit, and a background save never blocks or fails an
// application memory operation. Instead, the save is given a bound on the
// memory that the application and orphans use together (see BeginHolds()):
// when the application needs memory that orphans are using, or orphans
// outgrow what the application leaves, the save is canceled and its holds are
// dropped at once, without waiting for I/O.

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"gvisor.dev/gvisor/pkg/gohacks"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/ringdeque"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/state/stateio"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

// ErrBackgroundSaveOverBudget is the error with which a background page save
// is canceled when the memory it keeps allocated exceeds what it may use.
var ErrBackgroundSaveOverBudget = errors.New("background page save canceled: the application needed the memory that was being kept for the save")

// NoOrphanLimit is the value of maxOrphanBytes for BeginHolds() that places
// no limit on the memory that a background page save may keep allocated.
const NoOrphanLimit = math.MaxUint64

// Sharing describes how pages are shared, from the point of view of a caller
// that holds exactly one reference on each of them.
type Sharing int

const (
	// NotShared indicates that the caller holds the only reference on every
	// page.
	NotShared Sharing = iota

	// SharedWithSave indicates that the only references not held by the
	// caller are those of a background page save, and that there is at least
	// one such reference.
	SharedWithSave

	// Shared indicates that a reference on at least one page is held by
	// another user of that page.
	Shared
)

// Sharing returns how the pages in fr are shared. As for HasUniqueRef, the
// result is only stable if the caller prevents other goroutines from taking
// references on fr; a background page save only ever drops references.
//
// Preconditions: The caller must hold exactly one reference on all pages in
// fr.
func (f *MemoryFile) Sharing(fr memmap.FileRange) Sharing {
	s := NotShared
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forEachChunk(fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
		unfree := &f.unfreeSmall
		if chunk.huge {
			unfree = &f.unfreeHuge
		}
		unfree.VisitFullRange(chunkFR, func(ufseg unfreeIterator) bool {
			switch uf := ufseg.ValuePtr(); {
			case uf.refs == 1 && !uf.held:
				// Not shared.
			case uf.refs == 2 && uf.held:
				s = SharedWithSave
			default:
				s = Shared
			}
			return s != Shared
		})
		return s != Shared
	})
	return s
}

// saveHolds is the state of the references ("holds") that a background page
// save has on pages in a MemoryFile. All fields are protected by
// MemoryFile.mu.
type saveHolds struct {
	// pf is the background page save that owns the holds. pf is immutable.
	pf *AsyncPagesFileSave

	// heldBytes is the number of bytes in held pages.
	heldBytes uint64

	// orphanBytes is the number of bytes in held pages on which the hold is
	// the only reference.
	orphanBytes uint64

	// peakOrphanBytes is the largest value that orphanBytes has had.
	peakOrphanBytes uint64

	// orphanedBytes is the number of bytes in all pages that have been
	// counted in orphanBytes, including those that no longer are.
	orphanedBytes uint64

	// maxOrphanBytes is the value passed to BeginHolds(). maxOrphanBytes is
	// immutable.
	maxOrphanBytes uint64

	// maxTotalBytes is the largest value that MemoryFile.allocatedBytes plus
	// orphanBytes may have without the save being canceled; see
	// MemoryFile.saveHoldsOverLimitLocked. It is math.MaxUint64 if
	// maxOrphanBytes is NoOrphanLimit. maxTotalBytes is immutable.
	maxTotalBytes uint64

	// canceled is true if the save has been canceled. Holds on pages that
	// were being written at the time remain until those writes complete.
	canceled bool
}

// addSaveHoldLocked takes a hold on all pages in fr that are not already held,
// and returns the number of bytes in those pages.
//
// Preconditions:
//   - f.mu must be locked.
//   - f.saveHolds != nil.
//   - At least one reference must be held on all pages in fr.
func (f *MemoryFile) addSaveHoldLocked(fr memmap.FileRange) uint64 {
	added := uint64(0)
	f.forEachChunk(fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
		unfree := &f.unfreeSmall
		if chunk.huge {
			unfree = &f.unfreeHuge
		}
		unfree.MutateFullRange(chunkFR, func(ufseg unfreeIterator) bool {
			uf := ufseg.ValuePtr()
			if uf.refs == 0 {
				panic(fmt.Sprintf("background page save hold on %v includes unreferenced pages %v\n%s", fr, ufseg.Range(), f.stringLocked()))
			}
			if !uf.held {
				uf.held = true
				uf.refs++
				added += ufseg.Range().Length()
			}
			return true
		})
		return true
	})
	f.saveHolds.heldBytes += added
	return added
}

// orphanSaveHeldLocked is called when the hold of a background page save
// becomes the only reference on pages in fr. It returns true if this exceeds
// the limit on such pages.
//
// Preconditions:
//   - f.mu must be locked.
//   - All pages in fr are held, and have no other references.
func (f *MemoryFile) orphanSaveHeldLocked(fr memmap.FileRange) bool {
	sh := f.saveHolds
	n := fr.Length()
	sh.orphanBytes += n
	sh.orphanedBytes += n
	if sh.orphanBytes > sh.peakOrphanBytes {
		sh.peakOrphanBytes = sh.orphanBytes
	}
	// The pages are no longer the application's.
	f.allocatedBytes -= n
	f.memAcct.MutateFullRange(fr, func(maseg memAcctIterator) bool {
		ma := maseg.ValuePtr()
		if !f.opts.DisableMemoryAccounting && ma.knownCommitted {
			usage.MemoryAccounting.Move(maseg.Range().Length(), usage.System, ma.kind, ma.memCgID)
		}
		ma.kind = usage.System
		return true
	})
	// Nothing but the save needs the pages now, so the sooner they are
	// written, the sooner their memory can be used again.
	sh.pf.bgWriteSoon(fr)
	return f.saveHoldsOverLimitLocked(0)
}

// saveHoldsOverLimitLocked returns true if a background page save that has
// not been canceled keeps more memory allocated than it may, counting extra
// bytes that are about to be allocated as in use by the application. It may
// keep orphans for as long as they and the pages that the application uses
// don't exceed saveHolds.maxTotalBytes together; see BeginHolds().
//
// Preconditions: f.mu must be locked.
func (f *MemoryFile) saveHoldsOverLimitLocked(extra uint64) bool {
	sh := f.saveHolds
	if sh == nil || sh.canceled || sh.orphanBytes == 0 || sh.maxTotalBytes == math.MaxUint64 {
		return false
	}
	total := f.allocatedBytes + sh.orphanBytes
	if total < sh.orphanBytes {
		return true // overflow
	}
	if total += extra; total < extra {
		return true // overflow
	}
	return total > sh.maxTotalBytes
}

// dropSaveHoldsLocked drops the holds of a background page save on pages in
// fr, if any. It returns true if any pages became waste as a result, in which
// case the caller must call f.wakeReleaserLocked().
//
// Preconditions: f.mu must be locked.
func (f *MemoryFile) dropSaveHoldsLocked(fr memmap.FileRange) bool {
	if f.saveHolds == nil {
		return false
	}
	haveWaste := false
	f.forEachChunk(fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
		unwaste := &f.unwasteSmall
		unfree := &f.unfreeSmall
		if chunk.huge {
			unwaste = &f.unwasteHuge
			unfree = &f.unfreeHuge
		}
		unfree.MutateRange(chunkFR, func(ufseg unfreeIterator) bool {
			if f.dropSaveHoldLocked(unwaste, ufseg) {
				haveWaste = true
			}
			return true
		})
		return true
	})
	return haveWaste
}

// dropSaveHoldLocked drops the hold of a background page save on the pages
// represented by ufseg, if they are held. It returns true if the pages became
// waste as a result.
//
// Preconditions:
//   - f.mu must be locked.
//   - f.saveHolds != nil.
//   - unwaste must be the unwasteSet that tracks ufseg.Range().
func (f *MemoryFile) dropSaveHoldLocked(unwaste *unwasteSet, ufseg unfreeIterator) bool {
	uf := ufseg.ValuePtr()
	if !uf.held {
		return false
	}
	sh := f.saveHolds
	fr := ufseg.Range()
	n := fr.Length()
	uf.held = false
	uf.refs--
	sh.heldBytes -= n
	if uf.refs != 0 {
		return false
	}
	// These pages were orphans, so they have already been subtracted from
	// f.allocatedBytes.
	sh.orphanBytes -= n
	f.wasteLocked(unwaste, fr)
	return true
}

// dropAllSaveHoldsLocked drops all holds of the background page save on f, and
// ends its use of f. It returns true if any pages became waste as a result, in
// which case the caller must call f.wakeReleaserLocked().
//
// Preconditions: f.mu must be locked.
func (f *MemoryFile) dropAllSaveHoldsLocked() bool {
	sh := f.saveHolds
	if sh == nil {
		return false
	}
	haveWaste := false
	if sh.heldBytes != 0 {
		for i, unfree := range []*unfreeSet{&f.unfreeSmall, &f.unfreeHuge} {
			unwaste := &f.unwasteSmall
			if i == 1 {
				unwaste = &f.unwasteHuge
			}
			for ufseg := unfree.FirstSegment(); ufseg.Ok(); ufseg = ufseg.NextSegment() {
				if f.dropSaveHoldLocked(unwaste, ufseg) {
					haveWaste = true
				}
			}
			unfree.MergeAll()
		}
	}
	if sh.heldBytes != 0 || sh.orphanBytes != 0 {
		panic(fmt.Sprintf("background page save has %d held bytes and %d orphan bytes after dropping all holds\n%s", sh.heldBytes, sh.orphanBytes, f.stringLocked()))
	}
	f.saveHolds = nil
	return haveWaste
}

// cancelSaveHoldsOverBudgetLocked cancels the background page save that holds
// pages in f, since those pages exceed its memory limit. It returns true if
// any pages became waste as a result, in which case the caller must call
// f.wakeReleaserLocked().
//
// Preconditions:
//   - f.mu must be locked.
//   - f.saveHolds != nil.
func (f *MemoryFile) cancelSaveHoldsOverBudgetLocked() bool {
	sh := f.saveHolds
	orphanBytes := sh.orphanBytes
	haveWaste := sh.pf.cancelLocked(ErrBackgroundSaveOverBudget)
	if sh.canceled {
		log.Warningf("MemoryFile(%p): canceled background page save: %d bytes were kept only for the save and %d bytes are in use by the application, but together they may use %d bytes (memory limit %d bytes, allowance %d bytes)", f, orphanBytes, f.allocatedBytes, sh.maxTotalBytes, f.opts.MemoryLimit, sh.maxOrphanBytes)
	}
	return haveWaste
}

// BackgroundSaveStats describes a background page save.
type BackgroundSaveStats struct {
	// StoppedBytes is the number of bytes of pages written before
	// StartBackground() returned.
	StoppedBytes uint64

	// BackgroundBytes is the number of bytes of pages to be written after
	// StartBackground() returned.
	BackgroundBytes uint64

	// PeakOrphanBytes is the largest number of bytes of pages that were kept
	// allocated only for the save at a time.
	PeakOrphanBytes uint64

	// OrphanedBytes is the number of bytes of pages that the application
	// replaced or freed before they were written.
	OrphanedBytes uint64

	// StoppedDuration is the time taken by StartBackground().
	StoppedDuration time.Duration

	// BackgroundDuration is the time for which saving continued after
	// StartBackground() returned. It is zero until saving ends.
	BackgroundDuration time.Duration
}

// apsBackground is the state of an AsyncPagesFileSave that saves in the
// background.
type apsBackground struct {
	// aw is AsyncPagesFileSave.aw. aw is immutable.
	aw stateio.AsyncOffsetWriter

	// done is closed when saving has ended and all resources used by it have
	// been released. done is immutable.
	done chan struct{}

	// stopped is closed when all pages that are not held have been written,
	// or saving has failed before then. stopped is immutable.
	stopped chan struct{}

	// maxInOrderBytes is the largest number of bytes of held pages that are
	// moved to AsyncPagesFileSave.unsaved in order at a time. Pages that
	// become orphans wait for at most this many bytes to be queued for
	// writing, in addition to the writes that are already queued.
	// maxInOrderBytes is immutable after StartBackground().
	maxInOrderBytes uint64

	// stoppedErr is nil if all pages that are not held have been written, and
	// the reason that they could not be otherwise. stoppedErr is written
	// before stopped is closed, and immutable afterward.
	stoppedErr error

	// The following fields are used only by the goroutine that prepares the
	// save, until StartBackground() starts the async page saver goroutine.

	// f is the MemoryFile in which pages are held; it is nil until
	// BeginHolds() is called. After StartBackground(), f is immutable.
	f *MemoryFile

	// pending holds all queued ranges, in pages file order.
	pending []apsRange

	// holdable holds the ranges in pending that are in f, which are in
	// increasing order of offset.
	holdable []memmap.FileRange

	// The following fields are protected by AsyncPagesFileSave.mu.

	// started is true once StartBackground() has decided when each queued
	// page will be written.
	started bool

	// held holds the ranges of held pages, which are in increasing order of
	// offset in f. It is nil before StartBackground() and after saving has
	// been canceled.
	//
	// Held pages are moved to AsyncPagesFileSave.unsaved, from which they
	// are written, a little at a time once all pages that are not held have
	// been written: those in urgent first, and otherwise in the order of
	// held.
	held []apsRange

	// heldNext is the index in held of the first range of which no part has
	// been moved to AsyncPagesFileSave.unsaved in order or to cur.
	heldNext int

	// cur is the part of held[heldNext-1] that has not been moved to
	// AsyncPagesFileSave.unsaved in order. All held pages before cur.Start
	// have been.
	cur apsRange

	// urgent holds ranges of held pages that are to be written before their
	// turn, since they have become orphans.
	urgent ringdeque.Deque[apsRange]

	// early contains the held pages at or after cur.Start that have been
	// moved to urgent, and so must be skipped when their turn comes.
	early saveEarlySet

	// writingHeld is true once all pages that are not held have been
	// written.
	writingHeld bool

	// If cancelErr is not nil, saving has been canceled for that reason, and
	// the pages file will not be completed.
	cancelErr error

	// The following fields are written by StartBackground() before it starts
	// the async page saver goroutine, and by that goroutine before it closes
	// done; they are immutable afterward.

	// err is the result of saving.
	err error

	// stats describes the save.
	stats BackgroundSaveStats

	// timeStart is the value of gohacks.Nanotime() when StartBackground() was
	// called. timeBackgroundStart is its value when all pages that are not
	// held had been written.
	timeStart           int64
	timeBackgroundStart int64
}

// NewBackgroundPagesFileSave constructs background saving state for the pages
// file aw; see the comment at the top of this file. It takes ownership of aw,
// even if it returns a non-nil error.
//
// The caller must pass the returned AsyncPagesFileSave to MemoryFile.SaveTo()
// for all MemoryFiles to be saved, and then call either BeginHolds() and
// StartBackground(), or Abort().
func NewBackgroundPagesFileSave(aw stateio.AsyncWriter) (*AsyncPagesFileSave, error) {
	ow, ok := aw.(stateio.AsyncOffsetWriter)
	if !ok || aw.NeedRegisterSourceFD() {
		aw.Close()
		return nil, fmt.Errorf("pages file writer %T does not support background page saving", aw)
	}
	apfs, err := newAsyncPagesFileSave(aw, nil /* doneCallback */)
	if err != nil {
		return nil, err
	}
	apfs.bg = &apsBackground{
		aw:              ow,
		done:            make(chan struct{}),
		stopped:         make(chan struct{}),
		maxInOrderBytes: bgMaxInOrderBytes,
	}
	return apfs, nil
}

// BeginHolds must be called after MemoryFile.SaveTo() has returned for all
// MemoryFiles being saved, and before Hold(). f is the MemoryFile whose pages
// may be held.
//
// maxOrphanBytes bounds the memory that saving may cost. Held pages that are
// no longer used by anything else (orphans) are kept for as long as they and
// the pages that the application uses don't exceed, together, f's
// MemoryFileOpts.MemoryLimit plus maxOrphanBytes; if f has no such limit, what
// the application is using when BeginHolds is called takes its place. Saving
// is canceled when they would. So saving never makes f use more than
// maxOrphanBytes beyond what the application may use or, without a limit,
// was using; memory that the application frees can be used for orphans, and
// memory that it newly uses can't. If maxOrphanBytes is NoOrphanLimit, orphans
// are not bounded.
//
// Preconditions: As for StartBackground().
func (apfs *AsyncPagesFileSave) BeginHolds(f *MemoryFile, maxOrphanBytes uint64) error {
	bg := apfs.bg
	if bg.f != nil {
		panic("BeginHolds called twice")
	}
	apfs.mu.Lock()
	bg.pending = make([]apsRange, 0, apfs.unsaved.Len())
	for !apfs.unsaved.Empty() {
		bg.pending = append(bg.pending, apfs.unsaved.PopFront())
	}
	apfs.mu.Unlock()
	end := uint64(0)
	for i := range bg.pending {
		r := &bg.pending[i]
		if r.amfs.f != f {
			continue
		}
		if r.Start < end {
			// MemoryFile.SaveTo() queues pages in increasing order of
			// offset.
			return fmt.Errorf("pages %v of MemoryFile(%p) were queued after offset %#x", r.FileRange, f, end)
		}
		end = r.End
		bg.holdable = append(bg.holdable, r.FileRange)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saveHolds != nil {
		return fmt.Errorf("MemoryFile(%p) has pages held by a previous background page save", f)
	}
	sh := &saveHolds{
		pf:             apfs,
		maxOrphanBytes: maxOrphanBytes,
		maxTotalBytes:  math.MaxUint64,
	}
	if maxOrphanBytes != NoOrphanLimit {
		base := f.opts.MemoryLimit
		if base == 0 {
			base = f.allocatedBytes
		}
		if total := base + maxOrphanBytes; total >= base {
			sh.maxTotalBytes = total
		}
	}
	f.saveHolds = sh
	bg.f = f
	return nil
}

// Hold takes a hold on the pages in fr that are to be saved, so that they are
// written after StartBackground() returns rather than before. fr must be in
// the MemoryFile passed to BeginHolds().
//
// Preconditions:
//   - BeginHolds() has returned nil, and StartBackground() has not been
//     called.
//   - At least one reference must be held on all pages in fr.
//   - From now until either the hold on a page is dropped or all other
//     references on it are, the contents of the page must not change. (A hold
//     is dropped when the page has been written or saving ends, neither of
//     which callers can observe directly; MemoryFile.Sharing() and
//     MemoryFile.HasUniqueRef() report whether pages are still held.)
func (apfs *AsyncPagesFileSave) Hold(fr memmap.FileRange) {
	bg := apfs.bg
	// Find the first queued range that ends after fr.Start.
	i := sort.Search(len(bg.holdable), func(i int) bool {
		return bg.holdable[i].End > fr.Start
	})
	if i == len(bg.holdable) || bg.holdable[i].Start >= fr.End {
		return
	}
	f := bg.f
	f.mu.Lock()
	defer f.mu.Unlock()
	for ; i < len(bg.holdable) && bg.holdable[i].Start < fr.End; i++ {
		f.addSaveHoldLocked(bg.holdable[i].Intersect(fr))
	}
}

// StartBackground writes all queued pages that are not held, and then returns
// while held pages are written in the background. If StartBackground returns a
// non-nil error, saving has failed, and all resources used by it have been
// released.
//
// Preconditions:
//   - BeginHolds() has returned nil.
//   - No pages that were queued by MemoryFile.SaveTo() may have been modified
//     since, and those that are not held must not be modified until
//     StartBackground returns.
func (apfs *AsyncPagesFileSave) StartBackground() error {
	bg := apfs.bg
	f := bg.f
	bg.timeStart = gohacks.Nanotime()

	// Decide when each queued page will be written.
	var (
		queuedBytes  uint64
		stoppedBytes uint64
		heldBytes    uint64
	)
	f.mu.Lock()
	apfs.mu.Lock()
	for i := range bg.pending {
		r := bg.pending[i]
		queuedBytes += r.Length()
		if r.amfs.f != f {
			stoppedBytes += r.Length()
			apfs.unsaved.PushBack(r)
			continue
		}
		f.forEachChunk(r.FileRange, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
			unfree := &f.unfreeSmall
			if chunk.huge {
				unfree = &f.unfreeHuge
			}
			unfree.VisitRange(chunkFR, func(ufseg unfreeIterator) bool {
				if ufseg.ValuePtr().refs == 0 {
					// Not allocated; this is reported below.
					return true
				}
				part := r
				part.FileRange = ufseg.Range().Intersect(chunkFR)
				part.off = r.off + (part.Start - r.Start)
				if ufseg.ValuePtr().held {
					part.held = true
					heldBytes += part.Length()
					if n := len(bg.held); n != 0 && bg.held[n-1].continuedBy(&part) {
						bg.held[n-1].End = part.End
					} else {
						bg.held = append(bg.held, part)
					}
				} else {
					stoppedBytes += part.Length()
					if !apfs.unsaved.Empty() && apfs.unsaved.PeekBackPtr().continuedBy(&part) {
						apfs.unsaved.PeekBackPtr().End = part.End
					} else {
						apfs.unsaved.PushBack(part)
					}
				}
				return true
			})
			return true
		})
	}
	bg.pending = nil
	bg.holdable = nil
	bg.started = true
	err := bg.cancelErr
	if err == nil && stoppedBytes+heldBytes != queuedBytes {
		// Queued pages are allocated, and can't have been freed since they
		// were queued.
		err = fmt.Errorf("%d bytes are queued, but only %d of them are allocated", queuedBytes, stoppedBytes+heldBytes)
	}
	if err == nil && heldBytes != f.saveHolds.heldBytes {
		// Hold() only holds queued pages, and holds can't have been dropped
		// since.
		err = fmt.Errorf("%d bytes are held, but %d held bytes are queued", f.saveHolds.heldBytes, heldBytes)
	}
	apfs.mu.Unlock()
	f.mu.Unlock()
	if err != nil {
		apfs.Abort()
		return fmt.Errorf("failed to start background page saving: %w", err)
	}
	bg.stats.StoppedBytes = stoppedBytes
	bg.stats.BackgroundBytes = heldBytes

	// All ranges have already been queued.
	apfs.stStatus.Notify(apsSTPending | apsSTDone)
	go apfs.main()
	<-bg.stopped
	if bg.stoppedErr != nil {
		<-bg.done
		return bg.stoppedErr
	}
	return nil
}

// continuedBy returns true if next follows r in both its MemoryFile and the
// pages file, so that extending r to next.End represents both.
func (r *apsRange) continuedBy(next *apsRange) bool {
	return r.amfs == next.amfs && r.held == next.held && r.End == next.Start && r.off+r.Length() == next.off
}

// bgMaxInOrderBytes is the default value of apsBackground.maxInOrderBytes.
const bgMaxInOrderBytes = 4 << 20

// bgRefillLocked moves the held pages that should be written next to
// apfs.unsaved. It returns false if there are none.
//
// Preconditions:
//   - apfs.mu must be locked.
//   - apfs.unsaved is empty.
func (apfs *AsyncPagesFileSave) bgRefillLocked() bool {
	bg := apfs.bg
	if !bg.writingHeld {
		return false
	}
	if !bg.urgent.Empty() {
		apfs.unsaved.PushBack(bg.urgent.PopFront())
		return true
	}
	for {
		if bg.cur.Length() == 0 {
			if bg.heldNext == len(bg.held) {
				return false
			}
			bg.cur = bg.held[bg.heldNext]
			bg.heldNext++
		}
		// Skip pages that were written before their turn, and stop at the
		// next ones.
		end := min(bg.cur.End, bg.cur.Start+bg.maxInOrderBytes)
		if seg := bg.early.LowerBoundSegment(bg.cur.Start); seg.Ok() && seg.Start() < end {
			if seg.Start() > bg.cur.Start {
				end = seg.Start()
			} else {
				skipped := memmap.FileRange{bg.cur.Start, min(seg.End(), bg.cur.End)}
				bg.early.RemoveRange(skipped)
				bg.cur.Start = skipped.End
				bg.cur.off += skipped.Length()
				continue
			}
		}
		r := bg.cur
		r.End = end
		bg.cur.Start = end
		bg.cur.off += r.Length()
		apfs.unsaved.PushBack(r)
		return true
	}
}

// bgWriteSoon is called when the held pages in fr have become orphans, to
// have them written before other held pages.
//
// Preconditions: apfs.bg.f.mu must be locked.
func (apfs *AsyncPagesFileSave) bgWriteSoon(fr memmap.FileRange) {
	bg := apfs.bg
	apfs.mu.Lock()
	defer apfs.mu.Unlock()
	// Pages before bg.cur.Start have already been queued. If bg.held is nil,
	// either saving has been canceled, or StartBackground() has not been
	// called, in which case it will queue all held pages in order.
	if fr.Start < bg.cur.Start {
		fr.Start = bg.cur.Start
	}
	if bg.held == nil || fr.Start >= fr.End {
		return
	}
	if bg.cur.Start < bg.cur.End {
		apfs.bgWriteSoonIn(&bg.cur, fr)
	}
	rest := bg.held[bg.heldNext:]
	for i := sort.Search(len(rest), func(i int) bool {
		return rest[i].End > fr.Start
	}); i < len(rest) && rest[i].Start < fr.End; i++ {
		apfs.bgWriteSoonIn(&rest[i], fr)
	}
}

// bgWriteSoonIn implements bgWriteSoon for the pages of fr that are in r,
// which is a range of held pages that have not been queued in order.
//
// Preconditions: apfs.mu must be locked.
func (apfs *AsyncPagesFileSave) bgWriteSoonIn(r *apsRange, fr memmap.FileRange) {
	bg := apfs.bg
	fr = fr.Intersect(r.FileRange)
	for fr.Start < fr.End {
		seg, gap := bg.early.Find(fr.Start)
		if seg.Ok() {
			// Already moved to bg.urgent.
			fr.Start = seg.End()
			continue
		}
		u := *r
		u.FileRange = memmap.FileRange{fr.Start, min(gap.End(), fr.End)}
		u.off = r.off + (u.Start - r.Start)
		bg.early.Insert(gap, u.FileRange, saveEarlyInfo{})
		bg.urgent.PushBack(u)
		fr.Start = u.End
	}
}

// Abort releases all resources used by apfs. It may only be called instead of
// StartBackground().
func (apfs *AsyncPagesFileSave) Abort() {
	bg := apfs.bg
	if err := apfs.aw.Close(); err != nil {
		log.Warningf("Background page saving: stateio.AsyncWriter.Close failed: %v", err)
	}
	if f := bg.f; f != nil {
		f.mu.Lock()
		if f.dropAllSaveHoldsLocked() {
			f.wakeReleaserLocked()
		}
		f.mu.Unlock()
	}
	bg.err = errors.New("background page save aborted")
	bg.stoppedErr = bg.err
	close(bg.stopped)
	close(bg.done)
}

// Cancel causes background saving to fail with the given error, unless it has
// already ended, or has nothing left to do but wait for writes that it has
// issued. Cancel does not wait for saving to end; callers that need to should
// receive from Done().
//
// Preconditions: StartBackground() has returned nil.
func (apfs *AsyncPagesFileSave) Cancel(err error) {
	f := apfs.bg.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if apfs.cancelLocked(err) {
		f.wakeReleaserLocked()
	}
}

// cancelLocked implements Cancel. It returns true if any pages became waste as
// a result, in which case the caller must call f.wakeReleaserLocked().
//
// Preconditions: apfs.bg.f.mu must be locked.
func (apfs *AsyncPagesFileSave) cancelLocked(err error) bool {
	bg := apfs.bg
	f := bg.f
	sh := f.saveHolds
	if sh == nil || sh.pf != apfs {
		// Saving has already ended. Any holds on f are those of a later save.
		return false
	}
	apfs.mu.Lock()
	defer apfs.mu.Unlock()
	// Drop the holds on pages for which no write has been issued now, rather
	// than when the async page saver goroutine observes cancellation, since
	// it may be blocked for an unbounded time by I/O. The holds on pages
	// that are being written are dropped when the writes complete, so that
	// they don't read pages that have been reused.
	haveWaste := false
	// abandoned is true if there are pages that will not be written.
	abandoned := !bg.started
	for _, q := range []*ringdeque.Deque[apsRange]{&apfs.unsaved, &bg.urgent} {
		for !q.Empty() {
			abandoned = true
			if r := q.PopFront(); r.held && f.dropSaveHoldsLocked(r.FileRange) {
				haveWaste = true
			}
		}
	}
	// Of the held pages that have not been queued in order, those in bg.early
	// were in bg.urgent, and have been handled above unless a write has been
	// issued for them.
	dropUnqueued := func(fr memmap.FileRange) {
		for fr.Start < fr.End {
			seg, gap := bg.early.Find(fr.Start)
			if seg.Ok() {
				fr.Start = seg.End()
				continue
			}
			abandoned = true
			end := min(gap.End(), fr.End)
			if f.dropSaveHoldsLocked(memmap.FileRange{fr.Start, end}) {
				haveWaste = true
			}
			fr.Start = end
		}
	}
	dropUnqueued(bg.cur.FileRange)
	for i := bg.heldNext; i < len(bg.held); i++ {
		dropUnqueued(bg.held[i].FileRange)
	}
	if !abandoned {
		// A write has been issued for every page, so there is nothing to
		// give up, and saving ends by itself when those writes do.
		return false
	}
	sh.canceled = true
	if bg.cancelErr == nil {
		bg.cancelErr = err
	}
	bg.held = nil
	bg.heldNext = 0
	bg.cur = apsRange{}
	bg.early.RemoveAll()
	return haveWaste
}

// Done returns a channel that is closed when background saving has ended, and
// all resources used by it have been released.
//
// Preconditions: StartBackground() has returned nil.
func (apfs *AsyncPagesFileSave) Done() <-chan struct{} {
	return apfs.bg.done
}

// Err returns nil if background saving wrote the whole pages file, and the
// reason that it did not otherwise.
//
// Preconditions: The channel returned by Done() has been closed.
func (apfs *AsyncPagesFileSave) Err() error {
	return apfs.bg.err
}

// Stats returns a description of background saving.
//
// Preconditions: The channel returned by Done() has been closed.
func (apfs *AsyncPagesFileSave) Stats() BackgroundSaveStats {
	return apfs.bg.stats
}

// bgNextPhase is called by the async page saver goroutine when it has no
// more pages to write. It returns false if the pages file is complete, and
// true if the goroutine must go on.
func (apfs *AsyncPagesFileSave) bgNextPhase() bool {
	bg := apfs.bg
	apfs.mu.Lock()
	defer apfs.mu.Unlock()
	if bg.cancelErr != nil {
		// There are no more pages to write because saving was canceled,
		// which the goroutine handles before it does anything else.
		return true
	}
	if bg.writingHeld {
		return false
	}
	bg.writingHeld = true
	bg.timeBackgroundStart = gohacks.Nanotime()
	bg.stats.StoppedDuration = time.Duration(bg.timeBackgroundStart - bg.timeStart)
	log.Infof("Background page saving: wrote %d bytes in %s before resuming; %d bytes remain", bg.stats.StoppedBytes, bg.stats.StoppedDuration.Round(time.Millisecond), bg.stats.BackgroundBytes)
	close(bg.stopped)
	// The async page saver goroutine takes held pages from bg.held by
	// calling bgRefillLocked().
	return len(bg.held) != 0
}

// bgDropHolds is called by the async page saver goroutine to drop the holds on
// pages in frs, which have been written.
func (apfs *AsyncPagesFileSave) bgDropHolds(frs []memmap.FileRange) {
	f := apfs.bg.f
	haveWaste := false
	f.mu.Lock()
	for _, fr := range frs {
		if f.dropSaveHoldsLocked(fr) {
			haveWaste = true
		}
	}
	if haveWaste {
		f.wakeReleaserLocked()
	}
	f.mu.Unlock()
}

// bgEnd is called by the async page saver goroutine when saving has ended,
// after apfs.aw has been closed.
func (apfs *AsyncPagesFileSave) bgEnd() {
	bg := apfs.bg
	f := bg.f
	now := gohacks.Nanotime()
	f.mu.Lock()
	apfs.mu.Lock()
	if apfs.err == nil {
		// Cancellation may have removed ranges from apfs.unsaved, in which
		// case the pages file is incomplete even though all writes that were
		// issued succeeded.
		apfs.err = bg.cancelErr
	}
	stopped := bg.writingHeld
	bg.writingHeld = true
	apfs.mu.Unlock()
	if sh := f.saveHolds; sh != nil {
		bg.stats.PeakOrphanBytes = sh.peakOrphanBytes
		bg.stats.OrphanedBytes = sh.orphanedBytes
	}
	if f.dropAllSaveHoldsLocked() {
		f.wakeReleaserLocked()
	}
	f.mu.Unlock()
	bg.err = apfs.err
	if !stopped {
		// Saving only ends before all pages that are not held have been
		// written if it fails.
		if bg.err == nil {
			bg.err = errors.New("background page saving ended early")
		}
		log.Warningf("Background page saving failed before resuming: %v", bg.err)
		bg.stats.StoppedDuration = time.Duration(now - bg.timeStart)
		bg.stoppedErr = bg.err
		close(bg.stopped)
		close(bg.done)
		return
	}
	bg.stats.BackgroundDuration = time.Duration(now - bg.timeBackgroundStart)
	if bg.err != nil {
		log.Warningf("Background page saving failed %s after resuming: %v", bg.stats.BackgroundDuration.Round(time.Millisecond), bg.err)
	} else {
		log.Infof("Background page saving completed %s after resuming (%d bytes, %.3f MB/s); the application replaced or freed %d bytes before they were written, of which at most %d bytes were kept for the save at a time", bg.stats.BackgroundDuration.Round(time.Millisecond), bg.stats.BackgroundBytes, float64(bg.stats.BackgroundBytes)*1e-6/bg.stats.BackgroundDuration.Seconds(), bg.stats.OrphanedBytes, bg.stats.PeakOrphanBytes)
	}
	close(bg.done)
}

// saveEarlyInfo is the value type of apsBackground.early.
type saveEarlyInfo struct{}

type saveEarlySetFunctions struct{}

func (saveEarlySetFunctions) MinKey() uint64 {
	return 0
}

func (saveEarlySetFunctions) MaxKey() uint64 {
	return math.MaxUint64
}

func (saveEarlySetFunctions) ClearValue(val *saveEarlyInfo) {
}

func (saveEarlySetFunctions) Merge(_ memmap.FileRange, _ saveEarlyInfo, _ memmap.FileRange, _ saveEarlyInfo) (saveEarlyInfo, bool) {
	return saveEarlyInfo{}, true
}

func (saveEarlySetFunctions) Split(_ memmap.FileRange, _ saveEarlyInfo, _ uint64) (saveEarlyInfo, saveEarlyInfo) {
	return saveEarlyInfo{}, saveEarlyInfo{}
}
