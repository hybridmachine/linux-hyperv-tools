// SPDX-License-Identifier: GPL-3.0-or-later

// Package sharefs exposes one host folder as a 9P2000.L file tree.
//
// All file access goes through os.Root, so nothing a guest sends can reach
// outside the shared folder, even through symlinks or NTFS junctions.
package sharefs

import (
	"errors"
	"hash/fnv"
	"io"
	"os"
	"path"
	"path/filepath"
	"sync"
	"time"

	"github.com/hugelgupf/p9/fsimpl/templatefs"
	"github.com/hugelgupf/p9/linux"
	"github.com/hugelgupf/p9/p9"
)

// Linux open(2) and unlinkat(2) flags as they appear on the wire.
const (
	flagExcl     = 0o200
	flagTrunc    = 0o1000
	atRemoveDir  = 0x200
	blockSize    = 4096
	v9fsMagic    = 0x01021997
	direntHeader = 24 // qid + offset + type + name length
)

// Directory entry types (DT_*) that Linux passes on to readdir(3) callers.
const (
	dtDir = 4
	dtReg = 8
	dtLnk = 10
)

// Options controls how a folder is presented to one guest connection.
type Options struct {
	ReadOnly bool
	UID, GID uint32
}

type fsys struct {
	root *os.Root
	opts Options
}

// New returns an attacher serving root. The caller keeps ownership of root and
// must not close it while connections are active.
func New(root *os.Root, opts Options) p9.Attacher {
	return &fsys{root: root, opts: opts}
}

// Attach implements p9.Attacher.
func (s *fsys) Attach() (p9.File, error) {
	return &node{fs: s, rel: "."}, nil
}

// node is one file handle ("fid"). rel is slash-separated and relative to the
// share root. The p9 server guarantees that rel only changes (in Renamed) while
// no other call is running.
type node struct {
	templatefs.NotImplementedFile

	fs   *fsys
	rel  string
	file *os.File

	dirMu   sync.Mutex
	entries p9.Dirents
}

var _ p9.File = (*node)(nil)

func (n *node) child(name string) string { return path.Join(n.rel, name) }

func (n *node) info() (os.FileInfo, error) {
	if n.file != nil {
		return n.file.Stat()
	}
	return n.fs.root.Lstat(filepath.FromSlash(n.rel))
}

// kind returns the file type bits shown to the guest.
func (s *fsys) kind(rel string, fi os.FileInfo) p9.FileMode {
	switch m := fi.Mode(); {
	case m.IsDir():
		return p9.ModeDirectory
	case m&os.ModeSymlink != 0:
		return p9.ModeSymlink
	case m&os.ModeIrregular != 0:
		// NTFS junctions. Show them as links, which the guest sees dangling,
		// rather than as files that cannot be opened.
		if _, err := s.root.Readlink(filepath.FromSlash(rel)); err == nil {
			return p9.ModeSymlink
		}
	}
	return p9.ModeRegular
}

func (s *fsys) qid(rel string, fi os.FileInfo) (p9.QID, p9.FileMode) {
	kind := s.kind(rel, fi)
	id := fileID(fi)
	if id == 0 {
		h := fnv.New64a()
		io.WriteString(h, rel)
		id = h.Sum64()
	}
	return p9.QID{
		Type:    kind.QIDType(),
		Version: uint32(fi.ModTime().UnixNano()) ^ uint32(fi.Size()<<8),
		Path:    id,
	}, kind
}

func (s *fsys) attr(rel string, fi os.FileInfo) (p9.QID, p9.AttrMask, p9.Attr) {
	qid, kind := s.qid(rel, fi)
	size := uint64(fi.Size())
	perm := permissions(fi)
	switch kind {
	case p9.ModeDirectory:
		size = blockSize
	case p9.ModeSymlink:
		perm = 0o777
	}
	mtime, atime := fi.ModTime(), accessTime(fi)
	return qid, p9.AttrMask{
		Mode: true, NLink: true, UID: true, GID: true, RDev: true,
		ATime: true, MTime: true, CTime: true, INo: true, Size: true, Blocks: true,
	}, p9.Attr{
		Mode: kind | perm,
		UID:  p9.UID(s.opts.UID),
		GID:  p9.GID(s.opts.GID),
		// A link count of 1 on directories tells find(1) not to infer
		// the number of subdirectories from it.
		NLink:            1,
		Size:             size,
		BlockSize:        blockSize,
		Blocks:           (size + 511) / 512,
		ATimeSeconds:     uint64(atime.Unix()),
		ATimeNanoSeconds: uint64(atime.Nanosecond()),
		MTimeSeconds:     uint64(mtime.Unix()),
		MTimeNanoSeconds: uint64(mtime.Nanosecond()),
		CTimeSeconds:     uint64(mtime.Unix()),
		CTimeNanoSeconds: uint64(mtime.Nanosecond()),
	}
}

