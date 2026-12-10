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

// This file holds the tests for checkpoints whose pages are saved in the
// background, after the container has resumed.

package container

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sentry/state/checkpointfiles"
	"gvisor.dev/gvisor/pkg/state/statefile"
	"gvisor.dev/gvisor/pkg/test/testutil"
	"gvisor.dev/gvisor/runsc/boot"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/sandbox"
	"gvisor.dev/gvisor/runsc/specutils"
)

const (
	// churnRegions and churnRegionMB are the private memory of the
	// application under test, and churnSharedMB is its shared memory.
	churnRegions  = 4
	churnRegionMB = 16
	churnSharedMB = 8

	churnTimeout = 3 * time.Minute
)

// churn is an application that rewrites its memory continuously and fails
// when it finds anything in it but what it last wrote there; see memory-churn
// in test_app. A restored copy of it fails if its memory is not all from the
// same instant, and it fails itself if a checkpoint damages its memory.
type churn struct {
	conf      *config.Config
	spec      *specs.Spec
	bundleDir string
	statusDir string
}

// newChurn prepares the application. regionMB is the size of each of its
// private regions, and memoryLimit, if given, the memory in bytes that its
// sandbox may use.
func newChurn(t *testing.T, conf *config.Config, regionMB int, memoryLimit ...uint64) *churn {
	t.Helper()
	app, err := testutil.FindFile("test/cmd/test_app/test_app")
	if err != nil {
		t.Fatalf("error finding test_app: %v", err)
	}
	// The status directory is a tmpfs, so that it is saved and restored
	// with the memory that it describes.
	statusDir := makeTempDir(t, "churn-status")
	spec := testutil.NewSpecWithArgs(app, "memory-churn",
		"--status-dir="+statusDir,
		fmt.Sprintf("--regions=%d", churnRegions),
		fmt.Sprintf("--region-mb=%d", regionMB),
		fmt.Sprintf("--shared-mb=%d", churnSharedMB))
	spec.Mounts = append(spec.Mounts, specs.Mount{Type: "tmpfs", Destination: statusDir})
	if len(memoryLimit) > 0 {
		spec.Annotations[specutils.AnnotationTotalMemory] = strconv.FormatUint(memoryLimit[0], 10)
		// The sandbox has a limit of its own only if its container has
		// one. This one leaves the sandbox's to be reached first.
		hostLimit := int64(4 * memoryLimit[0])
		spec.Linux = &specs.Linux{Resources: &specs.LinuxResources{Memory: &specs.LinuxMemory{Limit: &hostLimit}}}
	}
	return &churn{
		conf:      conf,
		spec:      spec,
		bundleDir: setupBundle(t, conf, spec),
		statusDir: statusDir,
	}
}

// start starts the application and waits until it has rewritten all of its
// memory at least once.
func (c *churn) start(t *testing.T) *Container {
	t.Helper()
	cont := startContainer(t, c.conf, c.spec, c.bundleDir)
	c.waitRounds(t, cont, 1)
	return cont
}

// rounds returns how many times the application in cont has rewritten all of
// its memory. It fails the test if the application has found its memory
// damaged.
func (c *churn) rounds(t *testing.T, cont *Container) uint64 {
	t.Helper()
	script := fmt.Sprintf("if [ -e %[1]q/failed ]; then echo failed; cat %[1]q/failed; elif [ -e %[1]q/rounds ]; then cat %[1]q/rounds; else echo 0; fi", c.statusDir)
	out, err := executeCombinedOutput(c.conf, cont, nil, "/bin/bash", "-c", script)
	if err != nil {
		t.Fatalf("error reading the status of the application: %v, output: %q", err, out)
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		t.Fatalf("the application has no status")
	}
	if fields[0] == "failed" {
		t.Fatalf("the application found its memory damaged: %s", out)
	}
	rounds, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		t.Fatalf("unexpected status of the application: %q", out)
	}
	return rounds
}

