// Copyright 2020 The gVisor Authors.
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

package gofer

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/lisafs"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/ktime"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/sync"
	"gvisor.dev/gvisor/pkg/unet"
	"gvisor.dev/gvisor/pkg/usermem"
)

func TestDestroyIdempotent(t *testing.T) {
	ctx := contexttest.Context(t)
	fs := filesystem{
		mf:         pgalloc.MemoryFileFromContext(ctx),
		inoByKey:   make(map[inoKey]uint64),
		inodeByKey: make(map[inoKey]*inode),
		clock:      ktime.RealtimeClockFromContext(ctx),
		// There is no VFS to allocate device numbers from.
		devMinorByHostDev: map[uint64]uint32{0: 1},
		// Test relies on no dentry being held in the cache.
		dentryCache: &dentryCache{maxCachedDentries: 0},
		client:      &lisafs.Client{},
	}

	parentInode := lisafs.Inode{
		ControlFD: 1,
		Stat: lisafs.Statx{
			Mask: linux.STATX_TYPE | linux.STATX_MODE,
			Mode: linux.S_IFDIR | 0666,
		},
	}
	parent, err := fs.newLisafsDentry(ctx, &parentInode)
	if err != nil {
		t.Fatalf("fs.newDentry(): %v", err)
	}

	childInode := lisafs.Inode{
		ControlFD: 2,
		Stat: lisafs.Statx{
			Mask: linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_SIZE,
			Mode: linux.S_IFREG | 0666,
			Size: 0,
		},
	}

	child, err := fs.newLisafsDentry(ctx, &childInode)
	if err != nil {
		t.Fatalf("fs.newDentry(): %v", err)
	}
	parent.opMu.Lock()
	parent.childrenMu.Lock()
	parent.cacheNewChildLocked(child, "child")
	parent.childrenMu.Unlock()
	parent.opMu.Unlock()

	fs.renameMu.Lock()
	defer fs.renameMu.Unlock()
	child.checkCachingLocked(ctx, true /* renameMuWriteLocked */, false /* keepRenameMu */)
	if got := child.refs.Load(); got != -1 {
		t.Fatalf("child.refs=%d, want: -1", got)
	}
	// Parent will also be destroyed when child reference is removed.
	if got := parent.refs.Load(); got != -1 {
		t.Fatalf("parent.refs=%d, want: -1", got)
	}
	child.checkCachingLocked(ctx, true /* renameMuWriteLocked */, false /* keepRenameMu */)
	child.checkCachingLocked(ctx, true /* renameMuWriteLocked */, false /* keepRenameMu */)
}

func TestStringFixedCache(t *testing.T) {
	names := []string{"a", "b", "c"}
	cache := stringFixedCache{}

	cache.init(uint64(len(names)))
	if inited := cache.isInited(); !inited {
		t.Fatalf("cache.isInited(): %v, want: true", inited)
	}
	for _, s := range names {
		victim := cache.add(s)
		if victim != "" {
			t.Fatalf("cache.add(): %v, want: \"\"", victim)
		}
	}
	for _, s := range names {
		victim := cache.add("something")
		if victim != s {
			t.Fatalf("cache.add(): %v, want: %v", victim, s)
		}
	}
}

func TestXattrCacheValues(t *testing.T) {
	ino := &inode{}

	// 1. Initial state
	if _, _, found := ino.xattrCache.get("user.foo"); found {
		t.Errorf("get(user.foo) got found=true, want false")
	}

	// 2. Cache present xattr
	ino.xattrCache.add("user.foo", "bar")
	val, negative, found := ino.xattrCache.get("user.foo")
	if !found || negative || val != "bar" {
		t.Errorf("get(user.foo) = (%q, %v, %v), want (%q, false, true)", val, negative, found, "bar")
	}

	// 3. Cache negative xattr
	ino.xattrCache.addNegative("user.neg")
	val, negative, found = ino.xattrCache.get("user.neg")
	if !found || !negative || val != "" {
		t.Errorf("get(user.neg) = (%q, %v, %v), want (%q, true, true)", val, negative, found, "")
	}

	// Overwrite negative xattr with present xattr
	ino.xattrCache.add("user.neg", "baz")
	val, negative, found = ino.xattrCache.get("user.neg")
	if !found || negative || val != "baz" {
		t.Errorf("get(user.neg) = (%q, %v, %v), want (%q, false, true)", val, negative, found, "baz")
	}

	// 4. Overlay opaque xattr
	ino.xattrCache.addNegative(xattrOverlayOpaque)
	val, negative, found = ino.xattrCache.get(xattrOverlayOpaque)
	if !found || !negative || val != "" {
		t.Errorf("get(xattrOverlayOpaque) = (%q, %v, %v), want (%q, true, true)", val, negative, found, "")
	}

	// Overwrite overlay opaque xattr with present xattr
	ino.xattrCache.add(xattrOverlayOpaque, "y")
	val, negative, found = ino.xattrCache.get(xattrOverlayOpaque)
	if !found || negative || val != "y" {
		t.Errorf("get(xattrOverlayOpaque) = (%q, %v, %v), want (%q, false, true)", val, negative, found, "y")
	}
}

func TestXattrCacheList(t *testing.T) {
	ino := &inode{}

	// 1. Initial state
	if _, found := ino.xattrCache.getList(); found {
		t.Errorf("getList() got found=true, want false")
	}

	// 2. Cache empty list
	ino.xattrCache.setList([]string{})
	list, found := ino.xattrCache.getList()
	if !found || len(list) != 0 {
		t.Errorf("getList() = (%v, %v), want ([], true)", list, found)
	}

	// 3. Cache non-empty list
	initialList := []string{"user.foo", "user.bar"}
	ino.xattrCache.setList(initialList)
	list, found = ino.xattrCache.getList()
	if !found || !slices.Equal(list, initialList) {
		t.Errorf("getList() = (%v, %v), want (%v, true)", list, found, initialList)
	}

	// 4. Cache new xattr updates list
	ino.xattrCache.add("user.baz", "val")
	wantList := []string{"user.foo", "user.bar", "user.baz"}
	list, found = ino.xattrCache.getList()
	if !found || !slices.Equal(list, wantList) {
		t.Errorf("getList() = (%v, %v), want (%v, true)", list, found, wantList)
	}

	// 5. Cache existing xattr does not duplicate in list
	ino.xattrCache.add("user.foo", "val2")
	list, found = ino.xattrCache.getList()
	if !found || !slices.Equal(list, wantList) {
		t.Errorf("getList() = (%v, %v), want (%v, true)", list, found, wantList)
	}

	// 6. Cache negative xattr removes from list
	ino.xattrCache.addNegative("user.bar")
	wantList = []string{"user.foo", "user.baz"}
	list, found = ino.xattrCache.getList()
	if !found || !slices.Equal(list, wantList) {
		t.Errorf("getList() = (%v, %v), want (%v, true)", list, found, wantList)
	}
}

type recycledInoConnImpl struct {
	mu         sync.Mutex
	rootStat   lisafs.Statx
	targetStat lisafs.Statx
}

func (s *recycledInoConnImpl) getTargetStat() lisafs.Statx {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.targetStat
}

func (s *recycledInoConnImpl) setTargetStat(st lisafs.Statx) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.targetStat = st
}

