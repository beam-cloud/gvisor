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

package kernel

import (
	"errors"
	"fmt"
	"time"

	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/mm"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
)

// ErrBackgroundPageSaveSuperseded is the error with which a background page
// save fails when another save begins before it has ended.
var ErrBackgroundPageSaveSuperseded = errors.New("background page save canceled: another save was started")

// BackgroundPageSaveOpts contains options for saving pages in the background;
// see Kernel.SaveTo.
type BackgroundPageSaveOpts struct {
	// Memory bounds the memory that the save may cost, in bytes. Pages that
	// the application replaces or frees before they have been written are
	// kept until they are; Memory is how far they and the application's
	// memory may together exceed the sandbox's memory limit or, if it has
	// none, the memory that the application is using when the save begins.
	// So the save can always use memory that the application has freed, or
	// that its limit leaves unused, but when the application needs that
	// memory, the save is canceled rather than the application being made to
	// wait or fail. See pgalloc.AsyncPagesFileSave.BeginHolds.
	//
	// If Memory is negative, it is zero if the sandbox has a memory limit,
	// and unlimited otherwise.
	Memory int64

	// Token is an arbitrary string by which the caller can later identify
	// the save; see BackgroundPageSave.Token.
	Token string
}

// BackgroundPageSave represents a save whose pages file is completed after
// the application has resumed.
type BackgroundPageSave struct {
	// ID identifies the save among those of its Kernel since the sandbox
	// started or was restored. IDs are positive.
	ID uint64

	// Token is BackgroundPageSaveOpts.Token. Unlike ID, it can identify the
	// save among those of other sandboxes, including earlier incarnations of
	// this one, if the caller chooses it accordingly.
	Token string

	apfs *pgalloc.AsyncPagesFileSave
}

// Done returns a channel that is closed when the save has ended, whether or
// not it succeeded, and holds no more resources.
func (s *BackgroundPageSave) Done() <-chan struct{} {
	return s.apfs.Done()
}

// Err returns nil if the pages file is complete, and the reason that it is
// not otherwise.
//
// Preconditions: The channel returned by Done() has been closed.
func (s *BackgroundPageSave) Err() error {
	return s.apfs.Err()
}

// Stats returns a description of the save.
//
// Preconditions: The channel returned by Done() has been closed.
func (s *BackgroundPageSave) Stats() pgalloc.BackgroundSaveStats {
	return s.apfs.Stats()
}

// Cancel makes the save fail with the given error, unless it has already
// ended. It does not wait for the save to end.
func (s *BackgroundPageSave) Cancel(err error) {
	s.apfs.Cancel(err)
}

// BackgroundPageSave returns the most recent save for which pages were saved
// in the background, or nil if there is none.
//
// +checklocksexclude:k.checkpointMu
// +checklocksexclude:k.CheckpointWait.mu
func (k *Kernel) BackgroundPageSave() *BackgroundPageSave {
	k.checkpointMu.Lock()
	defer k.checkpointMu.Unlock()
	return k.backgroundPageSave
}

// CancelBackgroundPageSave makes the background page save in progress fail
// with the given error, if there is one, and waits for it to end. Saves must
// do this before they begin: pages can't be saved again while they are still
// being saved, and the save in progress would be superseded in any case.
//
// +checklocksexclude:k.checkpointMu
// +checklocksexclude:k.CheckpointWait.mu
func (k *Kernel) CancelBackgroundPageSave(err error) {
	s := k.BackgroundPageSave()
	if s == nil {
		return
	}
	select {
	case <-s.Done():
		return
	default:
	}
	log.Infof("Canceling background page save %d: %v", s.ID, err)
	start := time.Now()
	s.Cancel(err)
	<-s.Done()
	log.Infof("Background page save %d ended %s after being canceled", s.ID, time.Since(start).Round(time.Millisecond))
}

// startBackgroundPageSave starts writing the pages queued in apfs, and returns
// once those that the application can still modify in place have been
// written. It takes ownership of apfs, even if it returns a non-nil error.
//
// Preconditions:
//   - As for SaveTo.
//   - Everything in the checkpoint but the pages file has been written.
//
// +checklocksexclude:k.checkpointMu
// +checklocksexclude:k.CheckpointWait.mu
// +checklocksexclude:k.tasks.mu
func (k *Kernel) startBackgroundPageSave(apfs *pgalloc.AsyncPagesFileSave, opts *BackgroundPageSaveOpts) (*BackgroundPageSave, error) {
	maxOrphanBytes := uint64(pgalloc.NoOrphanLimit)
	if opts.Memory >= 0 {
		maxOrphanBytes = uint64(opts.Memory)
	} else if k.mf.MemoryLimit() != 0 {
		maxOrphanBytes = 0
	}
	if err := apfs.BeginHolds(k.mf, maxOrphanBytes); err != nil {
		apfs.Abort()
		return nil, fmt.Errorf("failed to start background page saving: %w", err)
	}

	// Stop the application from modifying its private memory in place, which
	// is nearly all of the memory to be written. This must follow saving of
	// MemoryManagers, since it changes state that would otherwise be saved,
	// and of MemoryFile metadata, since it takes references on pages.
	protectStart := time.Now()
	mms := k.pausedMemoryManagers()
	for _, memMgr := range mms {
		memMgr.WriteProtectPrivatePages(apfs.Hold)
	}
	log.Infof("Making private memory of %d address spaces copy-on-write took [%s].", len(mms), time.Since(protectStart))

	// Write everything else before the application runs again.
	if err := apfs.StartBackground(); err != nil {
		return nil, err
	}

	k.checkpointMu.Lock()
	defer k.checkpointMu.Unlock()
	k.backgroundPageSaves++
	s := &BackgroundPageSave{
		ID:    k.backgroundPageSaves,
		Token: opts.Token,
		apfs:  apfs,
	}
	k.backgroundPageSave = s
	return s, nil
}

// pausedMemoryManagers returns the MemoryManagers of all tasks.
//
// Preconditions: The kernel must be paused.
//
// +checklocksexclude:k.tasks.mu
func (k *Kernel) pausedMemoryManagers() []*mm.MemoryManager {
	var mms []*mm.MemoryManager
	seen := make(map[*mm.MemoryManager]struct{})
	add := func(memMgr *mm.MemoryManager) {
		if memMgr == nil {
			return
		}
		if _, ok := seen[memMgr]; !ok {
			seen[memMgr] = struct{}{}
			mms = append(mms, memMgr)
		}
	}
	k.tasks.mu.RLock()
	defer k.tasks.mu.RUnlock()
	for t := range k.tasks.Root.tids {
		// We can skip locking Task.mu here since the kernel is paused.
		add(t.image.MemoryManager)
		if r, ok := t.runState.(*runExecveAfterSiblingExitStop); ok {
			add(r.image.MemoryManager)
		}
	}
	return mms
}