// waitRounds waits until the application in cont has rewritten all of its
// memory at least n times, and returns how many times it has.
func (c *churn) waitRounds(t *testing.T, cont *Container, n uint64) uint64 {
	t.Helper()
	deadline := time.Now().Add(churnTimeout)
	for {
		rounds := c.rounds(t, cont)
		if rounds >= n {
			return rounds
		}
		if time.Now().After(deadline) {
			t.Fatalf("the application has rewritten its memory %d times after %s, want %d", rounds, churnTimeout, n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// verify waits until the application in cont has checked all of the memory
// that it has now: each round checks what the round before wrote, and the
// round in progress has checked only part of it.
func (c *churn) verify(t *testing.T, cont *Container) {
	t.Helper()
	c.waitRounds(t, cont, c.rounds(t, cont)+2)
}

// restore restores the application from the image in dir into a new
// container, and checks that the memory it was restored with is intact.
func (c *churn) restore(t *testing.T, dir string, direct bool) {
	t.Helper()
	cont := newContainer(t, c.conf, c.spec, c.bundleDir)
	defer cont.Destroy()
	if direct {
		// As a restore that must not wait for the image does.
		if err := cont.Restore(c.conf, dir, true /* direct */, true /* background */, nil /* networkArgs */); err != nil {
			t.Fatalf("error restoring container from %q: %v", dir, err)
		}
		if err := cont.WaitRestore(); err != nil {
			t.Fatalf("error waiting for the restore from %q: %v", dir, err)
		}
	} else if err := cont.Restore(c.conf, dir, false /* direct */, false /* background */, nil /* networkArgs */); err != nil {
		t.Fatalf("error restoring container from %q: %v", dir, err)
	}
	c.verify(t, cont)
}

// checkCannotRestore checks that the image in dir, which is incomplete, is
// refused.
func (c *churn) checkCannotRestore(t *testing.T, dir string) {
	t.Helper()
	cont := newContainer(t, c.conf, c.spec, c.bundleDir)
	defer cont.Destroy()
	if err := cont.Restore(c.conf, dir, false /* direct */, false /* background */, nil /* networkArgs */); err == nil {
		t.Fatalf("restored a container from the incomplete image in %q", dir)
	}
}

// churnPrivateBytes returns the size of the application's private regions.
func churnPrivateBytes(regionMB int) uint64 {
	return churnRegions * uint64(regionMB) << 20
}

// backgroundSaveOpts returns options for a checkpoint whose pages are saved
// in the background, with no bound on the memory that this may take.
func backgroundSaveOpts(direct bool) sandbox.CheckpointOpts {
	return sandbox.CheckpointOpts{
		Resume:                true,
		Compression:           statefile.CompressionLevelNone,
		Direct:                direct,
		BackgroundPages:       true,
		BackgroundPagesMemory: -1,
	}
}

// checkImageComplete checks that the image in dir is marked as complete, or
// as incomplete.
func checkImageComplete(t *testing.T, dir string, want bool) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("error reading image directory: %v", err)
	}
	var names []string
	complete, incomplete := false, 0
	for _, entry := range entries {
		names = append(names, entry.Name())
		switch {
		case entry.Name() == checkpointfiles.StateFileName:
			complete = true
		case strings.HasPrefix(entry.Name(), checkpointfiles.IncompleteStateFilePrefix):
			incomplete++
		}
	}
	if want && (!complete || incomplete != 0) {
		t.Fatalf("image in %q is not marked as complete: it holds %v", dir, names)
	}
	if !want && (complete || incomplete != 1) {
		t.Fatalf("image in %q is not marked as incomplete: it holds %v", dir, names)
	}
}

// directIOConfigs returns the configurations to test background saving with,
// by name: each platform, writing the pages file through the page cache and,
// if the test directory allows, with O_DIRECT.
func directIOConfigs(t *testing.T) map[string]*config.Config {
	directIO := true
	probe, err := os.CreateTemp(testutil.TmpDir(), "direct")
	if err != nil {
		t.Fatalf("os.CreateTemp failed: %v", err)
	}
	probe.Close()
	defer os.Remove(probe.Name())
	if fd, err := unix.Open(probe.Name(), unix.O_WRONLY|unix.O_DIRECT, 0); err != nil {
		t.Logf("not testing with O_DIRECT, which %q does not support: %v", testutil.TmpDir(), err)
		directIO = false
	} else {
		unix.Close(fd)
	}
	cs := configs(t, true /* noOverlay */)
	if directIO {
		for name, conf := range configs(t, true /* noOverlay */) {
			cs[name+directIOConfigSuffix] = conf
		}
	}
	return cs
}

// directIOConfigSuffix ends the names of the configurations of
// directIOConfigs that are to be tested with O_DIRECT.
const directIOConfigSuffix = "-directio"

// makeTempDir creates a temporary directory that is removed when the test
// finishes. The directory is world-accessible because the sandboxed
// application may run as a different user than the test.
func makeTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp(testutil.TmpDir(), prefix)
	if err != nil {
		t.Fatalf("os.MkdirTemp(%q) failed: %v", prefix, err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatalf("error chmoding %q: %v", dir, err)
	}
	return dir
}

// setupBundle creates the root and bundle directories for spec and returns the
// bundle directory. Note that it also sets conf.RootDir, so containers created
// afterwards all share the same root directory.
func setupBundle(t *testing.T, conf *config.Config, spec *specs.Spec) string {
	t.Helper()
	_, bundleDir, cleanup, err := testutil.SetupContainer(spec, conf)
	if err != nil {
		t.Fatalf("error setting up container: %v", err)
	}
	t.Cleanup(cleanup)
	return bundleDir
}

// newContainer creates a container for spec with a random ID. The container is
// destroyed when the test finishes.
func newContainer(t *testing.T, conf *config.Config, spec *specs.Spec, bundleDir string) *Container {
	t.Helper()
	cont, err := New(conf, Args{
		ID:        testutil.RandomContainerID(),
		Spec:      spec,
		BundleDir: bundleDir,
	})
	if err != nil {
		t.Fatalf("error creating container: %v", err)
	}
	t.Cleanup(func() { cont.Destroy() })
	return cont
}

// startContainer creates and starts a container for spec. See newContainer.
func startContainer(t *testing.T, conf *config.Config, spec *specs.Spec, bundleDir string) *Container {
	t.Helper()
	cont := newContainer(t, conf, spec, bundleDir)
	if err := cont.Start(conf); err != nil {
		t.Fatalf("error starting container: %v", err)
	}
	return cont
}

// TestBackgroundSave takes checkpoints of an application one after another
// while it runs, as periodic snapshots are taken, and restores them.
func TestBackgroundSave(t *testing.T) {
	for name, conf := range directIOConfigs(t) {
		t.Run(name, func(t *testing.T) {
			direct := strings.HasSuffix(name, directIOConfigSuffix)
			c := newChurn(t, conf, churnRegionMB)
			cont := c.start(t)

			// Three saves, and then more until the application has written
			// to memory that a save had yet to write: with direct I/O a save
			// can take less time than the application takes to run again.
			const minSaves, maxSaves = 3, 20
			var dirs []string
			replaced := uint64(0)
			for i := 0; i < minSaves || (replaced == 0 && i < maxSaves); i++ {
				dir := makeTempDir(t, "image")
				dirs = append(dirs, dir)
				start := time.Now()
				if err := cont.Checkpoint(conf, dir, backgroundSaveOpts(direct)); err != nil {
					t.Fatalf("checkpoint %d: %v", i, err)
				}
				stopped := time.Since(start)
				// Until the pages file is complete, the image can't be
				// restored.
				checkImageComplete(t, dir, false)
				if i == 0 {
					c.checkCannotRestore(t, dir)
				}

				res, err := cont.WaitBackgroundSave(dir, false /* cancel */)
				if err != nil {
					t.Fatalf("checkpoint %d: waiting for background save: %v", i, err)
				}
				if res == nil || res.Failure != "" {
					t.Fatalf("checkpoint %d: background save returned %+v, want a result without a failure", i, res)
				}
				t.Logf("checkpoint %d returned after %s: %+v", i, stopped.Round(time.Millisecond), *res)
				checkImageComplete(t, dir, true)
				// All of the application's private memory can be written
				// while it runs.
				if want := churnPrivateBytes(churnRegionMB); res.BackgroundBytes < want {
					t.Errorf("checkpoint %d: %d bytes were written in the background, want at least %d", i, res.BackgroundBytes, want)
				}
				if res.PeakHeldBytes > res.ReplacedBytes {
					t.Errorf("checkpoint %d: at most %d bytes were kept for the save at a time, but only %d bytes were replaced", i, res.PeakHeldBytes, res.ReplacedBytes)
				}
				replaced += res.ReplacedBytes

				// Waiting again finds the image complete.
				if res, err := cont.WaitBackgroundSave(dir, false /* cancel */); err != nil || res != nil {
					t.Errorf("checkpoint %d: waiting again for background save returned (%+v, %v), want (nil, nil)", i, res, err)
				}

				// The application has kept writing to memory while it was
				// being saved, which must not have changed what it holds.
				c.verify(t, cont)
			}
			// The application rewrites its memory all the time, so some of
			// what a save holds is replaced before it is written.
			if replaced == 0 {
				t.Errorf("the application did not replace any memory before it was written during %d saves", len(dirs))
			}
			cont.Destroy()

			// Each image holds the application as it was when it was
			// stopped for that checkpoint, whatever happened afterward.
			c.restore(t, dirs[len(dirs)-1], direct)
			c.restore(t, dirs[0], direct)
		})
	}
}

// TestBackgroundSavePaused takes a checkpoint of a paused container, which
// stays paused until it is resumed; the caller can copy files of the
// container in the meantime, and they then match the checkpoint.
func TestBackgroundSavePaused(t *testing.T) {
	for name, conf := range directIOConfigs(t) {
		for _, waitPaused := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/wait-paused=%t", name, waitPaused), func(t *testing.T) {
				direct := strings.HasSuffix(name, directIOConfigSuffix)
				c := newChurn(t, conf, churnRegionMB)
				cont := c.start(t)

				before := c.rounds(t, cont)
				if err := cont.Pause(); err != nil {
					t.Fatalf("error pausing container: %v", err)
				}
				dir := makeTempDir(t, "image")
				if err := cont.Checkpoint(conf, dir, backgroundSaveOpts(direct)); err != nil {
					t.Fatalf("error checkpointing paused container: %v", err)
				}
				checkImageComplete(t, dir, false)
				if cont.Status != Paused {
					t.Fatalf("container is %v after the checkpoint, want %v", cont.Status, Paused)
				}

				var res *boot.BackgroundSaveResult
				var err error
				if waitPaused {
					// Nothing runs that could replace memory, so the save
					// needs none of its own, and it can't fail for that.
					res, err = cont.WaitBackgroundSave(dir, false /* cancel */)
					if err == nil && res != nil && (res.ReplacedBytes != 0 || res.PeakHeldBytes != 0) {
						t.Errorf("background save of a paused container replaced memory: %+v", *res)
					}
				}
				if err := cont.Resume(); err != nil {
					t.Fatalf("error resuming container: %v", err)
				}
				if !waitPaused {
					res, err = cont.WaitBackgroundSave(dir, false /* cancel */)
				}
				if err != nil {
					t.Fatalf("waiting for background save: %v", err)
				}
				if res == nil || res.Failure != "" {
					t.Fatalf("background save returned %+v, want a result without a failure", res)
				}
				t.Logf("background save: %+v", *res)
				checkImageComplete(t, dir, true)
				c.verify(t, cont)
				cont.Destroy()

				// The application did not run between the pause and the
				// checkpoint.
				restored := newContainer(t, conf, c.spec, c.bundleDir)
				defer restored.Destroy()
				if err := restored.Restore(conf, dir, false /* direct */, false /* background */, nil /* networkArgs */); err != nil {
					t.Fatalf("error restoring container: %v", err)
				}
				if got := c.rounds(t, restored); got < before {
					t.Errorf("restored application has rewritten its memory %d times, want at least %d as before the pause", got, before)
				}
				c.verify(t, restored)
			})
		}
	}
}

