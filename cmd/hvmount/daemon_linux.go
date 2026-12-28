// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/hugelgupf/p9/p9"
	"golang.org/x/sys/unix"

	"github.com/hybridmachine/linux-hyperv-tools/internal/fusefs"
	"github.com/hybridmachine/linux-hyperv-tools/internal/wire"
)

// A FUSE mount only works while a process serves it, so hvmount starts a copy
// of itself in the background. The copy ends when the folder is unmounted.

// daemonEnv marks the background copy and carries its configuration.
const daemonEnv = "HVMOUNT_DAEMON"

// Files the background copy inherits.
const (
	daemonSocketFD = 3
	daemonReadyFD  = 4
)

const daemonReady = "ready"

type daemonConfig struct {
	Target   string
	Source   string
	ReadOnly bool
}

// startDaemon hands the connected socket to a background process and waits
// until the folder is mounted.
func startDaemon(fd int, target string, share wire.Welcome) error {
	config, err := json.Marshal(daemonConfig{Target: target, Source: source(share), ReadOnly: share.ReadOnly})
	if err != nil {
		return err
	}
	dup, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return err
	}
	conn := os.NewFile(uintptr(dup), "host")
	defer conn.Close()
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()

	cmd := exec.Command("/proc/self/exe", target)
	cmd.Args[0] = "hvmount"
	cmd.Env = append(os.Environ(), daemonEnv+"="+string(config))
	cmd.Dir = "/"
	cmd.ExtraFiles = []*os.File{conn, w}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = cmd.Start()
	w.Close()
	if err != nil {
		return fmt.Errorf("starting the background process: %w", err)
	}
	// The pipe closes by itself if the process dies.
	msg, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	switch string(msg) {
	case daemonReady:
		return cmd.Process.Release()
	case "":
		return fmt.Errorf("the background process failed: %v", cmd.Wait())
	default:
		cmd.Wait()
		return errors.New(string(msg))
	}
}

// daemon is the background process.
func daemon(config string) {
	ready := os.NewFile(daemonReadyFD, "ready")
	unix.CloseOnExec(daemonSocketFD)
	unix.CloseOnExec(daemonReadyFD)
	var c daemonConfig
	err := json.Unmarshal([]byte(config), &c)
	var server *fuse.Server
	if err == nil {
		server, err = mountFUSE(daemonSocketFD, c.Target, c.Source, c.ReadOnly)
	}
	if err != nil {
		fmt.Fprint(ready, strings.TrimSpace(err.Error()))
		os.Exit(1)
	}
	fmt.Fprint(ready, daemonReady)
	ready.Close()
	server.Wait()
}

// mountFUSE mounts the folder and serves it from this process. It takes over fd.
func mountFUSE(fd int, target, source string, readOnly bool) (*fuse.Server, error) {
	// Non-blocking lets Go wait for the socket without tying up threads.
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, err
	}
	conn := os.NewFile(uintptr(fd), "host")
	fail := func(what string, err error) (*fuse.Server, error) {
		conn.Close()
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	// 128 KiB is the largest write FUSE sends; leave room for the header.
	client, err := p9.NewClient(conn, p9.WithMessageSize(256<<10))
	if err != nil {
		return fail("talking to the host", err)
	}
	root, err := client.Attach("")
	if err != nil {
		return fail("talking to the host", err)
	}
	server, err := fusefs.Mount(target, root, fusefs.Options{Source: source, ReadOnly: readOnly})
	if err != nil {
		return fail("mounting through FUSE", err)
	}
	go func() {
		server.Wait()
		conn.Close()
	}()
	return server, nil
}