// +checklocksread:c.server.renameMu
// +checklocksexclude:c.fdsMu
func (s *recycledInoConnImpl) Mount(c *lisafs.Connection, mountNode *lisafs.Node) (*lisafs.ControlFD, lisafs.Statx, int, error) {
	mountNode.IncRef()
	fd := &recycledInoControlFD{connImpl: s, isRoot: true, stat: s.rootStat}
	fd.Init(c, mountNode, linux.ModeDirectory, fd)
	return fd.FD(), s.rootStat, -1, nil
}

func (s *recycledInoConnImpl) MaxMessageSize() uint32 {
	return lisafs.MaxMessageSize()
}

func (s *recycledInoConnImpl) SupportedMessages() []lisafs.MID {
	return []lisafs.MID{
		lisafs.Mount,
		lisafs.Channel,
		lisafs.FStat,
		lisafs.Walk,
		lisafs.WalkStat,
		lisafs.OpenAt,
		lisafs.Close,
		lisafs.Flush,
	}
}

type recycledInoControlFD struct {
	lisafs.ControlFD
	lisafs.ControlFDImpl
	connImpl *recycledInoConnImpl
	isRoot   bool
	stat     lisafs.Statx
}

func (fd *recycledInoControlFD) FD() *lisafs.ControlFD { return &fd.ControlFD }
func (fd *recycledInoControlFD) Close()                {}

func (fd *recycledInoControlFD) Stat() (lisafs.Statx, error) {
	if fd.isRoot {
		return fd.connImpl.rootStat, nil
	}
	return fd.stat, nil
}

// +checklocksread:fd.ControlFD.conn.server.renameMu
// +checklocksexclude:fd.ControlFD.conn.fdsMu
func (fd *recycledInoControlFD) Walk(name string) (*lisafs.ControlFD, lisafs.Statx, error) {
	if !fd.isRoot || (name != "target" && name != "target_link") {
		return nil, lisafs.Statx{}, unix.ENOENT
	}
	st := fd.connImpl.getTargetStat()
	var childNode *lisafs.Node
	fd.Node().WithChildrenMu(func() {
		childNode = fd.Node().LookupChildLocked(name)
		if childNode == nil {
			childNode = &lisafs.Node{}
			childNode.InitLocked(name, fd.Node())
		} else {
			childNode.IncRef()
		}
	})
	child := &recycledInoControlFD{connImpl: fd.connImpl, stat: st}
	// Conn returns fd.ControlFD.conn, whose server rename lock is required
	// on entry; checklocks does not retain that identity across the getter.
	child.Init(fd.Conn(), childNode, linux.FileMode(st.Mode), child) // +checklocksignore
	return child.FD(), st, nil
}

func (fd *recycledInoControlFD) WalkStat(path lisafs.StringArray, recordStat func(lisafs.Statx)) error {
	curIsRoot := fd.isRoot
	for i, comp := range path {
		if i == 0 && comp == "" {
			if curIsRoot {
				recordStat(fd.connImpl.rootStat)
			} else {
				recordStat(fd.stat)
			}
			continue
		}
		if curIsRoot && (comp == "target" || comp == "target_link") {
			recordStat(fd.connImpl.getTargetStat())
			curIsRoot = false
			continue
		}
		break
	}
	return nil
}

func (fd *recycledInoControlFD) Open(flags uint32) (*lisafs.OpenFD, int, error) {
	ofd := &recycledInoOpenFD{stat: fd.stat}
	ofd.Init(fd.FD(), flags, ofd)
	return &ofd.OpenFD, -1, nil
}

type recycledInoOpenFD struct {
	lisafs.OpenFD
	lisafs.OpenFDImpl
	stat lisafs.Statx
}

func (fd *recycledInoOpenFD) FD() *lisafs.OpenFD          { return &fd.OpenFD }
func (fd *recycledInoOpenFD) Close()                      {}
func (fd *recycledInoOpenFD) Stat() (lisafs.Statx, error) { return fd.stat, nil }

func mountTestLisafsFS(t *testing.T, targetStat lisafs.Statx) (context.Context, *auth.Credentials, *recycledInoConnImpl, *vfs.VirtualFilesystem, vfs.VirtualDentry) {
	t.Helper()
	return mountTestLisafsFSWithOpts(t, targetStat, "")
}

func mountTestLisafsFSWithOpts(t *testing.T, targetStat lisafs.Statx, extraOpts string) (context.Context, *auth.Credentials, *recycledInoConnImpl, *vfs.VirtualFilesystem, vfs.VirtualDentry) {
	t.Helper()
	ctx := contexttest.Context(t)
	creds := auth.CredentialsFromContext(ctx)

	serverSock, clientSock, err := unet.SocketPair(false)
	if err != nil {
		t.Fatalf("unet.SocketPair: %v", err)
	}

	srv := lisafs.NewServer()
	t.Cleanup(func() { srv.Destroy() })

	connImpl := &recycledInoConnImpl{
		rootStat: lisafs.Statx{
			Mask:     linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_INO,
			Mode:     linux.S_IFDIR | 0755,
			DevMajor: 0,
			DevMinor: 1,
			Ino:      1,
		},
		targetStat: targetStat,
	}
	conn, err := srv.CreateConnection(serverSock, "/", lisafs.ConnectionOpts{WalkStatSupported: true}, connImpl)
	if err != nil {
		clientSock.Close()
		serverSock.Close()
		t.Fatalf("srv.CreateConnection: %v", err)
	}
	srv.StartConnection(conn)
	t.Cleanup(func() { srv.Wait() })

	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		clientSock.Close()
		t.Fatalf("vfsObj.Init: %v", err)
	}
	t.Cleanup(func() { vfsObj.Release(ctx) })
	vfsObj.MustRegisterFilesystemType(Name, FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{
		AllowUserMount: true,
	})

	sockFD, err := clientSock.Release()
	if err != nil {
		t.Fatalf("clientSock.Release: %v", err)
	}
	data := fmt.Sprintf("trans=fd,rfdno=%d,wfdno=%d,cache=remote_revalidating", sockFD, sockFD)
	if extraOpts != "" {
		data += "," + extraOpts
	}
	mntns, err := vfsObj.NewMountNamespace(ctx, creds, "", Name, &vfs.MountOptions{
		GetFilesystemOptions: vfs.GetFilesystemOptions{
			Data: data,
		},
	}, nil)
	if err != nil {
		_ = unix.Close(sockFD)
		t.Fatalf("NewMountNamespace: %v", err)
	}
	t.Cleanup(func() { mntns.DecRef(ctx) })

	root := mntns.Root(ctx)
	t.Cleanup(func() { root.DecRef(ctx) })
	return ctx, creds, connImpl, vfsObj, root
}

