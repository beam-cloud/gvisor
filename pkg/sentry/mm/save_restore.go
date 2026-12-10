// Copyright 2018 The gVisor Authors.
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
	goContext "context"
	"fmt"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
)

// InvalidateUnsavable invokes memmap.Mappable.InvalidateUnsavable on all
// Mappables mapped by mm.
func (mm *MemoryManager) InvalidateUnsavable(ctx context.Context) error {
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	for vseg := mm.vmas.FirstSegment(); vseg.Ok(); vseg = vseg.NextSegment() {
		if vma := vseg.ValuePtr(); vma.mappable != nil {
			if err := vma.mappable.InvalidateUnsavable(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

// WriteProtectPrivatePages makes private memory mapped by mm copy-on-write, as
// Fork does, and calls hold with each range of pages in mm's MemoryFile that
// mm can consequently no longer modify in place. Background page saving (see
// pgalloc.NewBackgroundPagesFileSave) uses it to write those pages after the
// application has resumed: hold takes a reference on the pages, after which a
// write to one of them is redirected to a copy for as long as the reference is
// held, and takes ownership of the page again once it has been dropped.
//
// Two kinds of pages are left writable, and are not passed to hold:
//
//   - Pages that may be pinned (see Pin), since their contents can be changed
//     by whoever pinned them.
//
//   - Pages of the usertrap table (memmap.UsertrapTableName). A thread may
//     be executing in the table when the sentry next writes to it, and a
//     write to a copy-on-write page replaces the page, which unmaps it under
//     that thread.
//
// Preconditions: The kernel must be paused.
func (mm *MemoryManager) WriteProtectPrivatePages(hold func(fr memmap.FileRange)) {
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	mm.activeMu.Lock()
	defer mm.activeMu.Unlock()

	var usertrapARs []hostarch.AddrRange
	for vseg := mm.vmas.FirstSegment(); vseg.Ok(); vseg = vseg.NextSegment() {
		if vseg.ValuePtr().name == memmap.UsertrapTableName {
			usertrapARs = append(usertrapARs, vseg.Range())
		}
	}

	var unmapAR hostarch.AddrRange
	changed := false
	for pseg := mm.pmas.FirstSegment(); pseg.Ok(); pseg = pseg.NextSegment() {
		pma := pseg.ValuePtr()
		if !pma.private {
			// The pages belong to something else, such as a file, which can
			// still modify them.
			continue
		}

		// Skip usertrap table ranges that end before pseg. Since pmas are
		// visited in increasing order, they can't overlap any later pmas.
		for len(usertrapARs) != 0 && usertrapARs[0].End <= pseg.Start() {
			usertrapARs = usertrapARs[1:]
		}
		if len(usertrapARs) != 0 && usertrapARs[0].Overlaps(pseg.Range()) {
			changed = true
			if tar := usertrapARs[0]; pseg.Start() < tar.Start {
				// Isolate the pages preceding tar and fall through to protect
				// only those; the remainder of the pma is revisited on the
				// next iteration.
				pseg = mm.pmas.Isolate(pseg, hostarch.AddrRange{pseg.Start(), tar.Start})
				pma = pseg.ValuePtr()
			} else {
				// Skip the pages in tar.
				pseg = mm.pmas.Isolate(pseg, pseg.Range().Intersect(tar))
				continue
			}
		}

		if !pma.needCOW {
			// As in Fork, possibly-pinned pages are exactly those in private
			// non-copy-on-write pmas with more than one reference. Unlike
			// Fork, check for them even if mm.hasPinned is false: whatever
			// holds the other reference can reach the pages without this
			// MemoryManager knowing, and the check is cheap next to a save.
			if sfr, ok := mm.mf.FirstSharedRange(pseg.fileRange()); ok {
				sar := hostarch.AddrRange{
					Start: pseg.Start() + hostarch.Addr(sfr.Start-pma.off),
					End:   pseg.Start() + hostarch.Addr(sfr.End-pma.off),
				}
				changed = true
				if sar.Start > pseg.Start() {
					// Isolate the pages preceding sar and fall through to
					// protect only those; the remainder of the pma is
					// revisited on the next iteration.
					pseg = mm.pmas.Isolate(pseg, hostarch.AddrRange{pseg.Start(), sar.Start})
					pma = pseg.ValuePtr()
				} else {
					// Skip the possibly-pinned pages.
					pseg = mm.pmas.Isolate(pseg, sar)
					continue
				}
			}
			changed = true
			pma.needCOW = true
			if pma.effectivePerms.Write {
				// As in Fork, merge consecutive AddrRanges across pma
				// boundaries, but don't unmap more than is necessary.
				if unmapAR.End == pseg.Start() {
					unmapAR.End = pseg.End()
				} else {
					mm.unmapASLocked(unmapAR)
					unmapAR = pseg.Range()
				}
				pma.effectivePerms.Write = false
			}
			pma.maxPerms.Write = false
		}
		hold(pseg.fileRange())
	}
	mm.unmapASLocked(unmapAR)
	if changed {
		// Besides undoing the splits above, this merges the pmas that
		// taking ownership of parts of a copy-on-write pma has split (see
		// takePMAOwnershipLocked) once they are all copy-on-write again, so
		// that repeated saves don't leave pmas ever more fragmented. Merge
		// within each vma only: copy-on-write pmas don't record whether
		// their vma allows writing, so pmas of vmas that differ in this
		// could otherwise be merged, and would later take the permissions
		// of whichever vma is written to first.
		for vseg := mm.vmas.FirstSegment(); vseg.Ok(); vseg = vseg.NextSegment() {
			mm.pmas.MergeInsideRange(vseg.Range())
		}
	}
}

// afterLoad is invoked by stateify.
func (mm *MemoryManager) afterLoad(ctx goContext.Context) {
	mm.mf = pgalloc.MemoryFileFromContext(ctx)
	mm.haveASIO = mm.p.SupportsAddressSpaceIO()
	if mm.users.Load() != 0 {
		as, err := mm.p.NewAddressSpace()
		if err != nil {
			panic(fmt.Sprintf("failed to create AddressSpace after restore: %v", err))
		}
		mm.as = as
	}
}

// afterLoad is invoked by stateify.
func (m *SpecialMappable) afterLoad(ctx goContext.Context) {
	m.mf = pgalloc.MemoryFileFromContext(ctx)
}

const (
	vmaRealPermsRead = 1 << iota
	vmaRealPermsWrite
	vmaRealPermsExecute
	vmaEffectivePermsRead
	vmaEffectivePermsWrite
	vmaEffectivePermsExecute
	vmaMaxPermsRead
	vmaMaxPermsWrite
	vmaMaxPermsExecute
	vmaPrivate
	vmaGrowsDown
	vmaIsStack
)

func (v *vma) saveRealPerms() int {
	var b int
	if v.realPerms.Read {
		b |= vmaRealPermsRead
	}
	if v.realPerms.Write {
		b |= vmaRealPermsWrite
	}
	if v.realPerms.Execute {
		b |= vmaRealPermsExecute
	}
	if v.effectivePerms.Read {
		b |= vmaEffectivePermsRead
	}
	if v.effectivePerms.Write {
		b |= vmaEffectivePermsWrite
	}
	if v.effectivePerms.Execute {
		b |= vmaEffectivePermsExecute
	}
	if v.maxPerms.Read {
		b |= vmaMaxPermsRead
	}
	if v.maxPerms.Write {
		b |= vmaMaxPermsWrite
	}
	if v.maxPerms.Execute {
		b |= vmaMaxPermsExecute
	}
	if v.private {
		b |= vmaPrivate
	}
	if v.growsDown {
		b |= vmaGrowsDown
	}
	if v.isStack {
		b |= vmaIsStack
	}
	return b
}

func (v *vma) loadRealPerms(_ goContext.Context, b int) {
	if b&vmaRealPermsRead > 0 {
		v.realPerms.Read = true
	}
	if b&vmaRealPermsWrite > 0 {
		v.realPerms.Write = true
	}
	if b&vmaRealPermsExecute > 0 {
		v.realPerms.Execute = true
	}
	if b&vmaEffectivePermsRead > 0 {
		v.effectivePerms.Read = true
	}
	if b&vmaEffectivePermsWrite > 0 {
		v.effectivePerms.Write = true
	}
	if b&vmaEffectivePermsExecute > 0 {
		v.effectivePerms.Execute = true
	}
	if b&vmaMaxPermsRead > 0 {
		v.maxPerms.Read = true
	}
	if b&vmaMaxPermsWrite > 0 {
		v.maxPerms.Write = true
	}
	if b&vmaMaxPermsExecute > 0 {
		v.maxPerms.Execute = true
	}
	if b&vmaPrivate > 0 {
		v.private = true
	}
	if b&vmaGrowsDown > 0 {
		v.growsDown = true
	}
	if b&vmaIsStack > 0 {
		v.isStack = true
	}
}

func (p *pma) saveFile() checkpoint.ResourceID {
	mf, ok := p.file.(*pgalloc.MemoryFile)
	if !ok {
		// InvalidateUnsavable should have caused all such pmas to be
		// invalidated.
		panic(fmt.Sprintf("Can't save pma with non-MemoryFile of type %T", p.file))
	}
	if !mf.IsSavable() {
		panic(fmt.Sprintf("Can't save pma because its MemoryFile is not savable: %v", mf))
	}
	return mf.ResourceID()
}

func (p *pma) loadFile(ctx goContext.Context, resourceID checkpoint.ResourceID) {
	if !resourceID.Ok() {
		p.file = pgalloc.MemoryFileFromContext(ctx)
		return
	}
	mfmap := pgalloc.MemoryFileMapFromContext(ctx)
	mf, ok := mfmap[resourceID]
	if !ok {
		panic(fmt.Sprintf("can't restore pma because its MemoryFile's resource ID %q was not found in CtxMemoryFileMap", resourceID))
	}
	p.file = mf
}
