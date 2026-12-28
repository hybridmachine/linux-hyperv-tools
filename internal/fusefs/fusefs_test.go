// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package fusefs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/hugelgupf/p9/p9"
	"golang.org/x/sys/unix"

	"github.com/hybridmachine/linux-hyperv-tools/internal/sharefs"
)

// dropConn is the host's end of a connection. Once armed, it hangs up on the
// next request instead of answering it.
type dropConn struct {
	net.Conn
	armed atomic.Bool
}

func (c *dropConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.armed.Load() {
		// The server reads the header first. Take in the whole request, so that
		// the client is waiting for the reply rather than still sending.
		if n >= 4 {
			io.CopyN(io.Discard, c.Conn, int64(binary.LittleEndian.Uint32(p))-int64(n))
		}
		c.Conn.Close()
		return 0, io.EOF
	}
	return n, err
}

// attach shares a new folder and connects to it. drop makes the host hang up
// on the next request.
func attach(t *testing.T, readOnly bool) (host string, attached p9.File, drop func()) {
	t.Helper()
	host = t.TempDir()
	root, err := os.OpenRoot(host)
	if err != nil {
		t.Fatal(err)
	}
	c, pipe := net.Pipe()
	s := &dropConn{Conn: pipe}
	done := make(chan struct{})
	go func() {
		defer close(done)
		p9.NewServer(sharefs.New(root, sharefs.Options{ReadOnly: readOnly})).Handle(s, s)
	}()
	t.Cleanup(func() {
		c.Close()
		s.Close()
		<-done
		root.Close()
	})
	client, err := p9.NewClient(c)
	if err != nil {
		t.Fatal(err)
	}
	if attached, err = client.Attach(""); err != nil {
		t.Fatal(err)
	}
	return host, attached, func() { s.armed.Store(true) }
}

// mount is attach followed by a real FUSE mount.
func mount(t *testing.T, readOnly bool) (host, guest string, drop func()) {
	t.Helper()
	if _, err := os.Stat("/dev/fuse"); err != nil || os.Geteuid() != 0 {
		t.Skip("needs root and FUSE")
	}
	host, attached, drop := attach(t, readOnly)
	guest = t.TempDir()
	server, err := Mount(guest, attached, Options{Source: "test", ReadOnly: readOnly})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Unmount(); err != nil {
			t.Errorf("unmount: %v", err)
			syscall.Unmount(guest, syscall.MNT_DETACH)
		}
	})
	return host, guest, drop
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantContent(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Errorf("%s holds %q, %v; want %q", filepath.Base(path), got, err, want)
	}
}

// A dropped connection must never look like the end of the file.
func TestLostConnectionIsNotEndOfFile(t *testing.T) {
	host, attached, drop := attach(t, true)
	must(t, os.WriteFile(filepath.Join(host, "f"), []byte("content"), 0o644))
	_, file, err := attached.Walk([]string{"f"})
	must(t, err)
	_, _, err = file.Open(p9.ReadOnly)
	must(t, err)
	h := &handle{file: file}
	buf := make([]byte, 100)
	if _, errno := h.Read(t.Context(), buf, 0); errno != 0 {
		t.Fatalf("read before the drop: %v", errno)
	}
	drop()
	if _, errno := h.Read(t.Context(), buf, 0); errno != syscall.EIO {
		t.Errorf("connection lost during the read: got %v, want EIO", errno)
	}
	if _, errno := h.Read(t.Context(), buf, 0); errno != syscall.EIO {
		t.Errorf("read after that: got %v, want EIO", errno)
	}
}

func TestMountAfterLostConnection(t *testing.T) {
	host, guest, drop := mount(t, true)
	const size = 8 << 20
	must(t, os.WriteFile(filepath.Join(host, "big"), make([]byte, size), 0o644))
	f, err := os.Open(filepath.Join(guest, "big"))
	must(t, err)
	defer f.Close()
	_, err = io.ReadFull(f, make([]byte, 4096))
	must(t, err)
	drop()
	n, err := io.Copy(io.Discard, f)
	if !errors.Is(err, syscall.EIO) {
		t.Errorf("read %d of %d bytes and got error %v, want EIO", n+4096, size, err)
	}
	if _, err := os.ReadDir(guest); err == nil {
		t.Error("listing still works without a connection")
	}
}