// TestOpenAtRecycledInoTypeChange reproduces host inode number recycling across
// file types end-to-end through vfs.VirtualFilesystem.OpenAt with zero open FDs
// held by the application.
func TestOpenAtRecycledInoTypeChange(t *testing.T) {
	ctx, creds, connImpl, vfsObj, root := mountTestLisafsFS(t, lisafs.Statx{
		Mask:     linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_INO,
		Mode:     linux.S_IFSOCK | 0777,
		DevMajor: 0,
		DevMinor: 1,
		Ino:      42,
	})

	pop := vfs.PathOperation{
		Root:  root,
		Start: root,
		Path:  fspath.Parse("target"),
	}

	// 1. Stat "/target" while it is a Unix domain socket (ino=42). Even
	// with no open FD, dcache retains the dentry and fs.inodeByKey retains
	// the socket inode.
	st, err := vfsObj.StatAt(ctx, creds, &pop, &vfs.StatOptions{Mask: linux.STATX_BASIC_STATS})
	if err != nil {
		t.Fatalf("StatAt(socket): %v", err)
	}
	if got := st.Mode & linux.S_IFMT; got != linux.S_IFSOCK {
		t.Fatalf("StatAt(socket) mode = %#o, want %#o", got, linux.S_IFSOCK)
	}

	// 2. Host unlinks "/target" and creates a regular file at "/target"
	// that reuses host st_ino=42.
	connImpl.setTargetStat(lisafs.Statx{
		Mask:     linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_INO | linux.STATX_SIZE,
		Mode:     linux.S_IFREG | 0644,
		DevMajor: 0,
		DevMinor: 1,
		Ino:      42,
		Size:     64,
	})

	// 3. OpenAt("/target"): doRevalidationLisafs invalidates the old socket
	// dentry (deferring its destruction in ds until OpenAt returns), and
	// stepLocked -> newLisafsDentry immediately walks the new regular file
	// and hits the still-cached socket inode in fs.inodeByKey.
	fd, err := vfsObj.OpenAt(ctx, creds, &pop, &vfs.OpenOptions{Flags: linux.O_RDONLY})
	if err != nil {
		t.Fatalf("OpenAt(regular): %v", err)
	}
	defer fd.DecRef(ctx)

	regStat, err := fd.Stat(ctx, vfs.StatOptions{Mask: linux.STATX_BASIC_STATS})
	if err != nil {
		t.Fatalf("fd.Stat(regular): %v", err)
	}
	if got := regStat.Mode & linux.S_IFMT; got != linux.S_IFREG {
		t.Fatalf("fd.Stat(regular) mode = %#o, want %#o", got, linux.S_IFREG)
	}
	if regStat.Size != 64 {
		t.Fatalf("fd.Stat(regular) size = %d, want 64", regStat.Size)
	}

	// 4. Verify that destroying the superseded socket dentry at the end of
	// OpenAt did not evict the new regular inode from fs.inodeByKey, and
	// that walking a second hard link refreshes the shared inode's size.
	connImpl.setTargetStat(lisafs.Statx{
		Mask:     linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_INO | linux.STATX_SIZE,
		Mode:     linux.S_IFREG | 0644,
		DevMajor: 0,
		DevMinor: 1,
		Ino:      42,
		Size:     256,
	})
	linkPop := vfs.PathOperation{
		Root:  root,
		Start: root,
		Path:  fspath.Parse("target_link"),
	}
	linkFD, err := vfsObj.OpenAt(ctx, creds, &linkPop, &vfs.OpenOptions{Flags: linux.O_RDONLY})
	if err != nil {
		t.Fatalf("OpenAt(target_link): %v", err)
	}
	defer linkFD.DecRef(ctx)

	regInode := fd.Dentry().Impl().(*dentry).inode
	linkInode := linkFD.Dentry().Impl().(*dentry).inode
	if linkInode != regInode {
		t.Fatalf("hard link did not share replacement *gofer.inode")
	}
	if got := regInode.size.Load(); got != 256 {
		t.Fatalf("regInode.size = %d, want 256", got)
	}
}

type recordingMappingSpace struct {
	inv []hostarch.AddrRange
}

func (ms *recordingMappingSpace) Invalidate(ar hostarch.AddrRange, opts memmap.InvalidateOpts) {
	ms.inv = append(ms.inv, ar)
}

func TestRegularFileDirectWriteZeroLength(t *testing.T) {
	pageSize := uint64(hostarch.PageSize)
	ctx, creds, _, vfsObj, root := mountTestLisafsFS(t, lisafs.Statx{
		Mask:     linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_INO | linux.STATX_SIZE,
		Mode:     linux.S_IFREG | 0666,
		DevMajor: 0,
		DevMinor: 1,
		Ino:      100,
		Size:     2 * pageSize,
	})

	pop := vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse("target")}
	fd, err := vfsObj.OpenAt(ctx, creds, &pop, &vfs.OpenOptions{Flags: linux.O_RDWR | linux.O_DIRECT})
	if err != nil {
		t.Fatalf("OpenAt: %v", err)
	}
	defer fd.DecRef(ctx)
	if _, ok := fd.Impl().(*regularFileFD); !ok {
		t.Fatalf("fd.Impl() = %T, want *regularFileFD", fd.Impl())
	}

	d := fd.Dentry().Impl().(*dentry)
	mf := d.inode.fs.mf
	fr, err := mf.Allocate(2*pageSize, pgalloc.AllocOpts{})
	if err != nil {
		t.Fatalf("mf.Allocate: %v", err)
	}
	wantCacheMR := memmap.MappableRange{Start: 0, End: 2 * pageSize}
	d.inode.dataMu.Lock()
	d.inode.cache.InsertRange(wantCacheMR, fr.Start)
	d.inode.dataMu.Unlock()
	defer func() {
		d.inode.dataMu.Lock()
		d.inode.cache.DropAll(mf)
		d.inode.dataMu.Unlock()
	}()

	ms := &recordingMappingSpace{}
	mapBase := hostarch.Addr(16 * pageSize)
	mapAR := hostarch.AddrRange{Start: mapBase, End: mapBase + hostarch.Addr(2*pageSize)}
	d.inode.mapsMu.Lock()
	d.inode.mappings.AddMapping(ms, mapAR, 0, true)
	d.inode.mapsMu.Unlock()
	defer func() {
		d.inode.mapsMu.Lock()
		d.inode.mappings.RemoveMapping(ms, mapAR, 0, true)
		d.inode.mapsMu.Unlock()
	}()

	for _, offset := range []int64{0, int64(pageSize), int64(pageSize) + 128, int64(2 * pageSize)} {
		n, err := fd.PWrite(ctx, usermem.BytesIOSequence(nil), offset, vfs.WriteOptions{})
		if err != nil || n != 0 {
			t.Fatalf("PWrite(offset=%#x, len=0) = (%d, %v), want (0, nil)", offset, n, err)
		}
		if len(ms.inv) != 0 {
			t.Fatalf("PWrite(offset=%#x, len=0) triggered invalidations: %+v", offset, ms.inv)
		}
		d.inode.dataMu.RLock()
		cseg := d.inode.cache.FirstSegment()
		cacheOK := cseg.Ok() && cseg.Range() == wantCacheMR && cseg.Value() == fr.Start && !cseg.NextSegment().Ok()
		d.inode.dataMu.RUnlock()
		if !cacheOK {
			t.Fatalf("PWrite(offset=%#x, len=0) altered cache", offset)
		}
	}
}