// Walk implements p9.File.
func (n *node) Walk(names []string) ([]p9.QID, p9.File, error) {
	qids, f, _, _, err := n.WalkGetAttr(names)
	return qids, f, err
}

// WalkGetAttr implements p9.File.
func (n *node) WalkGetAttr(names []string) ([]p9.QID, p9.File, p9.AttrMask, p9.Attr, error) {
	next := &node{fs: n.fs, rel: n.rel}
	var (
		qids []p9.QID
		mask p9.AttrMask
		attr p9.Attr
	)
	if len(names) == 0 {
		fi, err := n.info()
		if err != nil {
			return nil, nil, mask, attr, toErrno(err)
		}
		_, mask, attr = n.fs.attr(n.rel, fi)
		return nil, next, mask, attr, nil
	}
	for _, name := range names {
		if !validName(name) {
			return nil, nil, mask, attr, linux.ENOENT
		}
		next.rel = next.child(name)
		fi, err := next.info()
		if err != nil {
			return nil, nil, mask, attr, toErrno(err)
		}
		var qid p9.QID
		qid, mask, attr = n.fs.attr(next.rel, fi)
		qids = append(qids, qid)
	}
	return qids, next, mask, attr, nil
}

// GetAttr implements p9.File.
func (n *node) GetAttr(p9.AttrMask) (p9.QID, p9.AttrMask, p9.Attr, error) {
	fi, err := n.info()
	if err != nil {
		return p9.QID{}, p9.AttrMask{}, p9.Attr{}, toErrno(err)
	}
	qid, mask, attr := n.fs.attr(n.rel, fi)
	return qid, mask, attr, nil
}

// StatFS implements p9.File.
func (n *node) StatFS() (p9.FSStat, error) {
	total, free, avail, err := diskSpace(n.fs.root)
	if err != nil {
		return p9.FSStat{}, toErrno(err)
	}
	return p9.FSStat{
		Type:            v9fsMagic,
		BlockSize:       blockSize,
		Blocks:          total / blockSize,
		BlocksFree:      free / blockSize,
		BlocksAvailable: avail / blockSize,
		NameLength:      255,
	}, nil
}

// SetAttr implements p9.File.
func (n *node) SetAttr(valid p9.SetAttrMask, attr p9.SetAttr) error {
	if n.fs.opts.ReadOnly {
		return linux.EROFS
	}
	// Ownership is not stored on the host, so only a no-op chown can succeed.
	if valid.UID && uint32(attr.UID) != n.fs.opts.UID || valid.GID && uint32(attr.GID) != n.fs.opts.GID {
		return linux.EPERM
	}
	name := filepath.FromSlash(n.rel)
	if valid.Size {
		if err := n.truncate(name, int64(attr.Size)); err != nil {
			return toErrno(err)
		}
	}
	if valid.Permissions {
		if err := n.fs.root.Chmod(name, os.FileMode(attr.Permissions&0o777)); err != nil {
			return toErrno(err)
		}
	}
	if valid.ATime || valid.MTime {
		// A zero time leaves that timestamp unchanged.
		var atime, mtime time.Time
		now := time.Now()
		if valid.ATime {
			atime = now
			if valid.ATimeNotSystemTime {
				atime = time.Unix(int64(attr.ATimeSeconds), int64(attr.ATimeNanoSeconds))
			}
		}
		if valid.MTime {
			mtime = now
			if valid.MTimeNotSystemTime {
				mtime = time.Unix(int64(attr.MTimeSeconds), int64(attr.MTimeNanoSeconds))
			}
		}
		if err := n.fs.root.Chtimes(name, atime, mtime); err != nil {
			return toErrno(err)
		}
	}
	return nil
}

func (n *node) truncate(name string, size int64) error {
	f, err := n.fs.root.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Truncate(size), f.Close())
}

// Open implements p9.File.
func (n *node) Open(flags p9.OpenFlags) (p9.QID, uint32, error) {
	fi, err := n.info()
	if err != nil {
		return p9.QID{}, 0, toErrno(err)
	}
	if !fi.IsDir() && !fi.Mode().IsRegular() {
		return p9.QID{}, 0, linux.EACCES
	}
	if n.fs.opts.ReadOnly && (flags.Mode() != p9.ReadOnly || flags&flagTrunc != 0) {
		return p9.QID{}, 0, linux.EROFS
	}
	f, err := n.fs.root.OpenFile(filepath.FromSlash(n.rel), osFlags(flags), 0)
	if err != nil {
		return p9.QID{}, 0, toErrno(err)
	}
	if fi, err = f.Stat(); err != nil {
		f.Close()
		return p9.QID{}, 0, toErrno(err)
	}
	n.file = f
	qid, _ := n.fs.qid(n.rel, fi)
	return qid, 0, nil
}

