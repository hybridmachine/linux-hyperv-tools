// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode"

	"golang.org/x/sys/unix"

	"github.com/hybridmachine/linux-hyperv-tools/internal/wire"
)

const (
	unitDir    = "/etc/systemd/system"
	unitMarker = "# Written by hvmount --boot."
)

// enableBoot sets up a systemd service that mounts the folder now and at boot.
func enableBoot(o options) error {
	if err := needSystemd(); err != nil {
		return err
	}
	exe, err := trustedExecutable()
	if err != nil {
		return err
	}
	target, err := filepath.Abs(o.target)
	if err != nil {
		return err
	}
	if strings.ContainsFunc(target, unicode.IsControl) {
		return errors.New("the mount point contains control characters")
	}
	// Report an unusable kernel here rather than in the service's log.
	if _, err := chooseDriver(o.driver); err != nil {
		return err
	}
	unit := unitName(target)
	exists, err := ownUnit(unit)
	if err != nil {
		return err
	}
	if exists {
		// Running --boot again changes the options.
		if err := systemctl("stop", unit); err != nil {
			return err
		}
	}
	resolved, err := mountpoint(target)
	if err != nil {
		return err
	}
	if resolved != target {
		return fmt.Errorf("%s is a link; use the real folder instead: %s", target, resolved)
	}
	if err := writeUnit(unit, unitFile(exe, target, o)); err != nil {
		return err
	}
	if err := errors.Join(systemctl("daemon-reload"), systemctl("enable", "--quiet", unit), systemctl("restart", unit)); err != nil {
		return err
	}
	on, err := mountsOn(target)
	if err != nil {
		return err
	}
	if len(on) > 0 && on[len(on)-1].ours() {
		fmt.Printf("Mounted %s on %s, now and at every boot\n", strings.TrimPrefix(on[len(on)-1].source, "hvshare:"), target)
		return nil
	}
	fmt.Printf("%s will be mounted at every boot, but the host cannot be reached yet.\n"+
		"It will be mounted as soon as hvshare is running. To see what it is waiting for:\n"+
		"  systemctl status '%s'\n", target, unit)
	return nil
}

// disableBoot undoes enableBoot.
func disableBoot(o options) error {
	if err := needSystemd(); err != nil {
		return err
	}
	target, err := filepath.Abs(o.target)
	if err != nil {
		return err
	}
	unit := unitName(target)
	exists, err := ownUnit(unit)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%s is not set up to be mounted at boot", target)
	}
	if err := systemctl("disable", "--quiet", "--now", unit); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(unitDir, unit)); err != nil {
		return err
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	fmt.Printf("%s is no longer mounted at boot\n", target)
	return nil
}

func needSystemd() error {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return errors.New("mounting at boot needs systemd, which is not running here.\n" +
			"With another init system, have it run at startup: hvmount --service MOUNTPOINT")
	}
	return nil
}

func systemctl(args ...string) error {
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// trustedExecutable returns the path of this program, provided that only root
// can change it. The service runs it as root at every boot, so anyone who can
// replace the file would become root.
func trustedExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", err
	}
	for p := exe; ; p = filepath.Dir(p) {
		fi, err := os.Lstat(p)
		if err != nil {
			return "", err
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || !rootOnly(st.Uid, st.Gid, st.Mode) {
			return "", fmt.Errorf("%s can be changed by ordinary users, so it is not safe to run at boot.\n"+
				"Install hvmount first, then run the installed copy:\n"+
				"  sudo install '%s' /usr/local/bin/hvmount\n"+
				"  sudo /usr/local/bin/hvmount --boot ...", p, exe)
		}
		if p == "/" {
			return exe, nil
		}
	}
}

// rootOnly reports whether only root can change a file with these attributes.
func rootOnly(uid, gid, mode uint32) bool {
	if uid != 0 || mode&unix.S_IWOTH != 0 {
		return false
	}
	if gid == 0 || mode&unix.S_IWGRP == 0 {
		return true
	}
	// Older Debian releases give /usr/local to the "staff" group, whose
	// members they trust like root.
	g, err := user.LookupGroupId(strconv.FormatUint(uint64(gid), 10))
	return err == nil && g.Name == "staff"
}

// unitName derives the service name from the mount point the way
// systemd-escape --path does.
func unitName(target string) string {
	var b strings.Builder
	b.WriteString("hvmount-")
	for i, c := range []byte(strings.Trim(target, "/")) {
		switch {
		case c == '/':
			b.WriteByte('-')
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == ':', c == '_', c == '.' && i > 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, `\x%02x`, c)
		}
	}
	return b.String() + ".service"
}

// ownUnit reports whether the unit exists. It is an error if it exists but was
// not written by hvmount.
func ownUnit(unit string) (bool, error) {
	content, err := os.ReadFile(filepath.Join(unitDir, unit))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !strings.HasPrefix(string(content), unitMarker) {
		return false, fmt.Errorf("%s was not written by hvmount; leaving it alone", filepath.Join(unitDir, unit))
	}
	return true, nil
}

func writeUnit(unit, content string) error {
	path := filepath.Join(unitDir, unit)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// quote makes one systemd word out of s.
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace(s) + `"`
}

func unitFile(exe, target string, o options) string {
	args := []string{exe, "--service", "--uid", strconv.FormatUint(uint64(o.uid), 10), "--gid", strconv.FormatUint(uint64(o.gid), 10)}
	add := func(name, value, normal string) {
		if value != normal {
			args = append(args, name, value)
		}
	}
	add("--port", strconv.FormatUint(uint64(o.port), 10), strconv.Itoa(wire.DefaultPort))
	add("--cid", strconv.FormatUint(uint64(o.cid), 10), strconv.Itoa(unix.VMADDR_CID_HOST))
	add("--driver", o.driver, driverAuto)
	add("--cache", o.cache, defaultCache)
	if o.readOnly {
		args = append(args, "--read-only")
	}
	args = append(args, "--", target)
	for i, a := range args {
		args[i] = quote(a)
		if i > 0 {
			// Variables are expanded in arguments but not in the program path.
			args[i] = strings.ReplaceAll(args[i], "$", "$$")
		}
	}
	return unitMarker + ` To remove it, run hvmount --no-boot.
[Unit]
Description=Hyper-V shared folder on ` + strings.ReplaceAll(target, "%", "%%") + `
RequiresMountsFor=` + quote(filepath.Dir(target)) + `
# Mounted before users log in, and unmounted after they are logged out.
Before=remote-fs.target

[Service]
Type=notify
ExecStart=` + strings.Join(args, " ") + `
Restart=on-failure
RestartSec=10

[Install]
WantedBy=multi-user.target
`
}