func TestSpecialFileZeroLengthWrite(t *testing.T) {
	t.Run("regular_file", func(t *testing.T) {
		pageSize := uint64(hostarch.PageSize)
		ctx, creds, _, vfsObj, root := mountTestLisafsFSWithOpts(t, lisafs.Statx{
			Mask:     linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_INO | linux.STATX_SIZE,
			Mode:     linux.S_IFREG | 0666,
			DevMajor: 0,
			DevMinor: 1,
			Ino:      101,
			Size:     2 * pageSize,
		}, moptDisableFileHandleSharing)

		pop := vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse("target")}
		fd, err := vfsObj.OpenAt(ctx, creds, &pop, &vfs.OpenOptions{Flags: linux.O_RDWR})
		if err != nil {
			t.Fatalf("OpenAt: %v", err)
		}
		defer fd.DecRef(ctx)
		if _, ok := fd.Impl().(*specialFileFD); !ok {
			t.Fatalf("fd.Impl() = %T, want *specialFileFD", fd.Impl())
		}

		d := fd.Dentry().Impl().(*dentry)
		ms := &recordingMappingSpace{}
		mapBase := hostarch.Addr(16 * pageSize)
		mapAR := hostarch.AddrRange{Start: mapBase, End: mapBase + hostarch.Addr(2*pageSize)}
		d.inode.mapsMu.Lock()
		d.inode.mappings.AddMapping(ms, mapAR, 0, true)
		d.inode.mapsMu.Unlock()
		defer func() {
			d.inode.mapsMu.Lock()
			d.inode.mappings.RemoveMapping(ms, mapAR, 0, true)
			d.inode.mapsMu.Unlock()
		}()

		for _, offset := range []int64{0, int64(pageSize), int64(pageSize) + 128, int64(2 * pageSize)} {
			n, err := fd.PWrite(ctx, usermem.BytesIOSequence(nil), offset, vfs.WriteOptions{})
			if err != nil || n != 0 {
				t.Fatalf("PWrite(offset=%#x, len=0) = (%d, %v), want (0, nil)", offset, n, err)
			}
			if len(ms.inv) != 0 {
				t.Fatalf("PWrite(offset=%#x, len=0) triggered invalidations: %+v", offset, ms.inv)
			}
		}
	})

	t.Run("non_seekable_fifo", func(t *testing.T) {
		ctx, creds, _, vfsObj, root := mountTestLisafsFS(t, lisafs.Statx{
			Mask:     linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_INO,
			Mode:     linux.S_IFIFO | 0666,
			DevMajor: 0,
			DevMinor: 1,
			Ino:      102,
		})

		pop := vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse("target")}
		fd, err := vfsObj.OpenAt(ctx, creds, &pop, &vfs.OpenOptions{Flags: linux.O_WRONLY | linux.O_NONBLOCK})
		if err != nil {
			t.Fatalf("OpenAt(fifo): %v", err)
		}
		defer fd.DecRef(ctx)

		if n, err := fd.Write(ctx, usermem.BytesIOSequence(nil), vfs.WriteOptions{}); err != nil || n != 0 {
			t.Fatalf("Write(len=0) on FIFO = (%d, %v), want (0, nil)", n, err)
		}
	})
}

// TestEmptyWriteKeepsOffsetAndSize verifies that a write of no bytes changes
// neither the file offset nor the file size, as in Linux.
func TestEmptyWriteKeepsOffsetAndSize(t *testing.T) {
	pageSize := uint64(hostarch.PageSize)
	for _, tc := range []struct {
		name      string
		mountOpts string
		ino       uint64
	}{
		{name: "regularFileFD", ino: 103},
		{name: "specialFileFD", mountOpts: moptDisableFileHandleSharing, ino: 104},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, creds, _, vfsObj, root := mountTestLisafsFSWithOpts(t, lisafs.Statx{
				Mask:     linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_INO | linux.STATX_SIZE,
				Mode:     linux.S_IFREG | 0666,
				DevMajor: 0,
				DevMinor: 1,
				Ino:      tc.ino,
				Size:     2 * pageSize,
			}, tc.mountOpts)
			pop := vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse("target")}

			// With O_APPEND, the write must not move the offset to the end of
			// the file.
			appendFD, err := vfsObj.OpenAt(ctx, creds, &pop, &vfs.OpenOptions{Flags: linux.O_RDWR | linux.O_APPEND})
			if err != nil {
				t.Fatalf("OpenAt(O_APPEND): %v", err)
			}
			defer appendFD.DecRef(ctx)
			if _, err := appendFD.Seek(ctx, 1, linux.SEEK_SET); err != nil {
				t.Fatalf("Seek(1, SEEK_SET): %v", err)
			}
			if n, err := appendFD.Write(ctx, usermem.BytesIOSequence(nil), vfs.WriteOptions{}); err != nil || n != 0 {
				t.Fatalf("Write(len=0) = (%d, %v), want (0, nil)", n, err)
			}
			if off, err := appendFD.Seek(ctx, 0, linux.SEEK_CUR); err != nil || off != 1 {
				t.Errorf("after Write(len=0) with O_APPEND, Seek(0, SEEK_CUR) = (%d, %v), want (1, nil)", off, err)
			}

			// Past the end of the file, the write must not change the file
			// size.
			fd, err := vfsObj.OpenAt(ctx, creds, &pop, &vfs.OpenOptions{Flags: linux.O_RDWR})
			if err != nil {
				t.Fatalf("OpenAt: %v", err)
			}
			defer fd.DecRef(ctx)
			if n, err := fd.PWrite(ctx, usermem.BytesIOSequence(nil), int64(3*pageSize), vfs.WriteOptions{}); err != nil || n != 0 {
				t.Fatalf("PWrite(offset=%#x, len=0) = (%d, %v), want (0, nil)", 3*pageSize, n, err)
			}
			d := fd.Dentry().Impl().(*dentry)
			if got, want := d.inode.size.Load(), 2*pageSize; got != want {
				t.Errorf("after PWrite(offset=%#x, len=0), file size = %d, want %d", 3*pageSize, got, want)
			}
		})
	}
}

func TestValidateRestoredFileType(t *testing.T) {
	for _, test := range []struct {
		name         string
		savedMode    uint32
		savedRdev    [2]uint32 // major, minor
		restoredMode uint32
		restoredRdev [2]uint32 // major, minor
		wantErr      bool
	}{
		{
			name:         "RegularFile",
			savedMode:    linux.S_IFREG | 0644,
			restoredMode: linux.S_IFREG | 0600,
		},
		{
			name:         "Directory",
			savedMode:    linux.S_IFDIR | 0755,
			restoredMode: linux.S_IFDIR | 0755,
		},
		{
			name:         "CharDevice",
			savedMode:    linux.S_IFCHR | 0666,
			savedRdev:    [2]uint32{1, 3},
			restoredMode: linux.S_IFCHR | 0666,
			restoredRdev: [2]uint32{1, 3},
		},
		{
			name:         "RegularFileReplacedByDirectory",
			savedMode:    linux.S_IFREG | 0644,
			restoredMode: linux.S_IFDIR | 0755,
			wantErr:      true,
		},
		{
			name:         "DirectoryReplacedBySymlink",
			savedMode:    linux.S_IFDIR | 0755,
			restoredMode: linux.S_IFLNK | 0777,
			wantErr:      true,
		},
		{
			name:         "FIFOReplacedByCharDevice",
			savedMode:    linux.S_IFIFO | 0644,
			restoredMode: linux.S_IFCHR | 0666,
			restoredRdev: [2]uint32{1, 3},
			wantErr:      true,
		},
		{
			name:         "RegularFileReplacedByBlockDevice",
			savedMode:    linux.S_IFREG | 0644,
			restoredMode: linux.S_IFBLK | 0660,
			restoredRdev: [2]uint32{8, 0},
			wantErr:      true,
		},
		{
			name:         "BlockDevice",
			savedMode:    linux.S_IFBLK | 0660,
			savedRdev:    [2]uint32{8, 0},
			restoredMode: linux.S_IFBLK | 0660,
			restoredRdev: [2]uint32{8, 0},
			wantErr:      true,
		},
		{
			name:         "CharDeviceMajorChanged",
			savedMode:    linux.S_IFCHR | 0666,
			savedRdev:    [2]uint32{1, 3},
			restoredMode: linux.S_IFCHR | 0666,
			restoredRdev: [2]uint32{4, 3},
			wantErr:      true,
		},
		{
			name:         "CharDeviceMinorChanged",
			savedMode:    linux.S_IFCHR | 0666,
			savedRdev:    [2]uint32{1, 3},
			restoredMode: linux.S_IFCHR | 0666,
			restoredRdev: [2]uint32{1, 5},
			wantErr:      true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			i := &inode{
				fs:        &filesystem{},
				mode:      atomicbitops.FromUint32(test.savedMode),
				rdevMajor: test.savedRdev[0],
				rdevMinor: test.savedRdev[1],
			}
			d := &dentry{inode: i}
			err := i.validateRestoredFileType(test.restoredMode, test.restoredRdev[0], test.restoredRdev[1], d)
			if !test.wantErr {
				if err != nil {
					t.Errorf("validateRestoredFileType(%#o, %d, %d) = %v, want nil", test.restoredMode, test.restoredRdev[0], test.restoredRdev[1], err)
				}
				return
			}
			var corruption vfs.ErrCorruption
			if !errors.As(err, &corruption) {
				t.Errorf("validateRestoredFileType(%#o, %d, %d) = %v, want vfs.ErrCorruption", test.restoredMode, test.restoredRdev[0], test.restoredRdev[1], err)
			}
		})
	}
}

