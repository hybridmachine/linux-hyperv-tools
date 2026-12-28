// SPDX-License-Identifier: GPL-3.0-or-later

package sharefs

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"syscall"
	"time"

	"github.com/hugelgupf/p9/linux"
	"github.com/hugelgupf/p9/p9"
	"golang.org/x/sys/windows"
)

// validName reports whether name is an ordinary Windows file name. "\" would be
// taken as a path separator and ":" would open an NTFS alternate data stream.
// Trailing dots and spaces create files that Explorer cannot delete.
func validName(name string) bool {
	if name == "" || name == "." || name == ".." || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool {
		return r < 0x20 || strings.ContainsRune(`\/:*?"<>|`, r)
	})
}

// fileID returns the NTFS file index, or 0 if it is unavailable.
//
// os.FileInfo already carries the index for os.SameFile but does not export it.
// Reading it here avoids opening every file a second time on each lookup. The
// caller falls back to a path hash if a future Go release renames the fields.
func fileID(fi os.FileInfo) uint64 {
	v := reflect.Indirect(reflect.ValueOf(fi))
	if v.Kind() != reflect.Struct {
		return 0
	}
	hi, lo := v.FieldByName("idxhi"), v.FieldByName("idxlo")
	if !hi.IsValid() || !lo.IsValid() || !hi.CanUint() || !lo.CanUint() {
		return 0
	}
	return hi.Uint()<<32 | lo.Uint()
}

// permissions maps the read-only attribute. Windows has no execute bit, so
// everything is executable; otherwise scripts in the share could not be run.
func permissions(fi os.FileInfo) p9.FileMode {
	if !fi.IsDir() && fi.Mode()&0o200 == 0 {
		return 0o555
	}
	return 0o755
}

func accessTime(fi os.FileInfo) time.Time {
	if d, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok {
		return time.Unix(0, d.LastAccessTime.Nanoseconds())
	}
	return fi.ModTime()
}

func diskSpace(root *os.Root) (total, free, avail uint64, err error) {
	p, err := windows.UTF16PtrFromString(root.Name())
	if err != nil {
		return 0, 0, 0, err
	}
	err = windows.GetDiskFreeSpaceEx(p, &avail, &total, &free)
	return total, free, avail, err
}

func syncFile(f *os.File) error {
	// FlushFileBuffers needs write access. Handles without it, including all
	// directories, have nothing of ours to flush.
	if err := f.Sync(); err != nil && !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_INVALID_HANDLE) {
		return toErrno(err)
	}
	return nil
}

func toErrno(err error) error {
	if err == nil {
		return nil
	}
	for _, m := range []struct {
		win syscall.Errno
		lin linux.Errno
	}{
		{windows.ERROR_SHARING_VIOLATION, linux.EBUSY},
		{windows.ERROR_LOCK_VIOLATION, linux.EBUSY},
		{windows.ERROR_DIR_NOT_EMPTY, linux.ENOTEMPTY},
		{windows.ERROR_DISK_FULL, linux.ENOSPC},
		{windows.ERROR_HANDLE_DISK_FULL, linux.ENOSPC},
		{windows.ERROR_INVALID_NAME, linux.EINVAL},
		{windows.ERROR_DIRECTORY, linux.ENOTDIR},
		{windows.ERROR_WRITE_PROTECT, linux.EROFS},
		{windows.ERROR_NOT_SAME_DEVICE, linux.EXDEV},
		{windows.ERROR_FILENAME_EXCED_RANGE, linux.ENAMETOOLONG},
		// Creating symlinks needs Developer Mode or an elevated helper.
		{windows.ERROR_PRIVILEGE_NOT_HELD, linux.EPERM},
	} {
		if errors.Is(err, m.win) {
			return m.lin
		}
	}
	return linux.ExtractErrno(err)
}