// TestBackgroundSaveCancel cancels a checkpoint while its pages are being
// saved. The image must stay incomplete, and the application unharmed.
func TestBackgroundSaveCancel(t *testing.T) {
	for name, conf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			// With more memory, there is more left to write when the
			// checkpoint is canceled.
			const regionMB = 4 * churnRegionMB
			c := newChurn(t, conf, regionMB)
			cont := c.start(t)

			canceled := false
			for i := 0; i < 20 && !canceled; i++ {
				dir := makeTempDir(t, "image")
				if err := cont.Checkpoint(conf, dir, backgroundSaveOpts(false /* direct */)); err != nil {
					t.Fatalf("checkpoint %d: %v", i, err)
				}
				res, err := cont.WaitBackgroundSave(dir, true /* cancel */)
				if err == nil {
					// The pages had all been written, or were being written
					// for the last time.
					if res == nil || res.Failure != "" {
						t.Fatalf("checkpoint %d: canceled background save returned %+v without an error", i, res)
					}
					t.Logf("checkpoint %d was complete before it was canceled: %+v", i, *res)
					checkImageComplete(t, dir, true)
					c.restore(t, dir, false /* direct */)
					continue
				}
				canceled = true
				if res == nil || res.Failure != boot.BackgroundSaveFailureCanceled {
					t.Fatalf("checkpoint %d: canceled background save returned (%+v, %v), want failure %q", i, res, err, boot.BackgroundSaveFailureCanceled)
				}
				t.Logf("checkpoint %d was canceled: %+v", i, *res)
				checkImageComplete(t, dir, false)
				c.checkCannotRestore(t, dir)
				// It stays canceled.
				if res, err := cont.WaitBackgroundSave(dir, false /* cancel */); err == nil || res == nil || res.Failure != boot.BackgroundSaveFailureCanceled {
					t.Errorf("checkpoint %d: waiting for the canceled background save returned (%+v, %v), want failure %q", i, res, err, boot.BackgroundSaveFailureCanceled)
				}
				checkImageComplete(t, dir, false)
			}
			if !canceled {
				t.Errorf("no background save could be canceled before it was complete")
			}
			c.verify(t, cont)

			// The next checkpoint is not affected.
			dir := makeTempDir(t, "image")
			if err := cont.Checkpoint(conf, dir, backgroundSaveOpts(false /* direct */)); err != nil {
				t.Fatalf("checkpoint after cancellation: %v", err)
			}
			if res, err := cont.WaitBackgroundSave(dir, false /* cancel */); err != nil || res == nil || res.Failure != "" {
				t.Fatalf("background save after cancellation returned (%+v, %v)", res, err)
			}
			c.verify(t, cont)
			cont.Destroy()
			c.restore(t, dir, false /* direct */)
		})
	}
}