// osFlags converts wire flags. O_APPEND is dropped on purpose: the client
// already sends the right offset, and Go refuses WriteAt on append-mode files.
func osFlags(flags p9.OpenFlags) int {
	out := os.O_RDONLY
	switch flags.Mode() {
	case p9.WriteOnly:
		out = os.O_WRONLY
	case p9.ReadWrite:
		out = os.O_RDWR
	}
	if flags&flagTrunc != 0 {
		out |= os.O_TRUNC
	}
	return out
}

// Close implements p9.File.
func (n *node) Close() error {
	if n.file == nil {
		return nil
	}
	return n.file.Close()
}

// ReadAt implements p9.File.
func (n *node) ReadAt(p []byte, off int64) (int, error) {
	c, err := n.file.ReadAt(p, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return c, toErrno(err)
	}
	return c, err
}

// WriteAt implements p9.File.
func (n *node) WriteAt(p []byte, off int64) (int, error) {
	if n.fs.opts.ReadOnly {
		return 0, linux.EROFS
	}
	c, err := n.file.WriteAt(p, off)
	if err != nil {
		return c, toErrno(err)
	}
	return c, nil
}

// FSync implements p9.File.
func (n *node) FSync() error {
	if n.file == nil || n.fs.opts.ReadOnly {
		return nil
	}
	return syncFile(n.file)
}

// creatable checks that a new entry called name may be added to this folder.
func (n *node) creatable(name string) error {
	if n.fs.opts.ReadOnly {
		return linux.EROFS
	}
	if !validName(name) {
		return linux.EINVAL
	}
	return nil
}

func (n *node) lstatQID(rel string) (p9.QID, error) {
	fi, err := n.fs.root.Lstat(filepath.FromSlash(rel))
	if err != nil {
		return p9.QID{}, toErrno(err)
	}
	qid, _ := n.fs.qid(rel, fi)
	return qid, nil
}

// Create implements p9.File.
func (n *node) Create(name string, flags p9.OpenFlags, perm p9.FileMode, _ p9.UID, _ p9.GID) (p9.File, p9.QID, uint32, error) {
	if err := n.creatable(name); err != nil {
		return nil, p9.QID{}, 0, err
	}
	out := osFlags(flags) | os.O_CREATE
	if flags&flagExcl != 0 {
		out |= os.O_EXCL
	}
	rel := n.child(name)
	f, err := n.fs.root.OpenFile(filepath.FromSlash(rel), out, os.FileMode(perm&0o777))
	if err != nil {
		return nil, p9.QID{}, 0, toErrno(err)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, p9.QID{}, 0, toErrno(err)
	}
	qid, _ := n.fs.qid(rel, fi)
	return &node{fs: n.fs, rel: rel, file: f}, qid, 0, nil
}

// Mkdir implements p9.File.
func (n *node) Mkdir(name string, perm p9.FileMode, _ p9.UID, _ p9.GID) (p9.QID, error) {
	if err := n.creatable(name); err != nil {
		return p9.QID{}, err
	}
	rel := n.child(name)
	if err := n.fs.root.Mkdir(filepath.FromSlash(rel), os.FileMode(perm&0o777)); err != nil {
		return p9.QID{}, toErrno(err)
	}
	return n.lstatQID(rel)
}

// Mknod implements p9.File. Only regular files make sense on a Windows host.
func (n *node) Mknod(name string, mode p9.FileMode, _, _ uint32, uid p9.UID, gid p9.GID) (p9.QID, error) {
	if t := mode.FileType(); t != 0 && t != p9.ModeRegular {
		return p9.QID{}, linux.EPERM
	}
	f, qid, _, err := n.Create(name, p9.WriteOnly|flagExcl, mode, uid, gid)
	if err != nil {
		return p9.QID{}, err
	}
	f.Close()
	return qid, nil
}

// Symlink implements p9.File.
func (n *node) Symlink(target, name string, _ p9.UID, _ p9.GID) (p9.QID, error) {
	if err := n.creatable(name); err != nil {
		return p9.QID{}, err
	}
	// Host programs follow these links too, so never plant one that leads out
	// of the share.
	if path.IsAbs(target) || !filepath.IsLocal(filepath.FromSlash(path.Join(n.rel, target))) {
		return p9.QID{}, linux.EPERM
	}
	rel := n.child(name)
	if err := n.fs.root.Symlink(filepath.FromSlash(target), filepath.FromSlash(rel)); err != nil {
		return p9.QID{}, toErrno(err)
	}
	return n.lstatQID(rel)
}

