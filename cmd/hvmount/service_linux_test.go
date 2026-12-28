// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func pipe(t *testing.T) (r, w int) {
	t.Helper()
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	return p[0], p[1]
}

// Repeated, because a missed notification depends on timing.
func TestWaitSeesUnmountByHand(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	stop, stopW := pipe(t)
	defer unix.Close(stop)
	defer unix.Close(stopW)
	dir := t.TempDir()
	missed := 0
	const rounds = 100
	for range rounds {
		if err := unix.Mount("test", dir, "tmpfs", 0, ""); err != nil {
			t.Skip("cannot mount here: ", err)
		}
		on, err := mountsOn(dir)
		if err != nil || len(on) != 1 {
			t.Fatalf("mounts: %v, %v", on, err)
		}
		watch, watchW := pipe(t)
		m := &liveMount{entry: on[0], watch: watch}
		got := make(chan event)
		go func() { got <- wait(stop, m, true, 300*time.Millisecond) }()
		time.Sleep(5 * time.Millisecond)
		if err := unix.Unmount(dir, 0); err != nil {
			t.Fatal(err)
		}
		if e := <-got; e != eventUnmounted {
			missed++
		}
		unix.Close(watch)
		unix.Close(watchW)
	}
	if missed > 0 {
		t.Errorf("missed %d of %d unmounts", missed, rounds)
	}
}

func TestWait(t *testing.T) {
	root, err := mountsOn("/")
	if err != nil || len(root) == 0 {
		t.Fatalf("mounts: %v, %v", root, err)
	}
	stop, stopW := pipe(t)
	watch, watchW := pipe(t)
	defer unix.Close(stop)
	defer unix.Close(watch)
	m := &liveMount{entry: root[len(root)-1], watch: watch}

	if e := wait(stop, nil, false, 10*time.Millisecond); e != eventTimeout {
		t.Errorf("without a mount: got %v, want a timeout", e)
	}
	if e := wait(stop, m, true, 10*time.Millisecond); e != eventTimeout {
		t.Errorf("with nothing happening: got %v, want a timeout", e)
	}
	unix.Close(watchW)
	if e := wait(stop, m, true, -1); e != eventLost {
		t.Errorf("host gone: got %v, want lost", e)
	}
	if e := wait(stop, m, false, 10*time.Millisecond); e != eventTimeout {
		t.Errorf("host still gone while retrying: got %v, want a timeout", e)
	}
	unix.Close(stopW)
	if e := wait(stop, m, true, -1); e != eventStop {
		t.Errorf("asked to stop: got %v, want stop", e)
	}
}