// TestBackgroundSaveMemoryBudget checks that a save that may use no memory of
// its own ends, without harm to the application, when the application
// replaces memory that has not been written yet.
func TestBackgroundSaveMemoryBudget(t *testing.T) {
	for name, conf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			const regionMB = 4 * churnRegionMB
			c := newChurn(t, conf, regionMB)
			cont := c.start(t)

			overBudget := false
			for i := 0; i < 20 && !overBudget; i++ {
				dir := makeTempDir(t, "image")
				opts := backgroundSaveOpts(false /* direct */)
				opts.BackgroundPagesMemory = 0
				if err := cont.Checkpoint(conf, dir, opts); err != nil {
					t.Fatalf("checkpoint %d: %v", i, err)
				}
				res, err := cont.WaitBackgroundSave(dir, false /* cancel */)
				if err == nil {
					if res == nil || res.Failure != "" {
						t.Fatalf("checkpoint %d: background save returned %+v without an error", i, res)
					}
					// The application replaced nothing that had not been
					// written, or freed as much as it replaced.
					t.Logf("checkpoint %d was completed without memory of its own: %+v", i, *res)
					checkImageComplete(t, dir, true)
					continue
				}
				overBudget = true
				if res == nil || res.Failure != boot.BackgroundSaveFailureMemory {
					t.Fatalf("checkpoint %d: background save returned (%+v, %v), want failure %q", i, res, err, boot.BackgroundSaveFailureMemory)
				}
				t.Logf("checkpoint %d ended for lack of memory: %+v", i, *res)
				checkImageComplete(t, dir, false)
				c.checkCannotRestore(t, dir)
			}
			if !overBudget {
				t.Errorf("no background save ended for lack of memory")
			}
			c.verify(t, cont)

			// With memory to keep what the application replaces, the save
			// completes, and uses no more than it was given.
			const budget = 4 * regionMB << 20
			dir := makeTempDir(t, "image")
			opts := backgroundSaveOpts(false /* direct */)
			opts.BackgroundPagesMemory = budget
			if err := cont.Checkpoint(conf, dir, opts); err != nil {
				t.Fatalf("checkpoint with memory: %v", err)
			}
			res, err := cont.WaitBackgroundSave(dir, false /* cancel */)
			if err != nil || res == nil || res.Failure != "" {
				t.Fatalf("background save with memory returned (%+v, %v)", res, err)
			}
			t.Logf("checkpoint with memory: %+v", *res)
			if res.PeakHeldBytes > budget {
				t.Errorf("background save kept %d bytes at a time, but was given %d", res.PeakHeldBytes, budget)
			}
			c.verify(t, cont)
			cont.Destroy()
			c.restore(t, dir, false /* direct */)
		})
	}
}