func TestHostChangesAreSeen(t *testing.T) {
	host, guest, _ := mount(t, false)
	h, g := filepath.Join(host, "f"), filepath.Join(guest, "f")
	for _, content := range []string{"one", "two", "longer than before", "x"} {
		must(t, os.WriteFile(h, []byte(content), 0o644))
		wantContent(t, g, content)
	}
	// Saving by rename, as many editors do.
	must(t, os.WriteFile(h+".tmp", []byte("replaced"), 0o644))
	must(t, os.Rename(h+".tmp", h))
	wantContent(t, g, "replaced")

	// A folder that is renamed and then recreated.
	must(t, os.MkdirAll(filepath.Join(host, "d"), 0o755))
	must(t, os.WriteFile(filepath.Join(host, "d", "in"), []byte("old"), 0o644))
	wantContent(t, filepath.Join(guest, "d", "in"), "old")
	must(t, os.Rename(filepath.Join(host, "d"), filepath.Join(host, "moved")))
	must(t, os.Mkdir(filepath.Join(host, "d"), 0o755))
	must(t, os.WriteFile(filepath.Join(host, "d", "in"), []byte("new"), 0o644))
	wantContent(t, filepath.Join(guest, "d", "in"), "new")
	wantContent(t, filepath.Join(guest, "moved", "in"), "old")

	must(t, os.Remove(h))
	if _, err := os.Stat(g); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("deleted file: %v", err)
	}
}

func TestInodeIsStable(t *testing.T) {
	_, guest, _ := mount(t, false)
	path := filepath.Join(guest, "f")
	must(t, os.WriteFile(path, []byte("x"), 0o644))
	a, err := os.Stat(path)
	must(t, err)
	f, err := os.Open(path)
	must(t, err)
	defer f.Close()
	b, err := f.Stat()
	must(t, err)
	if !os.SameFile(a, b) {
		t.Error("path and open file look like different files")
	}
	must(t, os.Rename(path, path+"2"))
	c, err := os.Stat(path + "2")
	must(t, err)
	if !os.SameFile(a, c) {
		t.Error("file changed identity when renamed")
	}
}

func TestNoReplaceRenameIsRefused(t *testing.T) {
	_, guest, _ := mount(t, false)
	a, b := filepath.Join(guest, "a"), filepath.Join(guest, "b")
	must(t, os.WriteFile(a, []byte("a"), 0o644))
	must(t, os.WriteFile(b, []byte("b"), 0o644))
	// Honouring the rename but ignoring the flag would destroy b.
	if err := unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_NOREPLACE); err == nil {
		t.Error("succeeded")
	}
	wantContent(t, b, "b")
}

func TestReadOnlyMount(t *testing.T) {
	host, guest, _ := mount(t, true)
	must(t, os.WriteFile(filepath.Join(host, "f"), []byte("x"), 0o644))
	if err := os.WriteFile(filepath.Join(guest, "f"), nil, 0o644); !errors.Is(err, syscall.EROFS) {
		t.Errorf("write: %v, want EROFS", err)
	}
	wantContent(t, filepath.Join(host, "f"), "x")
}

// Many workers creating, renaming, reading and deleting in shared folders.
func TestConcurrentUse(t *testing.T) {
	host, guest, _ := mount(t, false)
	const workers, rounds = 16, 40
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			dir := filepath.Join(guest, fmt.Sprint("d", w%4))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Error(err)
				return
			}
			for r := range rounds {
				name := filepath.Join(dir, fmt.Sprintf("w%d-%d", w, r))
				want := bytes.Repeat([]byte{byte(w), byte(r)}, 3000)
				if err := os.WriteFile(name, want, 0o644); err != nil {
					t.Error(err)
					return
				}
				if err := os.Rename(name, name+"x"); err != nil {
					t.Error(err)
					return
				}
				if got, err := os.ReadFile(name + "x"); err != nil || !bytes.Equal(got, want) {
					t.Errorf("%s: %d bytes, %v", name, len(got), err)
					return
				}
				if _, err := os.ReadDir(dir); err != nil {
					t.Error(err)
					return
				}
				if err := os.Remove(name + "x"); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	filepath.WalkDir(host, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			t.Errorf("left behind: %s %v", p, err)
		}
		return nil
	})
}