// Readlink implements p9.File.
func (n *node) Readlink() (string, error) {
	target, err := n.fs.root.Readlink(filepath.FromSlash(n.rel))
	if err != nil {
		return "", toErrno(err)
	}
	return filepath.ToSlash(target), nil
}

// Link implements p9.File.
func (n *node) Link(target p9.File, name string) error {
	if err := n.creatable(name); err != nil {
		return err
	}
	old, ok := target.(*node)
	if !ok {
		return linux.EINVAL
	}
	return toErrno(n.fs.root.Link(filepath.FromSlash(old.rel), filepath.FromSlash(n.child(name))))
}

// RenameAt implements p9.File.
func (n *node) RenameAt(oldName string, newDir p9.File, newName string) error {
	dir, ok := newDir.(*node)
	if !ok {
		return linux.EINVAL
	}
	if err := dir.creatable(newName); err != nil {
		return err
	}
	if !validName(oldName) {
		return linux.ENOENT
	}
	return toErrno(n.fs.root.Rename(filepath.FromSlash(n.child(oldName)), filepath.FromSlash(dir.child(newName))))
}

// Renamed implements p9.File.
func (n *node) Renamed(newDir p9.File, newName string) {
	n.rel = newDir.(*node).child(newName)
}

// UnlinkAt implements p9.File.
func (n *node) UnlinkAt(name string, flags uint32) error {
	if n.fs.opts.ReadOnly {
		return linux.EROFS
	}
	if !validName(name) {
		return linux.ENOENT
	}
	rel := filepath.FromSlash(n.child(name))
	fi, err := n.fs.root.Lstat(rel)
	if err != nil {
		return toErrno(err)
	}
	if wantDir := flags&atRemoveDir != 0; wantDir != fi.IsDir() {
		if wantDir {
			return linux.ENOTDIR
		}
		return linux.EISDIR
	}
	return toErrno(n.fs.root.Remove(rel))
}

// Readdir implements p9.File. count is a byte budget. The listing is taken once,
// when the guest starts reading, so offsets stay valid while entries come and go.
func (n *node) Readdir(offset uint64, count uint32) (p9.Dirents, error) {
	n.dirMu.Lock()
	defer n.dirMu.Unlock()
	if offset == 0 || n.entries == nil {
		if err := n.loadEntries(); err != nil {
			return nil, toErrno(err)
		}
	}
	if offset >= uint64(len(n.entries)) {
		return nil, io.EOF
	}
	rest, used := n.entries[offset:], 0
	for i, e := range rest {
		if used += direntHeader + len(e.Name); used > int(count) {
			return rest[:i], nil
		}
	}
	return rest, nil
}

func (n *node) loadEntries() error {
	if _, err := n.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	list, err := n.file.ReadDir(-1)
	if err != nil {
		return err
	}
	n.entries = make(p9.Dirents, 0, len(list)+2)
	add := func(name, rel string, fi os.FileInfo) {
		qid, kind := n.fs.qid(rel, fi)
		dt := p9.QIDType(dtReg)
		switch kind {
		case p9.ModeDirectory:
			dt = dtDir
		case p9.ModeSymlink:
			dt = dtLnk
		}
		n.entries = append(n.entries, p9.Dirent{QID: qid, Offset: uint64(len(n.entries) + 1), Type: dt, Name: name})
	}
	for _, d := range [][2]string{{".", n.rel}, {"..", path.Dir(n.rel)}} {
		if fi, err := n.fs.root.Lstat(filepath.FromSlash(d[1])); err == nil {
			add(d[0], d[1], fi)
		}
	}
	for _, e := range list {
		rel := n.child(e.Name())
		fi, err := e.Info()
		if err == nil && fileID(fi) == 0 {
			// Some Windows volumes leave file IDs out of listings. Ask for the
			// file itself, so that the ID matches what a lookup reports.
			fi, err = n.fs.root.Lstat(filepath.FromSlash(rel))
		}
		// Entries deleted since the listing was taken are skipped.
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		add(e.Name(), rel, fi)
	}
	return nil
}

// Lock implements p9.File. The guest kernel already arbitrates locks between
// its own processes and only then asks the server. Accepting them here makes
// flock(2) work inside the guest; locks are not visible to Windows programs.
func (n *node) Lock(int, p9.LockType, p9.LockFlags, uint64, uint64, string) (p9.LockStatus, error) {
	return p9.LockStatusOK, nil
}

// Extended attributes are not supported.
func (n *node) SetXattr(string, []byte, p9.XattrFlags) error { return linux.EOPNOTSUPP }
func (n *node) GetXattr(string) ([]byte, error)              { return nil, linux.EOPNOTSUPP }
func (n *node) ListXattrs() ([]string, error)                { return nil, linux.EOPNOTSUPP }
func (n *node) RemoveXattr(string) error                     { return linux.EOPNOTSUPP }
