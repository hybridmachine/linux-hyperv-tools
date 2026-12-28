// SPDX-License-Identifier: GPL-3.0-or-later

// Command fsprobe exercises file operations that shell tools cannot, inside the
// directory given as its argument.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: fsprobe lock|mmap|deleted|append DIR")
		os.Exit(2)
	}
	tests := map[string]func(string) error{"lock": lock, "mmap": mmap, "deleted": deleted, "append": appendMode}
	test, ok := tests[os.Args[1]]
	if !ok {
		fmt.Fprintln(os.Stderr, "unknown probe")
		os.Exit(2)
	}
	path := filepath.Join(os.Args[2], "probe")
	err := test(path)
	os.Remove(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// lock checks that flock(2) works and excludes other holders in the guest.
func lock(path string) error {
	a, err := os.Create(path)
	if err != nil {
		return err
	}
	defer a.Close()
	b, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer b.Close()
	if err := unix.Flock(int(a.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("first lock: %w", err)
	}
	if err := unix.Flock(int(b.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
		return fmt.Errorf("second lock: got %v, want EWOULDBLOCK", err)
	}
	if err := unix.Flock(int(a.Fd()), unix.LOCK_UN); err != nil {
		return err
	}
	return unix.Flock(int(b.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}

// mmap checks shared writable mappings, which linkers and databases use.
func mmap(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	const size = 3 * 4096
	if err := f.Truncate(size); err != nil {
		return err
	}
	m, err := unix.Mmap(int(f.Fd()), 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return fmt.Errorf("mmap: %w", err)
	}
	copy(m[5000:], "mapped")
	if err := errors.Join(unix.Msync(m, unix.MS_SYNC), unix.Munmap(m)); err != nil {
		return err
	}
	got, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(got) != size || !bytes.Equal(got[5000:5006], []byte("mapped")) {
		return errors.New("mapped write was lost")
	}
	return nil
}

// deleted checks that a file stays usable after it is removed while open.
func deleted(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := os.Remove(path); err != nil {
		return err
	}
	if _, err := f.WriteString("still here"); err != nil {
		return err
	}
	buf := make([]byte, 10)
	if _, err := f.ReadAt(buf, 0); err != nil || string(buf) != "still here" {
		return fmt.Errorf("read %q, %v", buf, err)
	}
	return nil
}

func appendMode(path string) error {
	if err := os.WriteFile(path, []byte("a"), 0o644); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	for _, s := range []string{"b", "c"} {
		if _, err := f.WriteString(s); err != nil {
			return err
		}
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "abc" {
		return fmt.Errorf("read %q, %v", got, err)
	}
	return nil
}
