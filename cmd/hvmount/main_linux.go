// SPDX-License-Identifier: GPL-3.0-or-later

// Command hvmount runs in a Linux guest and mounts the folder that hvshare
// offers on the Hyper-V host.
//
// It is a static binary that talks to the kernel directly, so it does not
// depend on any distribution package.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hybridmachine/linux-hyperv-tools/internal/wire"
)

const usage = `Mount the folder shared by hvshare on the Hyper-V host.

  sudo hvmount [options] MOUNTPOINT          mount until the next restart
  sudo umount MOUNTPOINT

  sudo hvmount --boot [options] MOUNTPOINT   mount now and at every boot
  sudo hvmount --no-boot MOUNTPOINT          unmount and stop doing that

Options:
`

type options struct {
	cid, port uint
	uid, gid  uint
	readOnly  bool
	driver    string
	cache     string
	target    string
}

// Ways to mount. 9P runs entirely in the kernel. FUSE needs a background
// process but works on kernels without 9P, such as Red Hat's.
const (
	driverAuto = "auto"
	driver9P   = "9p"
	driverFUSE = "fuse"
)

// defaultCache is the 9P cache mode. "none" would break shared writable memory
// maps, which linkers and databases use. "mmap" supports them and still shows
// host edits.
const defaultCache = "mmap"

func main() {
	if config := os.Getenv(daemonEnv); config != "" {
		daemon(config)
		return
	}
	var o options
	flag.UintVar(&o.port, "port", wire.DefaultPort, "vsock port; must match hvshare --port")
	flag.UintVar(&o.cid, "cid", unix.VMADDR_CID_HOST, "vsock address of the host; only useful for testing")
	flag.UintVar(&o.uid, "uid", envID("SUDO_UID"), "user ID that owns the files in the guest")
	flag.UintVar(&o.gid, "gid", envID("SUDO_GID"), "group ID that owns the files in the guest")
	flag.BoolVar(&o.readOnly, "read-only", false, "mount read-only even if the host allows writing")
	flag.StringVar(&o.cache, "cache", defaultCache, "kernel 9P cache mode; not used by the fuse driver")
	flag.StringVar(&o.driver, "driver", driverAuto, "9p, fuse, or auto to use 9p if the kernel has it and fuse if not")
	boot := flag.Bool("boot", false, "mount now and at every boot, and reconnect if the host goes away")
	noBoot := flag.Bool("no-boot", false, "undo --boot")
	service := flag.Bool("service", false, "stay in the foreground and keep the folder mounted; --boot sets this up")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, usage)
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	o.target = flag.Arg(0)
	action := mountOnce
	switch {
	case *boot && !*noBoot && !*service:
		action = enableBoot
	case *noBoot && !*boot && !*service:
		action = disableBoot
	case *service && !*boot && !*noBoot:
		action = serve
	case *boot || *noBoot || *service:
		fmt.Fprintln(os.Stderr, "hvmount: --boot, --no-boot and --service cannot be combined")
		os.Exit(2)
	}
	if err := run(action, o); err != nil {
		fmt.Fprintln(os.Stderr, "hvmount:", err)
		os.Exit(1)
	}
}

// envID returns the numeric ID sudo recorded for the calling user, or 0.
func envID(name string) uint {
	id, err := strconv.ParseUint(os.Getenv(name), 10, 32)
	if err != nil {
		return 0
	}
	return uint(id)
}

func run(action func(options) error, o options) error {
	if os.Geteuid() != 0 {
		return errors.New("mounting needs root; run it with sudo")
	}
	if strings.ContainsRune(o.cache, ',') {
		return errors.New("invalid --cache value")
	}
	return action(o)
}

// mountOnce mounts the folder and returns.
func mountOnce(o options) error {
	target, err := mountpoint(o.target)
	if err != nil {
		return err
	}
	driver, err := chooseDriver(o.driver)
	if err != nil {
		return err
	}
	fd, share, err := connect(o)
	if err != nil {
		return err
	}
	// The mount keeps its own reference to the socket.
	defer unix.Close(fd)
	if driver == driverFUSE {
		err = startDaemon(fd, target, share)
	} else {
		err = mount9P(fd, target, share, o.cache)
	}
	if err != nil {
		return err
	}
	fmt.Println("Mounted", describe(share, target, driver))
	return nil
}

func describe(share wire.Welcome, target, driver string) string {
	mode := "read-write"
	if share.ReadOnly {
		mode = "read-only"
	}
	return fmt.Sprintf("%s on %s (%s, %s)", share.Name, target, mode, driver)
}