// TestBackgroundSaveMemoryLimit checks that a save in a sandbox that has a
// memory limit takes no memory beyond the limit unless it is given some: it
// ends, without harm to the application, when the application needs the
// memory that the save keeps.
func TestBackgroundSaveMemoryLimit(t *testing.T) {
	for name, conf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			const (
				regionMB = 4 * churnRegionMB
				// spare is what the limit leaves beyond the application's
				// regions: room for the rest of the application, and for a
				// part of what it replaces while it is saved.
				spare = 48 << 20
			)
			c := newChurn(t, conf, regionMB, churnPrivateBytes(regionMB)+churnSharedMB<<20+spare)
			cont := c.start(t)

			overLimit := false
			for i := 0; i < 20 && !overLimit; i++ {
				dir := makeTempDir(t, "image")
				// The save is given no memory.
				if err := cont.Checkpoint(conf, dir, backgroundSaveOpts(false /* direct */)); err != nil {
					t.Fatalf("checkpoint %d: %v", i, err)
				}
				res, err := cont.WaitBackgroundSave(dir, false /* cancel */)
				if res == nil {
					t.Fatalf("checkpoint %d: background save returned no result: %v", i, err)
				}
				if res.PeakHeldBytes > spare {
					t.Errorf("checkpoint %d: background save kept %d bytes at a time, but the memory limit left at most %d: %+v", i, res.PeakHeldBytes, spare, *res)
				}
				if err == nil {
					if res.Failure != "" {
						t.Fatalf("checkpoint %d: background save returned %+v without an error", i, res)
					}
					// The application replaced no more than the limit left
					// room for before it was written.
					t.Logf("checkpoint %d was completed within the memory limit: %+v", i, *res)
					checkImageComplete(t, dir, true)
					continue
				}
				overLimit = true
				if res.Failure != boot.BackgroundSaveFailureMemory {
					t.Fatalf("checkpoint %d: background save returned (%+v, %v), want failure %q", i, res, err, boot.BackgroundSaveFailureMemory)
				}
				t.Logf("checkpoint %d ended at the memory limit: %+v", i, *res)
				checkImageComplete(t, dir, false)
				c.checkCannotRestore(t, dir)
			}
			if !overLimit {
				t.Errorf("no background save ended at the memory limit")
			}
			c.verify(t, cont)

			// Given memory to keep all that the application can replace,
			// the save completes.
			dir := makeTempDir(t, "image")
			opts := backgroundSaveOpts(false /* direct */)
			opts.BackgroundPagesMemory = int64(churnPrivateBytes(regionMB)) + churnSharedMB<<20
			if err := cont.Checkpoint(conf, dir, opts); err != nil {
				t.Fatalf("checkpoint with memory: %v", err)
			}
			res, err := cont.WaitBackgroundSave(dir, false /* cancel */)
			if err != nil || res == nil || res.Failure != "" {
				t.Fatalf("background save with memory returned (%+v, %v)", res, err)
			}
			t.Logf("checkpoint with memory: %+v", *res)
			c.verify(t, cont)
			cont.Destroy()
			c.restore(t, dir, false /* direct */)
		})
	}
}

