// Command hvmount runs in a Linux guest and mounts the folder that hvshare
// offers on the Hyper-V host.
//
// It is a static binary that talks to the kernel directly, so it does not
// depend on any distribution package.
package main

import (
	"bufio"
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

  sudo hvmount [options] MOUNTPOINT
  sudo umount MOUNTPOINT

Options:
`

type options struct {
	cid, port uint
	uid, gid  uint
	readOnly  bool
	cache     string
	target    string
}

func main() {
	var o options
	flag.UintVar(&o.port, "port", wire.DefaultPort, "vsock port; must match hvshare --port")
	flag.UintVar(&o.cid, "cid", unix.VMADDR_CID_HOST, "vsock address of the host; only useful for testing")
	flag.UintVar(&o.uid, "uid", envID("SUDO_UID"), "user ID that owns the files in the guest")
	flag.UintVar(&o.gid, "gid", envID("SUDO_GID"), "group ID that owns the files in the guest")
	flag.BoolVar(&o.readOnly, "read-only", false, "mount read-only even if the host allows writing")
	// "none" would break shared writable memory maps, which linkers and
	// databases use. "mmap" supports them and still shows host edits.
	flag.StringVar(&o.cache, "cache", "mmap", "kernel 9P cache mode")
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
	if err := run(o); err != nil {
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

func run(o options) error {
	if os.Geteuid() != 0 {
		return errors.New("mounting needs root; run it with sudo")
	}
	if strings.ContainsRune(o.cache, ',') {
		return errors.New("invalid --cache value")
	}
	target, err := mountpoint(o.target)
	if err != nil {
		return err
	}
	if err := prepareKernel(); err != nil {
		return err
	}
	fd, err := dial(uint32(o.cid), uint32(o.port))
	if err != nil {
		return err
	}
	// The mount keeps its own reference to the socket.
	defer unix.Close(fd)
	share, err := handshake(fd, o)
	if err != nil {
		return err
	}

	flags := uintptr(unix.MS_NOSUID | unix.MS_NODEV)
	mode := "read-write"
	if share.ReadOnly || o.readOnly {
		flags |= unix.MS_RDONLY
		mode = "read-only"
	}
	data := fmt.Sprintf("trans=fd,rfdno=%d,wfdno=%d,version=9p2000.L,msize=262144,access=any,cache=%s", fd, fd, o.cache)
	if err := unix.Mount("hvshare:"+share.Name, target, "9p", flags, data); err != nil {
		return fmt.Errorf("the kernel refused the mount: %w (see dmesg for details)", err)
	}
	fmt.Printf("Mounted %s on %s (%s)\n", share.Name, target, mode)
	return nil
}

func mountpoint(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if abs, err = filepath.EvalSymlinks(abs); err != nil {
		return "", err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory", abs)
	}
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return "", err
	}
	defer f.Close()
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for sc := bufio.NewScanner(f); sc.Scan(); {
		if fields := strings.Fields(sc.Text()); len(fields) > 4 && unescape.Replace(fields[4]) == abs {
			return "", fmt.Errorf("%s already has something mounted on it", abs)
		}
	}
	return abs, nil
}

// prepareKernel loads the drivers this needs and explains what is missing.
func prepareKernel() error {
	// Failures are ignored: drivers may be built in, and the check below and
	// the connection attempt report what is really unavailable.
	for _, m := range []string{"hv_sock", "9p", "9pnet_fd"} {
		exec.Command("modprobe", "-q", m).Run()
	}
	list, err := os.ReadFile("/proc/filesystems")
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(list)) {
		if f := strings.Fields(line); len(f) > 0 && f[len(f)-1] == "9p" {
			return nil
		}
	}
	return errors.New("this kernel has no 9P file system support, which hvmount needs for now.\n" +
		"Red Hat Enterprise Linux and its rebuilds (Rocky, AlmaLinux, CentOS Stream) leave it out")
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
