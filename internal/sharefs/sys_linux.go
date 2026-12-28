// SPDX-License-Identifier: GPL-3.0-or-later

package sharefs

// The host is always Windows in production. This file lets the same server run
// on Linux so it can be tested without a Hyper-V machine.

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/hugelgupf/p9/linux"
	"github.com/hugelgupf/p9/p9"
)

func validName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

func fileID(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}

func permissions(fi os.FileInfo) p9.FileMode { return p9.FileMode(fi.Mode().Perm()) }

func accessTime(fi os.FileInfo) time.Time {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return time.Unix(st.Atim.Unix())
	}
	return fi.ModTime()
}

func diskSpace(root *os.Root) (total, free, avail uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(root.Name(), &st); err != nil {
		return 0, 0, 0, err
	}
	bs := uint64(st.Bsize)
	return st.Blocks * bs, st.Bfree * bs, st.Bavail * bs, nil
}

func syncFile(f *os.File) error { return toErrno(f.Sync()) }

func toErrno(err error) error {
	if err == nil {
		return nil
	}
	// Checked first because ExtractErrno reports ENOTEMPTY as EEXIST.
	if errno := syscall.Errno(0); errors.As(err, &errno) {
		return linux.Errno(errno)
	}
	return linux.ExtractErrno(err)
}