// connect reaches the host and agrees on what will be mounted.
func connect(o options) (int, wire.Welcome, error) {
	fd, err := dial(uint32(o.cid), uint32(o.port))
	if err != nil {
		return -1, wire.Welcome{}, err
	}
	share, err := handshake(fd, o)
	if err != nil {
		unix.Close(fd)
		return -1, share, err
	}
	share.ReadOnly = share.ReadOnly || o.readOnly
	return fd, share, nil
}

func mount9P(fd int, target string, share wire.Welcome, cache string) error {
	flags := uintptr(unix.MS_NOSUID | unix.MS_NODEV)
	if share.ReadOnly {
		flags |= unix.MS_RDONLY
	}
	data := fmt.Sprintf("trans=fd,rfdno=%d,wfdno=%d,version=9p2000.L,msize=262144,access=any,cache=%s", fd, fd, cache)
	if err := unix.Mount(source(share), target, "9p", flags, data); err != nil {
		return fmt.Errorf("the kernel refused the mount: %w (see dmesg for details, or try --driver fuse)", err)
	}
	return nil
}

// source is the device name shown by mount(8) and df(1).
func source(share wire.Welcome) string { return "hvshare:" + share.Name }

func mountpoint(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	// Checked before touching the folder: if hvshare stopped while it was
	// mounted there, any access fails with a puzzling I/O error.
	if err := checkFree(abs); err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if err := checkFree(real); err != nil {
		return "", err
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory", real)
	}
	return real, nil
}

// chooseDriver loads the kernel modules it needs and picks a way to mount.
func chooseDriver(want string) (string, error) {
	// Failures are ignored: modules may be built in, and what is really
	// unavailable shows up in the checks below or when connecting.
	load := func(modules ...string) {
		for _, m := range modules {
			exec.Command("modprobe", "-q", m).Run()
		}
	}
	load("hv_sock")
	switch want {
	case driverAuto, driver9P:
		load("9p", "9pnet_fd")
		ok, err := hasFilesystem("9p")
		if err != nil {
			return "", err
		}
		if ok {
			return driver9P, nil
		}
		if want == driver9P {
			return "", errors.New("this kernel has no 9P file system support; use --driver fuse")
		}
	case driverFUSE:
	default:
		return "", fmt.Errorf("unknown driver %q; choose auto, 9p or fuse", want)
	}
	load("fuse")
	if _, err := os.Stat("/dev/fuse"); err != nil {
		return "", errors.New("this kernel has neither 9P nor FUSE support, and hvmount needs one of them")
	}
	return driverFUSE, nil
}

func hasFilesystem(name string) (bool, error) {
	list, err := os.ReadFile("/proc/filesystems")
	if err != nil {
		return false, err
	}
	for line := range strings.Lines(string(list)) {
		if f := strings.Fields(line); len(f) > 0 && f[len(f)-1] == name {
			return true, nil
		}
	}
	return false, nil
}

func dial(cid, port uint32) (int, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("this kernel has no Hyper-V socket support: %w", err)
	}
	// Bounds the handshake. The kernel's 9P client does not use these.
	tv := unix.NsecToTimeval(int64(10 * time.Second))
	err = errors.Join(
		unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv),
		unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &tv),
	)
	if err == nil {
		if err = unix.Connect(fd, &unix.SockaddrVM{CID: cid, Port: port}); err != nil {
			err = fmt.Errorf("cannot reach hvshare on the host: %w\n"+
				"Check that \"hvshare serve\" is running for this virtual machine, and that \"hvshare register\" was run\n"+
				"before this virtual machine was started", err)
		}
	}
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

type sock int

func (s sock) Read(p []byte) (int, error) {
	for {
		n, err := unix.Read(int(s), p)
		if err == unix.EINTR {
			continue
		}
		if err == nil && n == 0 {
			return 0, errors.New("the host closed the connection; is the folder shared with this virtual machine?")
		}
		return max(n, 0), err
	}
}

func (s sock) Write(p []byte) (int, error) {
	done := 0
	for done < len(p) {
		n, err := unix.Write(int(s), p[done:])
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return done, err
		}
		done += n
	}
	return done, nil
}

func handshake(fd int, o options) (wire.Welcome, error) {
	var w wire.Welcome
	if err := wire.Write(sock(fd), wire.Hello{Service: wire.ServiceFolder, UID: uint32(o.uid), GID: uint32(o.gid)}); err != nil {
		return w, fmt.Errorf("talking to the host: %w", err)
	}
	if err := wire.Read(sock(fd), &w); err != nil {
		return w, fmt.Errorf("talking to the host: %w", err)
	}
	if w.Error != "" {
		return w, fmt.Errorf("the host refused: %s", w.Error)
	}
	return w, nil
}