func TestCompleteRestoreDirectFSNoProcSelfFD(t *testing.T) {
	prev := procSelfFD
	defer func() { procSelfFD = prev }()
	procSelfFD = -1

	ctx := contexttest.Context(t)
	var fs filesystem
	fs.opts.directfs.enabled = true
	err := fs.CompleteRestore(ctx, vfs.CompleteRestoreOptions{})
	if err == nil || !strings.Contains(err.Error(), "SetProcSelfFD") {
		t.Fatalf("CompleteRestore() = %v, want SetProcSelfFD error", err)
	}
}

// TestDirectfsOpenHandle checks which host file a directfs handle is of, and
// that only a read-only handle of a regular file shares the control FD's file
// description, and only when nothing prevents it.
func TestDirectfsOpenHandle(t *testing.T) {
	ctx := contexttest.Context(t)
	dir := t.TempDir()
	const contents = "0123456789"

	realProcSelfFD, err := unix.Open("/proc/self/fd", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("opening /proc/self/fd: %v", err)
	}
	defer unix.Close(realProcSelfFD)
	prev := procSelfFD
	defer func() { procSelfFD = prev }()

	// sharesOffset returns true if a and b have the same file description.
	sharesOffset := func(t *testing.T, a, b int) bool {
		t.Helper()
		const off = 3
		if _, err := unix.Seek(a, off, unix.SEEK_SET); err != nil {
			t.Fatalf("lseek(%d): %v", a, err)
		}
		got, err := unix.Seek(b, 0, unix.SEEK_CUR)
		if err != nil {
			t.Fatalf("lseek(%d): %v", b, err)
		}
		if _, err := unix.Seek(a, 0, unix.SEEK_SET); err != nil {
			t.Fatalf("lseek(%d): %v", a, err)
		}
		return got == off
	}

	// An overlayfs on the host copies a file of a lower layer up for each of
	// these, after which the control FD must not be read through. The
	// operations themselves may fail here.
	setStat := func(stat linux.Statx) func(*testing.T, *dentry) {
		return func(t *testing.T, d *dentry) {
			i := d.inode.impl.(*directfsInode)
			i.handleMu.Lock()
			defer i.handleMu.Unlock()
			i.setStatLocked(&stat)
		}
	}
	chmod := setStat(linux.Statx{Mask: linux.STATX_MODE, Mode: 0600})
	chown := setStat(linux.Statx{Mask: linux.STATX_UID | linux.STATX_GID, UID: uint32(unix.Getuid()), GID: uint32(unix.Getgid())})
	setXattr := func(t *testing.T, d *dentry) {
		d.inode.fs.renameMu.RLock()
		defer d.inode.fs.renameMu.RUnlock()
		d.inode.impl.(*directfsInode).setXattr(ctx, &vfs.SetXattrOptions{Name: "user.test", Value: "value"}, d)
	}
	removeXattr := func(t *testing.T, d *dentry) {
		d.inode.fs.renameMu.RLock()
		defer d.inode.fs.renameMu.RUnlock()
		d.inode.impl.(*directfsInode).removeXattr(ctx, "user.test", d)
	}
	link := func(t *testing.T, d *dentry) {
		dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("opening %q: %v", dir, err)
		}
		defer unix.Close(dirFD)
		parent := &directfsInode{controlFD: dirFD}
		// The name is taken, so that no dentry needs to be made for the link.
		procSelfFD = realProcSelfFD
		if _, err := parent.link(d, "taken", nil); err != unix.EEXIST {
			t.Fatalf("link() = %v, want EEXIST", err)
		}
	}
	openForWriting := func(t *testing.T, d *dentry) {
		procSelfFD = realProcSelfFD
		h, err := d.inode.impl.(*directfsInode).openHandle(unix.O_WRONLY)
		if err != nil {
			t.Fatalf("openHandle(O_WRONLY): %v", err)
		}
		h.close(ctx)
	}
	if err := unix.Mknod(dir+"/taken", linux.S_IFREG|0644, 0); err != nil {
		t.Fatalf("creating %q: %v", dir+"/taken", err)
	}

	const controlFlags = unix.O_RDONLY | unix.O_NONBLOCK
	for _, test := range []struct {
		name         string
		mode         uint32
		controlFlags int
		flags        uint32
		// If perFDHandles is true, the filesystem is mounted with
		// disable_file_handle_sharing.
		perFDHandles bool
		// before is called before the handle is opened.
		before func(*testing.T, *dentry)
		// shared is true if the handle must be a duplicate of the control FD,
		// which also means that it must be had without procfs.
		shared bool
	}{
		{name: "regular file, read-only", mode: linux.S_IFREG, controlFlags: controlFlags, flags: unix.O_RDONLY, shared: true},
		{name: "regular file, read-only, O_PATH control FD", mode: linux.S_IFREG, controlFlags: unix.O_PATH, flags: unix.O_RDONLY},
		{name: "regular file, read-only, handle per FD", mode: linux.S_IFREG, controlFlags: controlFlags, flags: unix.O_RDONLY, perFDHandles: true},
		{name: "regular file, read-only, after chmod", mode: linux.S_IFREG, controlFlags: controlFlags, flags: unix.O_RDONLY, before: chmod},
		{name: "regular file, read-only, after chown", mode: linux.S_IFREG, controlFlags: controlFlags, flags: unix.O_RDONLY, before: chown},
		{name: "regular file, read-only, after setxattr", mode: linux.S_IFREG, controlFlags: controlFlags, flags: unix.O_RDONLY, before: setXattr},
		{name: "regular file, read-only, after removexattr", mode: linux.S_IFREG, controlFlags: controlFlags, flags: unix.O_RDONLY, before: removeXattr},
		{name: "regular file, read-only, after link", mode: linux.S_IFREG, controlFlags: controlFlags, flags: unix.O_RDONLY, before: link},
		{name: "regular file, read-only, after an open for writing", mode: linux.S_IFREG, controlFlags: controlFlags, flags: unix.O_RDONLY, before: openForWriting},
		{name: "regular file, read-write", mode: linux.S_IFREG, controlFlags: controlFlags, flags: unix.O_RDWR},
		{name: "regular file, write-only", mode: linux.S_IFREG, controlFlags: controlFlags, flags: unix.O_WRONLY},
		{name: "directory", mode: linux.S_IFDIR, controlFlags: controlFlags, flags: unix.O_RDONLY},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := dir
			if test.mode == linux.S_IFREG {
				path = dir + "/file"
				unix.Unlink(path)
				fileFD, err := unix.Open(path, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0644)
				if err != nil {
					t.Fatalf("creating %q: %v", path, err)
				}
				if _, err := unix.Write(fileFD, []byte(contents)); err != nil {
					t.Fatalf("writing %q: %v", path, err)
				}
				unix.Close(fileFD)
			}
			controlFD, err := unix.Open(path, test.controlFlags|hostOpenFlags, 0)
			if err != nil {
				t.Fatalf("opening the control FD: %v", err)
			}
			defer unix.Close(controlFD)
			var fs filesystem
			fs.opts.regularFilesUseSpecialFileFD = test.perFDHandles
			i := &directfsInode{
				inode:     inode{fs: &fs, mode: atomicbitops.FromUint32(test.mode | 0644)},
				controlFD: controlFD,
			}
			i.inode.impl = i
			if test.before != nil {
				test.before(t, &dentry{inode: &i.inode})
			}

			procSelfFD = -1
			h, err := i.openHandle(test.flags)
			if !test.shared {
				if err == nil {
					h.close(ctx)
					t.Fatalf("openHandle(%#o) succeeded without procfs", test.flags)
				}
				procSelfFD = realProcSelfFD
				h, err = i.openHandle(test.flags)
			}
			if err != nil {
				t.Fatalf("openHandle(%#o): %v", test.flags, err)
			}
			defer h.close(ctx)
			hostFD := int(h.fd)
			if hostFD < 0 || hostFD == controlFD {
				t.Fatalf("openHandle(%#o) returned FD %d; the control FD is %d", test.flags, hostFD, controlFD)
			}

			var controlStat, handleStat unix.Stat_t
			if err := unix.Fstat(controlFD, &controlStat); err != nil {
				t.Fatalf("fstat(control FD): %v", err)
			}
			if err := unix.Fstat(hostFD, &handleStat); err != nil {
				t.Fatalf("fstat(handle): %v", err)
			}
			if controlStat.Dev != handleStat.Dev || controlStat.Ino != handleStat.Ino {
				t.Errorf("handle is of file (%d, %d), control FD of (%d, %d)", handleStat.Dev, handleStat.Ino, controlStat.Dev, controlStat.Ino)
			}
			fdFlags, err := unix.FcntlInt(uintptr(hostFD), unix.F_GETFL, 0)
			if err != nil {
				t.Fatalf("fcntl(F_GETFL): %v", err)
			}
			if fdFlags&unix.O_PATH != 0 {
				t.Errorf("handle is an O_PATH FD")
			}
			if got := uint32(fdFlags & unix.O_ACCMODE); got != test.flags {
				t.Errorf("handle has access mode %#o, want %#o", got, test.flags)
			}
			if test.mode == linux.S_IFREG && test.flags != unix.O_WRONLY {
				buf := make([]byte, len(contents))
				if n, err := unix.Pread(hostFD, buf, 0); err != nil || string(buf[:n]) != contents {
					t.Errorf("pread(handle) = %q, %v; want %q", buf[:n], err, contents)
				}
			}
			if test.controlFlags&unix.O_PATH == 0 {
				if got := sharesOffset(t, controlFD, hostFD); got != test.shared {
					t.Errorf("handle shares the control FD's file description: %t, want %t", got, test.shared)
				}
			}
		})
	}
}

