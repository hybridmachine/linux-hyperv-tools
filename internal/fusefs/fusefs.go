// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

// Package fusefs mounts a 9P file tree through FUSE, for kernels that have no
// 9P file system of their own (Red Hat Enterprise Linux and its rebuilds).
//
// Nothing is cached beyond what the kernel does for open files: every lookup
// asks the host, so changes made on Windows show up straight away.
package fusefs

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/hugelgupf/p9/linux"
	"github.com/hugelgupf/p9/p9"
)

const (
	atRemoveDir  = 0x200
	readdirBytes = 64 << 10
)

// Options describes the mount.
type Options struct {
	// Source is shown as the device in mount(8) and df(1).
	Source   string
	ReadOnly bool
}

// Mount mounts root on target. The mount works for as long as the calling
// process runs; Wait on the returned server blocks until it is unmounted.
func Mount(target string, root p9.File, opts Options) (*fuse.Server, error) {
	qid, _, _, err := root.GetAttr(p9.AttrMaskAll)
	if err != nil {
		return nil, err
	}
	flags := uintptr(syscall.MS_NOSUID | syscall.MS_NODEV)
	if opts.ReadOnly {
		flags |= syscall.MS_RDONLY
	}
	return fs.Mount(target, &node{file: root, id: qid.Path, gen: new(atomic.Uint64)}, &fs.Options{
		MountOptions: fuse.MountOptions{
			// Mount directly rather than through fusermount, which minimal
			// installations do not have.
			DirectMountStrict: true,
			DirectMountFlags:  flags,
			FsName:            opts.Source,
			Name:              "hvshare",
			// root mounts but ordinary users need access. The kernel checks
			// owner and mode, as it does for any other file system.
			AllowOther:    true,
			Options:       []string{"default_permissions"},
			DisableXAttrs: true,
			// Entries are looked up again on use, so attributes sent along
			// with a listing would be wasted.
			DisableReadDirPlus: true,
		},
		NullPermissions: true,
		RootStableAttr:  &fs.StableAttr{Ino: qid.Path},
	})
}

// node is a file or folder known to the kernel. file is a 9P handle that is
// never opened itself. The host keeps it pointing at the right path when the
// guest renames things. The 9P client releases it when node is garbage
// collected, which avoids racing with lookups that revive a forgotten node.
type node struct {
	fs.Inode
	file p9.File
	id   uint64
	gen  *atomic.Uint64
}

var _ = (interface {
	fs.InodeEmbedder
	fs.NodeStatfser
	fs.NodeGetattrer
	fs.NodeSetattrer
	fs.NodeReadlinker
	fs.NodeOpener
	fs.NodeFsyncer
	fs.NodeLookuper
	fs.NodeReaddirer
	fs.NodeCreater
	fs.NodeMkdirer
	fs.NodeMknoder
	fs.NodeSymlinker
	fs.NodeLinker
	fs.NodeUnlinker
	fs.NodeRmdirer
	fs.NodeRenamer
})((*node)(nil))

// toErrno keeps errors reported by the host. Anything else means that the
// connection failed.
func toErrno(err error) syscall.Errno {
	if err == nil {
		return 0
	}
	if e := linux.Errno(0); errors.As(err, &e) {
		return syscall.Errno(e)
	}
	return syscall.EIO
}

func fillAttr(out *fuse.Attr, qid p9.QID, a p9.Attr) {
	out.Ino = qid.Path
	out.Mode = uint32(a.Mode)
	out.Nlink = uint32(a.NLink)
	out.Uid, out.Gid = uint32(a.UID), uint32(a.GID)
	out.Size, out.Blocks, out.Blksize = a.Size, a.Blocks, uint32(a.BlockSize)
	out.Atime, out.Atimensec = a.ATimeSeconds, uint32(a.ATimeNanoSeconds)
	out.Mtime, out.Mtimensec = a.MTimeSeconds, uint32(a.MTimeNanoSeconds)
	out.Ctime, out.Ctimensec = a.CTimeSeconds, uint32(a.CTimeNanoSeconds)
}

