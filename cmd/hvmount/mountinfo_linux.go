// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
)

const mountinfoPath = "/proc/self/mountinfo"

// mountEntry is one line of /proc/self/mountinfo.
type mountEntry struct{ id, target, fstype, source string }

// ours reports whether hvmount made this mount.
func (m mountEntry) ours() bool {
	return (m.fstype == "9p" || m.fstype == "fuse.hvshare") && strings.HasPrefix(m.source, "hvshare:")
}

func parseMountinfo(r io.Reader) ([]mountEntry, error) {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	var list []mountEntry
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20) // Overlay mounts can have very long option lists.
	for sc.Scan() {
		// 36 35 98:0 /root /target rw,noatime shared:1 - fstype source options
		left, right, ok := strings.Cut(sc.Text(), " - ")
		l, r := strings.Fields(left), strings.Fields(right)
		if !ok || len(l) < 5 || len(r) < 2 {
			continue
		}
		list = append(list, mountEntry{
			id: l[0], target: unescape.Replace(l[4]), fstype: r[0], source: unescape.Replace(r[1]),
		})
	}
	return list, sc.Err()
}

// mountsOn returns what is mounted on dir. The last entry is on top.
func mountsOn(dir string) ([]mountEntry, error) {
	f, err := os.Open(mountinfoPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	all, err := parseMountinfo(f)
	if err != nil {
		return nil, err
	}
	var on []mountEntry
	for _, m := range all {
		if m.target == dir {
			on = append(on, m)
		}
	}
	return on, nil
}

// checkFree reports an error if something is already mounted on dir.
func checkFree(dir string) error {
	on, err := mountsOn(dir)
	if err != nil {
		return err
	}
	if len(on) > 0 {
		return fmt.Errorf("%s already has something mounted on it; to replace it, first run: umount %s", dir, dir)
	}
	return nil
}