// TestBackgroundSaveSuperseded starts a checkpoint while the pages of the one
// before are being saved, which can then never be completed.
func TestBackgroundSaveSuperseded(t *testing.T) {
	for name, conf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			const regionMB = 4 * churnRegionMB
			c := newChurn(t, conf, regionMB)
			cont := c.start(t)

			first := makeTempDir(t, "image")
			if err := cont.Checkpoint(conf, first, backgroundSaveOpts(false /* direct */)); err != nil {
				t.Fatalf("first checkpoint: %v", err)
			}
			second := makeTempDir(t, "image")
			if err := cont.Checkpoint(conf, second, backgroundSaveOpts(false /* direct */)); err != nil {
				t.Fatalf("second checkpoint: %v", err)
			}
			// A checkpoint that saves its pages before it returns
			// supersedes one that does not, too.
			third := makeTempDir(t, "image")
			if err := cont.Checkpoint(conf, third, sandbox.CheckpointOpts{Resume: true, Compression: statefile.CompressionLevelNone}); err != nil {
				t.Fatalf("third checkpoint: %v", err)
			}
			checkImageComplete(t, third, true)

			// The sandbox no longer knows the first.
			if res, err := cont.WaitBackgroundSave(first, false /* cancel */); err == nil {
				t.Errorf("waiting for the first background save returned (%+v, nil), want an error", res)
			}
			checkImageComplete(t, first, false)
			c.checkCannotRestore(t, first)
			// The second was canceled, unless its pages had all been
			// written, or were being written for the last time.
			secondComplete := false
			if res, err := cont.WaitBackgroundSave(second, false /* cancel */); err == nil {
				if res == nil || res.Failure != "" {
					t.Fatalf("second background save returned %+v without an error", res)
				}
				t.Logf("second checkpoint was complete before it was superseded: %+v", *res)
				secondComplete = true
				checkImageComplete(t, second, true)
			} else {
				if res == nil || res.Failure != boot.BackgroundSaveFailureSuperseded {
					t.Errorf("second background save returned (%+v, %v), want failure %q", res, err, boot.BackgroundSaveFailureSuperseded)
				}
				checkImageComplete(t, second, false)
				c.checkCannotRestore(t, second)
			}
			c.verify(t, cont)

			fourth := makeTempDir(t, "image")
			if err := cont.Checkpoint(conf, fourth, backgroundSaveOpts(false /* direct */)); err != nil {
				t.Fatalf("fourth checkpoint: %v", err)
			}
			if res, err := cont.WaitBackgroundSave(fourth, false /* cancel */); err != nil || res == nil || res.Failure != "" {
				t.Fatalf("fourth background save returned (%+v, %v)", res, err)
			}
			c.verify(t, cont)
			cont.Destroy()
			if secondComplete {
				c.restore(t, second, false /* direct */)
			}
			c.restore(t, third, false /* direct */)
			c.restore(t, fourth, false /* direct */)
		})
	}
}