// Lookup implements fs.NodeLookuper.
func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	// A name that still leads to the same file must keep its inode. Otherwise
	// open files, locks and memory maps of one file would not be shared.
	if child := n.GetChild(name); child != nil {
		if c, ok := child.Operations().(*node); ok {
			qid, _, attr, err := c.file.GetAttr(p9.AttrMaskAll)
			if err == nil && qid.Path == c.id && uint32(attr.Mode)&syscall.S_IFMT == child.Mode() {
				fillAttr(&out.Attr, qid, attr)
				return child, 0
			}
		}
	}
	qids, file, _, attr, err := n.file.WalkGetAttr([]string{name})
	if err != nil {
		return nil, toErrno(err)
	}
	if len(qids) != 1 {
		file.Close()
		return nil, syscall.EIO
	}
	fillAttr(&out.Attr, qids[0], attr)
	// Gen makes every node distinct. Two names with the same ID, such as hard
	// links, need separate handles because the host tracks handles by path.
	return n.NewInode(ctx, &node{file: file, id: qids[0].Path, gen: n.gen}, fs.StableAttr{
		Mode: uint32(attr.Mode) & syscall.S_IFMT,
		Ino:  qids[0].Path,
		Gen:  n.gen.Add(1),
	}), 0
}

// Getattr implements fs.NodeGetattrer.
func (n *node) Getattr(_ context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	// A deleted file can only be reached through its open handle.
	file := n.file
	if h, ok := f.(*handle); ok {
		file = h.file
	}
	qid, _, attr, err := file.GetAttr(p9.AttrMaskAll)
	if err != nil {
		return toErrno(err)
	}
	fillAttr(&out.Attr, qid, attr)
	return 0
}

// Setattr implements fs.NodeSetattrer.
func (n *node) Setattr(ctx context.Context, f fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	var (
		valid p9.SetAttrMask
		attr  p9.SetAttr
	)
	if mode, ok := in.GetMode(); ok {
		valid.Permissions, attr.Permissions = true, p9.FileMode(mode&0o7777)
	}
	if uid, ok := in.GetUID(); ok {
		valid.UID, attr.UID = true, p9.UID(uid)
	}
	if gid, ok := in.GetGID(); ok {
		valid.GID, attr.GID = true, p9.GID(gid)
	}
	if size, ok := in.GetSize(); ok {
		valid.Size, attr.Size = true, size
	}
	// "Now" is left to the host's clock, which stamps ordinary writes too.
	if t, ok := in.GetATime(); ok {
		valid.ATime, valid.ATimeNotSystemTime = true, in.Valid&fuse.FATTR_ATIME_NOW == 0
		attr.ATimeSeconds, attr.ATimeNanoSeconds = split(t)
	}
	if t, ok := in.GetMTime(); ok {
		valid.MTime, valid.MTimeNotSystemTime = true, in.Valid&fuse.FATTR_MTIME_NOW == 0
		attr.MTimeSeconds, attr.MTimeNanoSeconds = split(t)
	}
	if valid != (p9.SetAttrMask{}) {
		if err := n.file.SetAttr(valid, attr); err != nil {
			return toErrno(err)
		}
	}
	return n.Getattr(ctx, f, out)
}

func split(t time.Time) (sec, nsec uint64) { return uint64(t.Unix()), uint64(t.Nanosecond()) }

// Statfs implements fs.NodeStatfser.
func (n *node) Statfs(_ context.Context, out *fuse.StatfsOut) syscall.Errno {
	st, err := n.file.StatFS()
	if err != nil {
		return toErrno(err)
	}
	out.Bsize, out.Frsize = st.BlockSize, st.BlockSize
	out.Blocks, out.Bfree, out.Bavail = st.Blocks, st.BlocksFree, st.BlocksAvailable
	out.Files, out.Ffree = st.Files, st.FilesFree
	out.NameLen = st.NameLength
	return 0
}

// Readlink implements fs.NodeReadlinker.
func (n *node) Readlink(context.Context) ([]byte, syscall.Errno) {
	target, err := n.file.Readlink()
	return []byte(target), toErrno(err)
}

// Readdir implements fs.NodeReaddirer.
func (n *node) Readdir(context.Context) (fs.DirStream, syscall.Errno) {
	_, dir, err := n.file.Walk(nil)
	if err != nil {
		return nil, toErrno(err)
	}
	defer dir.Close()
	if _, _, err := dir.Open(p9.ReadOnly); err != nil {
		return nil, toErrno(err)
	}
	var list []fuse.DirEntry
	for offset := uint64(0); ; {
		page, err := dir.Readdir(offset, readdirBytes)
		if err != nil {
			return nil, toErrno(err)
		}
		if len(page) == 0 {
			return fs.NewListDirStream(list), 0
		}
		for _, e := range page {
			// The host sends readdir(3) types, which are the top mode bits.
			list = append(list, fuse.DirEntry{Name: e.Name, Ino: e.QID.Path, Mode: uint32(e.Type) << 12})
		}
		offset = page[len(page)-1].Offset
	}
}

// openFlags keeps the open(2) flags that the host needs to know about.
func openFlags(flags uint32) p9.OpenFlags {
	return p9.OpenFlags(flags & (syscall.O_ACCMODE | syscall.O_TRUNC | syscall.O_EXCL))
}

