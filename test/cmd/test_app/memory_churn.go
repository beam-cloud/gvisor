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

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/subcommands"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/runsc/flag"
)

const churnPageSize = 4096

// memoryChurn rewrites all of its memory, round after round, and checks
// before it overwrites a page that the page holds exactly what the round
// before wrote to it. So a copy of the process whose memory is not all from
// the same instant, which a faulty checkpoint would restore, fails within two
// rounds of starting to run, and so does the process itself if a checkpoint
// that it lives through damages its memory.
//
// The number of rounds that every region has completed is kept in the file
// "rounds" in the status directory, and what went wrong, if anything did, in
// the file "failed". The status directory must be in a filesystem that is
// internal to the sandbox, so that it is part of a checkpoint.
type memoryChurn struct {
	statusDir string
	regions   int
	regionMB  int
	sharedMB  int
	pause     time.Duration
}

// Name implements subcommands.Command.Name.
func (*memoryChurn) Name() string { return "memory-churn" }

// Synopsis implements subcommands.Command.Synopsis.
func (*memoryChurn) Synopsis() string {
	return "rewrites its memory continuously, verifying what it overwrites"
}

// Usage implements subcommands.Command.Usage.
func (*memoryChurn) Usage() string {
	return "memory-churn --status-dir=<dir> [--regions=4] [--region-mb=16] [--shared-mb=8] [--pause=0]\n"
}

// SetFlags implements subcommands.Command.SetFlags.
func (c *memoryChurn) SetFlags(f *flag.FlagSet) {
	f.StringVar(&c.statusDir, "status-dir", "", "directory in a sandbox-internal filesystem for the files rounds and failed")
	f.IntVar(&c.regions, "regions", 4, "number of private anonymous regions, each rewritten by its own thread")
	f.IntVar(&c.regionMB, "region-mb", 16, "size of each private region in MiB")
	f.IntVar(&c.sharedMB, "shared-mb", 8, "size in MiB of a shared anonymous region that is rewritten too; 0 for none")
	f.DurationVar(&c.pause, "pause", 0, "time to sleep after every 256 pages, to limit the rate of writing")
}

// churnRegion is memory that one thread rewrites.
type churnRegion struct {
	id     uint64
	mem    []byte
	rounds atomic.Uint64
}

// fill sets buf to the content of page p of the region in generation gen: the
// three numbers, followed by pseudorandom bytes that are determined by them.
func (r *churnRegion) fill(buf []byte, p int, gen uint64) {
	binary.LittleEndian.PutUint64(buf[0:], r.id)
	binary.LittleEndian.PutUint64(buf[8:], uint64(p))
	binary.LittleEndian.PutUint64(buf[16:], gen)
	x := (r.id+1)*0xd6e8feb86659fd93 ^ uint64(p)*0xca5a826395121157 ^ gen*0x9e3779b97f4a7c15
	for i := 24; i < churnPageSize; i += 8 {
		// splitmix64.
		x += 0x9e3779b97f4a7c15
		z := x
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		binary.LittleEndian.PutUint64(buf[i:], z^(z>>31))
	}
}

// run rewrites the region forever. In each round, it checks that every page
// holds the generation before and then gives it the next, in an order that
// differs from round to round.
func (r *churnRegion) run(pause time.Duration, fail func(string)) {
	runtime.LockOSThread()
	pages := len(r.mem) / churnPageSize
	for p := 0; p < pages; p++ {
		r.fill(r.mem[p*churnPageSize:][:churnPageSize], p, 0)
	}
	stride := 1021
	for gcd(stride, pages) != 1 {
		stride += 2
	}
	want := make([]byte, churnPageSize)
	for gen := uint64(1); ; gen++ {
		for i := 0; i < pages; i++ {
			p := int((uint64(i)*uint64(stride) + gen) % uint64(pages))
			page := r.mem[p*churnPageSize:][:churnPageSize]
			r.fill(want, p, gen-1)
			if !bytes.Equal(page, want) {
				diff := 0
				for diff < churnPageSize && page[diff] == want[diff] {
					diff++
				}
				fail(fmt.Sprintf("region %d, round %d: page %d holds region %d, page %d, generation %d instead of generation %d; first difference at byte %d",
					r.id, gen, p,
					binary.LittleEndian.Uint64(page[0:]), binary.LittleEndian.Uint64(page[8:]), binary.LittleEndian.Uint64(page[16:]),
					gen-1, diff))
				return
			}
			r.fill(page, p, gen)
			if pause != 0 && i%256 == 255 {
				time.Sleep(pause)
			}
		}
		r.rounds.Store(gen)
	}
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// Execute implements subcommands.Command.Execute.
func (c *memoryChurn) Execute(ctx context.Context, f *flag.FlagSet, args ...any) subcommands.ExitStatus {
	if c.statusDir == "" || c.regions < 1 || c.regionMB < 1 {
		f.Usage()
		return subcommands.ExitUsageError
	}
	var regions []*churnRegion
	add := func(mb, flags int) {
		mem, err := unix.Mmap(-1, 0, mb<<20, unix.PROT_READ|unix.PROT_WRITE, flags|unix.MAP_ANONYMOUS)
		if err != nil {
			log.Fatalf("mmap of %d MiB failed: %v", mb, err)
		}
		regions = append(regions, &churnRegion{id: uint64(len(regions)), mem: mem})
	}
	for i := 0; i < c.regions; i++ {
		add(c.regionMB, unix.MAP_PRIVATE)
	}
	if c.sharedMB > 0 {
		add(c.sharedMB, unix.MAP_SHARED)
	}

	var failOnce sync.Once
	failed := make(chan string, 1)
	fail := func(msg string) {
		failOnce.Do(func() { failed <- msg })
	}
	for _, r := range regions {
		go r.run(c.pause, fail)
	}

	roundsPath := filepath.Join(c.statusDir, "rounds")
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	reported := ^uint64(0)
	for {
		select {
		case msg := <-failed:
			if err := os.WriteFile(filepath.Join(c.statusDir, "failed"), []byte(msg+"\n"), 0644); err != nil {
				log.Printf("writing failure: %v", err)
			}
			log.Printf("memory-churn: %s", msg)
			return subcommands.ExitFailure
		case <-ticker.C:
		}
		rounds := ^uint64(0)
		for _, r := range regions {
			rounds = min(rounds, r.rounds.Load())
		}
		if rounds == reported {
			continue
		}
		tmp := roundsPath + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.FormatUint(rounds, 10)+"\n"), 0644); err != nil {
			log.Fatalf("writing rounds: %v", err)
		}
		if err := os.Rename(tmp, roundsPath); err != nil {
			log.Fatalf("renaming rounds: %v", err)
		}
		reported = rounds
	}
}