// TestBackgroundSaveContainerDestroyed destroys a container while its pages
// are being saved. Its image must stay incomplete.
func TestBackgroundSaveContainerDestroyed(t *testing.T) {
	for name, conf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			const regionMB = 4 * churnRegionMB
			c := newChurn(t, conf, regionMB)
			cont := c.start(t)

			dir := makeTempDir(t, "image")
			if err := cont.Checkpoint(conf, dir, backgroundSaveOpts(false /* direct */)); err != nil {
				t.Fatalf("checkpoint: %v", err)
			}
			if err := cont.Destroy(); err != nil {
				t.Fatalf("error destroying container: %v", err)
			}
			// Nothing has confirmed that the pages file is complete, even if
			// it happens to be.
			if res, err := cont.WaitBackgroundSave(dir, false /* cancel */); err == nil {
				t.Errorf("waiting for the background save of a destroyed container returned (%+v, nil), want an error", res)
			}
			checkImageComplete(t, dir, false)
			c.checkCannotRestore(t, dir)
		})
	}
}

// TestBackgroundSaveOptions checks that checkpoints that can't save pages in
// the background are refused, and leave the application running.
func TestBackgroundSaveOptions(t *testing.T) {
	conf := testutil.TestConfig(t)
	c := newChurn(t, conf, churnRegionMB)
	cont := c.start(t)
	for name, mutate := range map[string]func(*sandbox.CheckpointOpts){
		"not left running": func(opts *sandbox.CheckpointOpts) { opts.Resume = false },
		"compressed":       func(opts *sandbox.CheckpointOpts) { opts.Compression = statefile.CompressionLevelFlateBestSpeed },
	} {
		opts := backgroundSaveOpts(false /* direct */)
		mutate(&opts)
		dir := makeTempDir(t, "image")
		if err := cont.Checkpoint(conf, dir, opts); err == nil {
			t.Errorf("%s: checkpoint with pages saved in the background succeeded", name)
		}
		if _, err := os.Stat(filepath.Join(dir, checkpointfiles.StateFileName)); err == nil {
			t.Errorf("%s: refused checkpoint left an image that is marked as complete", name)
		}
		c.verify(t, cont)
	}
}
