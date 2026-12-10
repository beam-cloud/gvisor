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

package prewarmer_test

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"gvisor.dev/gvisor/pkg/test/testutil"
)

// fdTableSize runs /bin/cat through the prewarmer, as runsc runs the Sentry,
// and returns the number of slots in its FD table.
func fdTableSize(t *testing.T, prewarmer string, cat *os.File) int {
	t.Helper()
	cmd := exec.Command(prewarmer, "/proc/self/status")
	cmd.Args[0] = "cat"
	cmd.ExtraFiles = []*os.File{cat} // Gets FD number `SENTRY_EXE_FD`.
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v failed: %v; stderr: %s", cmd.Args, err, stderr.String())
	}
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		value, ok := strings.CutPrefix(scanner.Text(), "FDSize:")
		if !ok {
			continue
		}
		size, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			t.Fatalf("cannot parse %q: %v", scanner.Text(), err)
		}
		return size
	}
	t.Fatalf("no FDSize in /proc/self/status:\n%s", out)
	return 0
}

// TestPrewarmerFDTableSize verifies that the process that the prewarmer execs
// has an FD table with room for the host FDs of an application's files
// (`PREWARM_APP_FD` in `prewarmer.c`) or, when the limit on open files
// doesn't allow for that many, for the Sentry's stdio FDs (`PREWARM_MIN_FD`).
func TestPrewarmerFDTableSize(t *testing.T) {
	const (
		appSlots   = 65536
		stdioSlots = 256
	)
	prewarmer, err := testutil.FindFile("runsc/prewarmer/gvisor-sentry-prewarmer")
	if err != nil {
		t.Fatalf("cannot find gvisor-sentry-prewarmer binary: %v", err)
	}
	cat, err := os.Open("/bin/cat")
	if err != nil {
		t.Skipf("this environment has no program that can print its FD table size: %v", err)
	}
	defer cat.Close()

	// Child processes get the limit on open files of this process.
	var original syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &original); err != nil {
		t.Fatalf("getrlimit(RLIMIT_NOFILE): %v", err)
	}
	defer func() {
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &original); err != nil {
			t.Errorf("cannot restore RLIMIT_NOFILE: %v", err)
		}
	}()
	setLimit := func(t *testing.T, limit uint64) {
		t.Helper()
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: limit, Max: original.Max}); err != nil {
			t.Fatalf("setrlimit(RLIMIT_NOFILE, %d): %v", limit, err)
		}
	}

	t.Run("limit allows", func(t *testing.T) {
		if original.Max < appSlots {
			t.Skipf("the hard limit on open files is %d", original.Max)
		}
		setLimit(t, appSlots)
		if got := fdTableSize(t, prewarmer, cat); got < appSlots {
			t.Errorf("FD table has %d slots, want at least %d", got, appSlots)
		}
	})
	t.Run("limit too low", func(t *testing.T) {
		const limit = 1024
		if original.Max < limit {
			t.Skipf("the hard limit on open files is %d", original.Max)
		}
		setLimit(t, limit)
		if got := fdTableSize(t, prewarmer, cat); got < stdioSlots || got > limit {
			t.Errorf("FD table has %d slots, want between %d and %d", got, stdioSlots, limit)
		}
	})
}
