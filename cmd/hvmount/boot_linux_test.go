// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/hybridmachine/linux-hyperv-tools/internal/wire"
)

func TestUnitName(t *testing.T) {
	escape, _ := exec.LookPath("systemd-escape")
	for target, want := range map[string]string{
		"/mnt/src":          "hvmount-mnt-src.service",
		"/mnt/my-src":       `hvmount-mnt-my\x2dsrc.service`,
		"/mnt/my src":       `hvmount-mnt-my\x20src.service`,
		"/.hidden/a.b":      `hvmount-\x2ehidden-a.b.service`,
		"/home/é/100%":      `hvmount-home-\xc3\xa9-100\x25.service`,
		`/mnt/back\slash`:   `hvmount-mnt-back\x5cslash.service`,
		"/mnt/under_sco:re": "hvmount-mnt-under_sco:re.service",
	} {
		if got := unitName(target); got != want {
			t.Errorf("%s: got %s, want %s", target, got, want)
		}
		if escape == "" {
			continue
		}
		out, err := exec.Command(escape, "--path", target).Output()
		if got := "hvmount-" + strings.TrimSpace(string(out)) + ".service"; err != nil || got != want {
			t.Errorf("%s: systemd-escape gives %s (%v), want %s", target, got, err, want)
		}
	}
}

func TestUnitFile(t *testing.T) {
	o := options{cid: unix.VMADDR_CID_HOST, port: wire.DefaultPort, uid: 1000, gid: 1001, driver: driverAuto, cache: defaultCache}
	got := unitFile("/usr/local/bin/hvmount", "/mnt/src", o)
	if want := `ExecStart="/usr/local/bin/hvmount" "--service" "--uid" "1000" "--gid" "1001" "--" "/mnt/src"` + "\n"; !strings.Contains(got, want) {
		t.Errorf("got\n%s\nwant it to contain\n%s", got, want)
	}
	if !strings.HasPrefix(got, unitMarker) {
		t.Error("the file does not start with the marker that --no-boot looks for")
	}

	o.port, o.readOnly, o.driver = 5000, true, driverFUSE
	got = unitFile("/opt/100%/hvmount", `/mnt/a "b" $HOME 100% \x`, o)
	want := `"--port" "5000" "--driver" "fuse" "--read-only" "--" "/mnt/a \"b\" $$HOME 100%% \\x"` + "\n"
	if !strings.Contains(got, want) || !strings.Contains(got, `ExecStart="/opt/100%%/hvmount" `) {
		t.Errorf("got\n%s\nwant it to contain\n%s", got, want)
	}
}

func TestRootOnly(t *testing.T) {
	for _, c := range []struct {
		uid, gid, mode uint32
		want           bool
	}{
		{0, 0, 0o755, true},
		{0, 0, 0o775, true},
		{0, 4242, 0o755, true},
		{0, 4242, 0o775, false},
		{0, 0, 0o757, false},
		{1000, 1000, 0o755, false},
	} {
		if got := rootOnly(c.uid, c.gid, c.mode); got != c.want {
			t.Errorf("uid %d, gid %d, mode %o: got %v", c.uid, c.gid, c.mode, got)
		}
	}
}

func TestParseMountinfo(t *testing.T) {
	const info = `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
90 22 0:50 / /mnt/my\040src rw,nosuid,nodev shared:5 master:2 - 9p hvshare:my\040src rw,trans=fd
91 22 0:51 / /mnt/b rw - fuse.hvshare hvshare:b rw,user_id=0
92 22 0:52 / /mnt/c rw - 9p other rw
short line
`
	got, err := parseMountinfo(strings.NewReader(info + strings.Repeat("x", 200_000) + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []mountEntry{
		{"22", "/", "ext4", "/dev/sda1"},
		{"90", "/mnt/my src", "9p", "hvshare:my src"},
		{"91", "/mnt/b", "fuse.hvshare", "hvshare:b"},
		{"92", "/mnt/c", "9p", "other"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d mounts, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %+v, want %+v", got[i], want[i])
		}
	}
	for i, ours := range []bool{false, true, true, false} {
		if got[i].ours() != ours {
			t.Errorf("%s: ours is %v", got[i].target, !ours)
		}
	}
}