// Open implements fs.NodeOpener.
func (n *node) Open(_ context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	_, file, err := n.file.Walk(nil)
	if err != nil {
		return nil, 0, toErrno(err)
	}
	if _, _, err := file.Open(openFlags(flags)); err != nil {
		file.Close()
		return nil, 0, toErrno(err)
	}
	return &handle{file: file}, 0, 0
}

// Create implements fs.NodeCreater.
func (n *node) Create(ctx context.Context, name string, flags, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	// Creating turns the folder handle into one for the new file, so use a copy.
	_, dir, err := n.file.Walk(nil)
	if err != nil {
		return nil, nil, 0, toErrno(err)
	}
	file, _, _, err := dir.Create(name, openFlags(flags), p9.FileMode(mode&0o777), p9.NoUID, p9.NoGID)
	if err != nil {
		dir.Close()
		return nil, nil, 0, toErrno(err)
	}
	child, errno := n.Lookup(ctx, name, out)
	if errno != 0 {
		file.Close()
		return nil, nil, 0, errno
	}
	return child, &handle{file: file}, 0, 0
}

// added finishes an operation that made a new entry.
func (n *node) added(ctx context.Context, name string, out *fuse.EntryOut, err error) (*fs.Inode, syscall.Errno) {
	if err != nil {
		return nil, toErrno(err)
	}
	return n.Lookup(ctx, name, out)
}

// Mkdir implements fs.NodeMkdirer.
func (n *node) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	_, err := n.file.Mkdir(name, p9.FileMode(mode&0o777), p9.NoUID, p9.NoGID)
	return n.added(ctx, name, out, err)
}

// Mknod implements fs.NodeMknoder.
func (n *node) Mknod(ctx context.Context, name string, mode, _ uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if t := mode & syscall.S_IFMT; t != 0 && t != syscall.S_IFREG {
		return nil, syscall.EPERM
	}
	_, err := n.file.Mknod(name, p9.ModeRegular|p9.FileMode(mode&0o777), 0, 0, p9.NoUID, p9.NoGID)
	return n.added(ctx, name, out, err)
}

// Symlink implements fs.NodeSymlinker.
func (n *node) Symlink(ctx context.Context, target, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	_, err := n.file.Symlink(target, name, p9.NoUID, p9.NoGID)
	return n.added(ctx, name, out, err)
}

// Link implements fs.NodeLinker.
func (n *node) Link(ctx context.Context, target fs.InodeEmbedder, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	old, ok := target.(*node)
	if !ok {
		return nil, syscall.EXDEV
	}
	return n.added(ctx, name, out, n.file.Link(old.file, name))
}

// Unlink implements fs.NodeUnlinker.
func (n *node) Unlink(_ context.Context, name string) syscall.Errno {
	return toErrno(n.file.UnlinkAt(name, 0))
}

// Rmdir implements fs.NodeRmdirer.
func (n *node) Rmdir(_ context.Context, name string) syscall.Errno {
	return toErrno(n.file.UnlinkAt(name, atRemoveDir))
}

// Rename implements fs.NodeRenamer.
func (n *node) Rename(_ context.Context, name string, newParent fs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	dir, ok := newParent.(*node)
	if !ok {
		return syscall.EXDEV
	}
	if flags != 0 {
		return syscall.EINVAL // No-replace and exchange have no 9P equivalent.
	}
	return toErrno(n.file.RenameAt(name, dir.file, newName))
}

// Fsync implements fs.NodeFsyncer. Folders have no handle and nothing to flush.
func (n *node) Fsync(_ context.Context, f fs.FileHandle, _ uint32) syscall.Errno {
	if h, ok := f.(*handle); ok {
		return toErrno(h.file.FSync())
	}
	return 0
}

// handle is an open file.
type handle struct{ file p9.File }

var _ = (interface {
	fs.FileReader
	fs.FileWriter
	fs.FileReleaser
})((*handle)(nil))

// Read implements fs.FileReader.
func (h *handle) Read(_ context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	n, err := h.file.ReadAt(dest, off)
	// Compare directly instead of using errors.Is. If the connection drops
	// while a request waits for its reply, the error also matches io.EOF, and
	// treating that as the end of the file would hand out truncated data.
	if err != nil && err != io.EOF {
		return nil, toErrno(err)
	}
	return fuse.ReadResultData(dest[:n]), 0
}

// Write implements fs.FileWriter.
func (h *handle) Write(_ context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	n, err := h.file.WriteAt(data, off)
	return uint32(n), toErrno(err)
}

// Release implements fs.FileReleaser.
func (h *handle) Release(context.Context) syscall.Errno {
	return toErrno(h.file.Close())
}
