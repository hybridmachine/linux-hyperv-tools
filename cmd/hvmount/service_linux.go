// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// Delays between attempts to reach the host.
const (
	retryMin = time.Second
	retryMax = 15 * time.Second
)

// Why waiting ended.
type event int

const (
	eventTimeout   event = iota
	eventStop            // systemd or Ctrl+C asked to stop.
	eventLost            // The connection to the host broke.
	eventUnmounted       // Someone ran umount.
)

// liveMount is a mount that serve looks after.
type liveMount struct {
	entry mountEntry
	// watch is a second reference to the socket, used to notice a hangup.
	watch int
	// gone is set once unmount has succeeded.
	gone bool
}

// serve keeps the folder mounted until it is told to stop or the folder is
// unmounted by hand. It waits for the host as long as it takes.
func serve(o options) error {
	target, err := filepath.Abs(o.target)
	if err != nil {
		return err
	}
	// A previous instance that was killed may have left its mount behind.
	if err := clearOld(target); err != nil {
		return err
	}
	if target, err = mountpoint(target); err != nil {
		return err
	}
	driver, err := chooseDriver(o.driver)
	if err != nil {
		return err
	}
	stop, err := stopPipe()
	if err != nil {
		return err
	}

	var (
		current *liveMount
		delay   = retryMin
		lastErr string
	)
	for first := true; ; first = false {
		if !first {
			// Also after a lost connection, so that a host that hangs up
			// straight away cannot make this spin.
			switch wait(stop, current, false, delay) {
			case eventStop:
				return current.unmount()
			case eventUnmounted:
				fmt.Fprintln(os.Stderr, "Unmounted by hand; stopping")
				return nil
			}
			delay = min(2*delay, retryMax)
		}
		next, what, err := remount(o, driver, target, current)
		if err != nil {
			if current != nil && current.gone {
				// Unmounted by remount, not by hand.
				current = nil
			}
			if msg := err.Error(); msg != lastErr {
				fmt.Fprintf(os.Stderr, "Waiting for the host: %s\n", msg)
				lastErr = msg
			}
			// Reporting ready here keeps a missing host from holding up boot.
			notify("READY=1\nSTATUS=Waiting for the host")
			continue
		}
		current, delay, lastErr = next, retryMin, ""
		fmt.Fprintln(os.Stderr, "Mounted", what)
		notify("READY=1\nSTATUS=Mounted " + what)
		switch wait(stop, current, true, -1) {
		case eventStop:
			return current.unmount()
		case eventUnmounted:
			fmt.Fprintln(os.Stderr, "Unmounted by hand; stopping")
			return nil
		}
		fmt.Fprintln(os.Stderr, "Lost the connection to the host")
		notify("STATUS=Lost the connection to the host")
	}
}

// remount connects and puts a new mount in place of old, which may be nil. As
// long as the host cannot be reached, old stays and gives errors. Programs
// would otherwise find an empty local folder there and might write to it.
func remount(o options, driver, target string, old *liveMount) (*liveMount, string, error) {
	fd, share, err := connect(o)
	if err != nil {
		return nil, "", err
	}
	defer unix.Close(fd)
	watch, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, "", err
	}
	if err = old.unmount(); err == nil {
		if driver == driverFUSE {
			var conn int
			if conn, err = unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0); err == nil {
				_, err = mountFUSE(conn, target, source(share), share.ReadOnly)
			}
		} else {
			err = mount9P(fd, target, share, o.cache)
		}
	}
	if err != nil {
		unix.Close(watch)
		return nil, "", err
	}
	on, err := mountsOn(target)
	if err != nil || len(on) == 0 {
		unix.Close(watch)
		return nil, "", errors.Join(errors.New("the mount disappeared straight away"), err)
	}
	return &liveMount{entry: on[len(on)-1], watch: watch}, describe(share, target, driver), nil
}

func (m *liveMount) mounted() (bool, error) {
	on, err := mountsOn(m.entry.target)
	if err != nil {
		return false, err
	}
	for _, e := range on {
		if e == m.entry {
			return true, nil
		}
	}
	return false, nil
}

// unmount removes the mount if it is still there. m may be nil.
func (m *liveMount) unmount() error {
	if m == nil || m.gone {
		return nil
	}
	ok, err := m.mounted()
	if err != nil {
		return err
	}
	if ok {
		if err := detach(m.entry.target); err != nil {
			return err
		}
	}
	unix.Close(m.watch)
	m.gone = true
	return nil
}

// detach unmounts dir, even while programs are using it. Those get errors from
// then on, and everything else sees the folder without the mount.
func detach(dir string) error {
	err := unix.Unmount(dir, 0)
	if err == unix.EBUSY {
		err = unix.Unmount(dir, unix.MNT_DETACH)
	}
	if err != nil {
		return fmt.Errorf("unmounting %s: %w", dir, err)
	}
	return nil
}

// clearOld removes mounts that hvmount made on dir earlier.
func clearOld(dir string) error {
	on, err := mountsOn(dir)
	if err != nil {
		return err
	}
	for i := len(on) - 1; i >= 0 && on[i].ours(); i-- {
		if err := detach(dir); err != nil {
			return err
		}
	}
	return nil
}

// stopPipe returns a file that becomes readable, and stays so, once the process
// is asked to stop.
func stopPipe() (int, error) {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		return -1, err
	}
	c := make(chan os.Signal, 1)
	signal.Notify(c, unix.SIGTERM, unix.SIGINT)
	go func() {
		<-c
		unix.Close(p[1])
	}()
	return p[0], nil
}

// wait blocks until something happens to m or timeout passes; a negative timeout
// means never. m may be nil. A lost connection only counts if watchConn is set.
func wait(stop int, m *liveMount, watchConn bool, timeout time.Duration) event {
	fds := []unix.PollFd{{Fd: int32(stop), Events: unix.POLLIN}}
	if m != nil {
		// The kernel flags mountinfo with POLLPRI whenever mounts change, but
		// only once per open file. os.Open must not be used here: it also hands
		// the file to Go's own event loop, which can get there first.
		if fd, err := unix.Open(mountinfoPath, unix.O_RDONLY|unix.O_CLOEXEC, 0); err == nil {
			defer unix.Close(fd)
			fds = append(fds, unix.PollFd{Fd: int32(fd), Events: unix.POLLPRI})
		}
		if watchConn {
			fds = append(fds, unix.PollFd{Fd: int32(m.watch), Events: unix.POLLRDHUP})
		}
	}
	deadline := time.Now().Add(timeout)
	for {
		// Checked first: the change may have come before mountinfo was opened.
		if m != nil {
			if ok, err := m.mounted(); err == nil && !ok {
				return eventUnmounted
			}
		}
		ms := -1
		if timeout >= 0 {
			ms = int(max(0, time.Until(deadline)).Milliseconds())
		}
		n, err := unix.Poll(fds, ms)
		if err != nil && err != unix.EINTR {
			// Not expected. Pause so that the caller cannot spin.
			time.Sleep(retryMin)
			return eventTimeout
		}
		switch {
		case err == unix.EINTR:
		case n == 0:
			return eventTimeout
		case fds[0].Revents != 0:
			return eventStop
		case watchConn && fds[len(fds)-1].Revents != 0:
			return eventLost
		}
	}
}

// notify tells systemd about the state of the service, if it runs under systemd.
func notify(state string) {
	name := os.Getenv("NOTIFY_SOCKET")
	if name == "" {
		return
	}
	// Go understands the "@" prefix that marks an abstract socket.
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: name, Net: "unixgram"})
	if err != nil {
		return
	}
	defer c.Close()
	c.Write([]byte(state))
}