// directfsTestConnImpl is the gofer of a directfs mount of the host directory
// dir. All that it does is to hand that directory to the client.
type directfsTestConnImpl struct {
	recycledInoConnImpl
	dir string
}

// +checklocksread:c.server.renameMu
// +checklocksexclude:c.fdsMu
func (s *directfsTestConnImpl) Mount(c *lisafs.Connection, mountNode *lisafs.Node) (*lisafs.ControlFD, lisafs.Statx, int, error) {
	hostFD, err := unix.Open(s.dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, lisafs.Statx{}, -1, err
	}
	controlFD, stat, _, err := s.recycledInoConnImpl.Mount(c, mountNode)
	return controlFD, stat, hostFD, err
}

// mountTestDirectfs mounts the host directory dir with directfs and the mount
// options opts. The credentials that it returns are those of the test
// process, which can own the files that it creates.
func mountTestDirectfs(t *testing.T, dir, opts string) (context.Context, *auth.Credentials, *vfs.VirtualFilesystem, vfs.VirtualDentry) {
	t.Helper()
	ctx := contexttest.Context(t)
	rootCreds := auth.CredentialsFromContext(ctx)
	creds := auth.NewUserCredentials(auth.KUID(unix.Getuid()), auth.KGID(unix.Getgid()), nil, nil, rootCreds.UserNamespace)

	hostProcSelfFD, err := unix.Open("/proc/self/fd", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("opening /proc/self/fd: %v", err)
	}
	prev := procSelfFD
	procSelfFD = hostProcSelfFD
	t.Cleanup(func() {
		procSelfFD = prev
		unix.Close(hostProcSelfFD)
	})

	serverSock, clientSock, err := unet.SocketPair(false)
	if err != nil {
		t.Fatalf("unet.SocketPair: %v", err)
	}
	srv := lisafs.NewServer()
	t.Cleanup(func() { srv.Destroy() })
	connImpl := &directfsTestConnImpl{dir: dir}
	connImpl.rootStat = lisafs.Statx{
		Mask:     linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_INO,
		Mode:     linux.S_IFDIR | 0755,
		DevMinor: 1,
		Ino:      1,
	}
	conn, err := srv.CreateConnection(serverSock, "/", lisafs.ConnectionOpts{WalkStatSupported: true}, connImpl)
	if err != nil {
		clientSock.Close()
		serverSock.Close()
		t.Fatalf("srv.CreateConnection: %v", err)
	}
	srv.StartConnection(conn)
	t.Cleanup(func() { srv.Wait() })

	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		clientSock.Close()
		t.Fatalf("vfsObj.Init: %v", err)
	}
	t.Cleanup(func() { vfsObj.Release(ctx) })
	vfsObj.MustRegisterFilesystemType(Name, FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{
		AllowUserMount: true,
	})

	sockFD, err := clientSock.Release()
	if err != nil {
		t.Fatalf("clientSock.Release: %v", err)
	}
	data := fmt.Sprintf("trans=fd,rfdno=%d,wfdno=%d,%s,%s", sockFD, sockFD, moptDirectfs, opts)
	mntns, err := vfsObj.NewMountNamespace(ctx, rootCreds, "", Name, &vfs.MountOptions{
		GetFilesystemOptions: vfs.GetFilesystemOptions{
			Data: data,
		},
	}, nil)
	if err != nil {
		_ = unix.Close(sockFD)
		t.Fatalf("NewMountNamespace(%q): %v", data, err)
	}
	t.Cleanup(func() { mntns.DecRef(ctx) })

	root := mntns.Root(ctx)
	t.Cleanup(func() { root.DecRef(ctx) })
	return ctx, creds, vfsObj, root
}

// TestHandleOfWrittenFile checks that the handle that the open file
// descriptions of a regular file share is readable from when the file is
// created or first opened for writing, so that reading the file afterwards
// takes no other open, and that the file is not expected to be readable when
// it is restored unless it was opened for reading.
func TestHandleOfWrittenFile(t *testing.T) {
	const contents = "0123456789"
	for _, mount := range []struct {
		name string
		opts string
		// If perFDHandles is true, each open file description has a handle of
		// its own.
		perFDHandles bool
	}{
		{name: "exclusive", opts: moptCache + "=" + cacheFSCache},
		{name: "shared", opts: moptCache + "=" + cacheRemoteRevalidating},
		{name: "handle per FD", opts: moptCache + "=" + cacheRemoteRevalidating + "," + moptDisableFileHandleSharing, perFDHandles: true},
	} {
		t.Run(mount.name, func(t *testing.T) {
			dir := t.TempDir()
			ctx, creds, vfsObj, root := mountTestDirectfs(t, dir, mount.opts)
			hostProcSelfFD := procSelfFD
			defer func() { procSelfFD = hostProcSelfFD }()

			open := func(t *testing.T, name string, flags uint32, mode linux.FileMode) *vfs.FileDescription {
				t.Helper()
				pop := vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse(name)}
				fd, err := vfsObj.OpenAt(ctx, creds, &pop, &vfs.OpenOptions{Flags: flags, Mode: mode})
				if err != nil {
					t.Fatalf("OpenAt(%q, %#o): %v", name, flags, err)
				}
				return fd
			}
			write := func(t *testing.T, fd *vfs.FileDescription, name string) {
				t.Helper()
				if n, err := fd.Write(ctx, usermem.BytesIOSequence([]byte(contents)), vfs.WriteOptions{}); err != nil || n != int64(len(contents)) {
					t.Errorf("Write() = (%d, %v), want (%d, nil)", n, err, len(contents))
				}
				// What is written goes to the host file, not to a cache.
				if got, err := os.ReadFile(dir + "/" + name); err != nil || string(got) != contents {
					t.Errorf("host file contains %q, %v; want %q", got, err, contents)
				}
			}
			createOnHost := func(t *testing.T, name string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(dir+"/"+name, []byte(contents), 0644); err != nil {
					t.Fatalf("creating %q: %v", name, err)
				}
				if err := os.Chmod(dir+"/"+name, mode); err != nil {
					t.Fatalf("chmod(%q): %v", name, err)
				}
			}
			// mayReadAnyFile is true if the host lets the test read files
			// whose mode forbids it, as it lets the sandbox of a container.
			createOnHost(t, "probe", 0200)
			mayReadAnyFile := false
			if hostFD, err := unix.Open(dir+"/probe", unix.O_RDONLY|unix.O_CLOEXEC, 0); err == nil {
				unix.Close(hostFD)
				mayReadAnyFile = true
			}
			// These checks don't end the test: a file description that is
			// left open keeps the mount, for which the test would wait.
			accessMode := func(t *testing.T, hostFD int32) int {
				t.Helper()
				flags, err := unix.FcntlInt(uintptr(hostFD), unix.F_GETFL, 0)
				if err != nil {
					t.Errorf("fcntl(%d, F_GETFL): %v", hostFD, err)
					return -1
				}
				return flags & unix.O_ACCMODE
			}
			// checkHandles checks the handles of fd's file, which open file
			// descriptions with the accesses in requested have asked for.
			checkHandles := func(t *testing.T, fd *vfs.FileDescription, wantAccessMode int, requested savedDentryRW) {
				t.Helper()
				i := fd.Dentry().Impl().(*dentry).inode
				i.handleMu.RLock()
				defer i.handleMu.RUnlock()
				readFD, writeFD, mmapFD := i.readFD.RacyLoad(), i.writeFD.RacyLoad(), i.mmapFD.RacyLoad()
				switch wantAccessMode {
				case unix.O_RDWR:
					if readFD < 0 || writeFD != readFD || mmapFD != readFD {
						t.Errorf("handles: readFD = %d, writeFD = %d, mmapFD = %d; want one FD", readFD, writeFD, mmapFD)
					} else if got := accessMode(t, readFD); got != unix.O_RDWR {
						t.Errorf("handle has access mode %#o, want O_RDWR", got)
					}
				case unix.O_WRONLY:
					if readFD >= 0 || writeFD < 0 || mmapFD >= 0 {
						t.Errorf("handles: readFD = %d, writeFD = %d, mmapFD = %d; want only writeFD", readFD, writeFD, mmapFD)
					} else if got := accessMode(t, writeFD); got != unix.O_WRONLY {
						t.Errorf("handle has access mode %#o, want O_WRONLY", got)
					}
				case unix.O_RDONLY:
					if readFD < 0 || writeFD >= 0 || mmapFD != readFD {
						t.Errorf("handles: readFD = %d, writeFD = %d, mmapFD = %d; want only readFD", readFD, writeFD, mmapFD)
					} else if got := accessMode(t, readFD); got != unix.O_RDONLY {
						t.Errorf("handle has access mode %#o, want O_RDONLY", got)
					}
				}
				if got := i.handleRequestsForSave(); got != requested {
					t.Errorf("handles to reopen after a restore: %+v, want %+v", got, requested)
				}
				if i.readHandleUnrequested.Load() && readFD < 0 {
					t.Errorf("a handle that is not readable is marked as readable without a request")
				}
			}
			// readWithoutOpening reads the file through a new open file
			// description, for which the host must not open anything: without
			// procfs, it cannot. It returns the host FD of the file's handle,
			// which the file description has now asked for.
			readWithoutOpening := func(t *testing.T, name, want string) int32 {
				t.Helper()
				procSelfFD = -1
				defer func() { procSelfFD = hostProcSelfFD }()
				fd := open(t, name, linux.O_RDONLY, 0)
				defer fd.DecRef(ctx)
				buf := make([]byte, len(contents)+1)
				n, err := fd.Read(ctx, usermem.BytesIOSequence(buf), vfs.ReadOptions{})
				if got := string(buf[:n]); got != want {
					t.Errorf("Read() = (%q, %v), want %q", got, err, want)
				}
				checkHandles(t, fd, unix.O_RDWR, savedDentryRW{read: true, write: true})
				return fd.Dentry().Impl().(*dentry).inode.readFD.Load()
			}

			if mount.perFDHandles {
				// Each handle is opened as the application asked.
				for _, test := range []struct {
					name  string
					flags uint32
				}{
					{name: "created", flags: linux.O_CREAT | linux.O_EXCL | linux.O_WRONLY},
					{name: "existing", flags: linux.O_WRONLY},
				} {
					if test.flags&linux.O_CREAT == 0 {
						createOnHost(t, test.name, 0644)
					}
					fd := open(t, test.name, test.flags, 0644)
					defer fd.DecRef(ctx)
					if got := accessMode(t, fd.Impl().(*specialFileFD).handle.fd); got != unix.O_WRONLY {
						t.Errorf("%s: handle has access mode %#o, want O_WRONLY", test.name, got)
					}
					i := fd.Dentry().Impl().(*dentry).inode
					if readFD, writeFD := i.readFD.Load(), i.writeFD.Load(); readFD >= 0 || writeFD >= 0 {
						t.Errorf("%s: the file has shared handles: readFD = %d, writeFD = %d", test.name, readFD, writeFD)
					}
				}
				return
			}

			t.Run("created for writing", func(t *testing.T) {
				fd := open(t, "created", linux.O_CREAT|linux.O_EXCL|linux.O_WRONLY, 0644)
				write(t, fd, "created")
				checkHandles(t, fd, unix.O_RDWR, savedDentryRW{write: true})
				handleFD := fd.Dentry().Impl().(*dentry).inode.readFD.Load()
				fd.DecRef(ctx)

				if got := readWithoutOpening(t, "created", contents); got != handleFD {
					t.Errorf("the handle changed from FD %d to FD %d", handleFD, got)
				}
			})
			t.Run("created for writing, not readable", func(t *testing.T) {
				// The host does not hold the mode of a file against the open
				// that creates it.
				fd := open(t, "created-unreadable", linux.O_CREAT|linux.O_EXCL|linux.O_WRONLY, 0200)
				defer fd.DecRef(ctx)
				if n, err := fd.Write(ctx, usermem.BytesIOSequence([]byte(contents)), vfs.WriteOptions{}); err != nil || n != int64(len(contents)) {
					t.Errorf("Write() = (%d, %v), want (%d, nil)", n, err, len(contents))
				}
				checkHandles(t, fd, unix.O_RDWR, savedDentryRW{write: true})
				buf := make([]byte, len(contents))
				d := fd.Dentry().Impl().(*dentry)
				handleFD := d.inode.readFD.Load()
				if n, err := unix.Pread(int(handleFD), buf, 0); err != nil || string(buf[:n]) != contents {
					t.Errorf("pread(handle) = %q, %v; want %q", buf[:n], err, contents)
				}
				if mayReadAnyFile {
					return
				}
				// A reader that the host turns away changes nothing: the
				// handle is still one that nothing has asked to read from.
				if err := d.ensureSharedHandle(ctx, true /* read */, false /* write */, true /* trunc */); !errors.Is(err, unix.EACCES) {
					t.Errorf("ensureSharedHandle(): %v, want EACCES", err)
				}
				checkHandles(t, fd, unix.O_RDWR, savedDentryRW{write: true})
				if got := d.inode.readFD.Load(); got != handleFD {
					t.Errorf("the handle changed from FD %d to FD %d", handleFD, got)
				}
				if n, err := unix.Pread(int(handleFD), buf, 0); err != nil || string(buf[:n]) != contents {
					t.Errorf("pread(handle) = %q, %v; want %q", buf[:n], err, contents)
				}
			})
			t.Run("created for reading and writing", func(t *testing.T) {
				fd := open(t, "created-rw", linux.O_CREAT|linux.O_EXCL|linux.O_RDWR, 0644)
				defer fd.DecRef(ctx)
				write(t, fd, "created-rw")
				checkHandles(t, fd, unix.O_RDWR, savedDentryRW{read: true, write: true})
			})
			t.Run("created for reading", func(t *testing.T) {
				fd := open(t, "created-ro", linux.O_CREAT|linux.O_EXCL|linux.O_RDONLY, 0644)
				defer fd.DecRef(ctx)
				checkHandles(t, fd, unix.O_RDONLY, savedDentryRW{read: true})
			})
			t.Run("opened for writing", func(t *testing.T) {
				createOnHost(t, "existing", 0644)
				fd := open(t, "existing", linux.O_WRONLY, 0)
				checkHandles(t, fd, unix.O_RDWR, savedDentryRW{write: true})
				fd.DecRef(ctx)
				readWithoutOpening(t, "existing", contents)
			})
			t.Run("opened for writing and truncated", func(t *testing.T) {
				createOnHost(t, "truncated", 0644)
				fd := open(t, "truncated", linux.O_WRONLY|linux.O_TRUNC, 0)
				checkHandles(t, fd, unix.O_RDWR, savedDentryRW{write: true})
				fd.DecRef(ctx)
				if got, err := os.ReadFile(dir + "/truncated"); err != nil || len(got) != 0 {
					t.Errorf("host file contains %q, %v; want nothing", got, err)
				}
				// Truncating the file again opens it again, as before.
				fd = open(t, "truncated", linux.O_WRONLY|linux.O_TRUNC, 0)
				checkHandles(t, fd, unix.O_RDWR, savedDentryRW{write: true})
				fd.DecRef(ctx)
				// So does a reader that truncates the file, which makes the
				// handle one that has been asked for.
				fd = open(t, "truncated", linux.O_RDONLY|linux.O_TRUNC, 0)
				defer fd.DecRef(ctx)
				checkHandles(t, fd, unix.O_RDWR, savedDentryRW{read: true, write: true})
			})
			t.Run("opened for nothing", func(t *testing.T) {
				createOnHost(t, "unopened", 0644)
				fd := open(t, "unopened", linux.O_PATH, 0)
				defer fd.DecRef(ctx)
				d := fd.Dentry().Impl().(*dentry)
				// Only a truncation makes ensureSharedHandle open the file
				// then, which leaves no handle.
				if err := d.ensureSharedHandle(ctx, false /* read */, false /* write */, true /* trunc */); err != nil {
					t.Errorf("ensureSharedHandle(): %v", err)
				}
				if got, err := os.ReadFile(dir + "/unopened"); err != nil || len(got) != 0 {
					t.Errorf("host file contains %q, %v; want nothing", got, err)
				}
				if readFD, writeFD := d.inode.readFD.Load(), d.inode.writeFD.Load(); readFD >= 0 || writeFD >= 0 {
					t.Errorf("handles: readFD = %d, writeFD = %d; want none", readFD, writeFD)
				}
				if got := d.inode.handleRequestsForSave(); got != (savedDentryRW{}) {
					t.Errorf("handles to reopen after a restore: %+v, want none", got)
				}
			})
			t.Run("opened for reading, then for writing", func(t *testing.T) {
				createOnHost(t, "read-first", 0644)
				rfd := open(t, "read-first", linux.O_RDONLY, 0)
				defer rfd.DecRef(ctx)
				checkHandles(t, rfd, unix.O_RDONLY, savedDentryRW{read: true})
				wfd := open(t, "read-first", linux.O_WRONLY, 0)
				defer wfd.DecRef(ctx)
				checkHandles(t, wfd, unix.O_RDWR, savedDentryRW{read: true, write: true})
			})
			t.Run("opened for writing, not readable", func(t *testing.T) {
				if mayReadAnyFile {
					t.Skip("the test may read any file")
				}
				createOnHost(t, "unreadable", 0200)
				// As when the file is restored where it can't be read.
				fd := open(t, "unreadable", linux.O_WRONLY, 0)
				defer fd.DecRef(ctx)
				checkHandles(t, fd, unix.O_WRONLY, savedDentryRW{write: true})
				if _, err := fd.PWrite(ctx, usermem.BytesIOSequence([]byte("abc")), 0, vfs.WriteOptions{}); err != nil {
					t.Errorf("PWrite(): %v", err)
				}
				if got, err := os.ReadFile(dir + "/unreadable"); err == nil {
					t.Errorf("host file is readable: %q", got)
				}
				// Only the first handle of a file is opened for reading too:
				// a truncation opens the file as before, even once it could
				// be read.
				if err := os.Chmod(dir+"/unreadable", 0600); err != nil {
					t.Fatalf("chmod: %v", err)
				}
				tfd := open(t, "unreadable", linux.O_WRONLY|linux.O_TRUNC, 0)
				defer tfd.DecRef(ctx)
				checkHandles(t, tfd, unix.O_WRONLY, savedDentryRW{write: true})
				if got, err := os.ReadFile(dir + "/unreadable"); err != nil || len(got) != 0 {
					t.Errorf("host file contains %q, %v; want nothing", got, err)
				}
				// A reader then gets a handle for both, as before.
				d := fd.Dentry().Impl().(*dentry)
				if err := d.ensureSharedHandle(ctx, true /* read */, false /* write */, false /* trunc */); err != nil {
					t.Errorf("ensureSharedHandle(): %v", err)
				}
				checkHandles(t, fd, unix.O_RDWR, savedDentryRW{read: true, write: true})
			})
		})
	}
}
