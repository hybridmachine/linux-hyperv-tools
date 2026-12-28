// SPDX-License-Identifier: GPL-3.0-or-later

package sharefs

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/hugelgupf/p9/linux"
	"github.com/hugelgupf/p9/p9"
)

const testUID, testGID = 1000, 1001

// share serves dir over a real 9P connection and returns the attached root.
func share(t *testing.T, dir string, readOnly bool) p9.File {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	c, s := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p9.NewServer(New(root, Options{ReadOnly: readOnly, UID: testUID, GID: testGID})).Handle(s, s)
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
	f, err := client.Attach("")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func walk(t *testing.T, f p9.File, names ...string) p9.File {
	t.Helper()
	_, got, err := f.Walk(names)
	if err != nil {
		t.Fatalf("walk %q: %v", names, err)
	}
	return got
}

func wantErr(t *testing.T, what string, err error, want ...linux.Errno) {
	t.Helper()
	for _, w := range want {
		if errors.Is(err, w) {
			return
		}
	}
	t.Errorf("%s: got error %v, want one of %v", what, err, want)
}

func TestReadAndAttributes(t *testing.T) {
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	write(t, filepath.Join(dir, "sub", "a.txt"), "hello")
	mtime := time.Unix(1_600_000_000, 0)
	if err := os.Chtimes(filepath.Join(dir, "sub", "a.txt"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	f := walk(t, share(t, dir, true), "sub", "a.txt")
	qid, _, attr, err := f.GetAttr(p9.AttrMaskAll)
	if err != nil {
		t.Fatal(err)
	}
	if attr.UID != testUID || attr.GID != testGID || attr.Size != 5 || attr.MTimeSeconds != 1_600_000_000 || !attr.Mode.IsRegular() {
		t.Errorf("unexpected attributes: %+v", attr)
	}
	if _, _, err := f.Open(p9.ReadOnly); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	if n, err := f.ReadAt(buf, 0); (err != nil && err != io.EOF) || string(buf[:n]) != "hello" {
		t.Errorf("read %q, %v", buf[:n], err)
	}
	if opened, _, _, _ := f.GetAttr(p9.AttrMaskAll); opened.Path != qid.Path {
		t.Errorf("file ID changed on open: %x then %x", qid.Path, opened.Path)
	}
}

func TestReadOnlyRefusesEveryChange(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "f"), "keep")
	os.Mkdir(filepath.Join(dir, "d"), 0o755)
	root := share(t, dir, true)
	check := func(what string, err error) { t.Helper(); wantErr(t, what, err, linux.EROFS) }

	_, _, err := walk(t, root, "f").Open(p9.WriteOnly)
	check("open for writing", err)
	_, _, err = walk(t, root, "f").Open(p9.ReadOnly | flagTrunc)
	check("open with truncate", err)
	_, _, _, err = walk(t, root).Create("new", p9.ReadWrite, 0o644, 0, 0)
	check("create", err)
	_, err = root.Mkdir("new", 0o755, 0, 0)
	check("mkdir", err)
	_, err = root.Symlink("f", "new", 0, 0)
	check("symlink", err)
	_, err = root.Mknod("new", p9.ModeRegular|0o644, 0, 0, 0, 0)
	check("mknod", err)
	check("link", root.Link(walk(t, root, "f"), "new"))
	check("rename", root.RenameAt("f", root, "new"))
	check("unlink", root.UnlinkAt("f", 0))
	check("rmdir", root.UnlinkAt("d", atRemoveDir))
	check("truncate", walk(t, root, "f").SetAttr(p9.SetAttrMask{Size: true}, p9.SetAttr{}))
	check("chmod", walk(t, root, "f").SetAttr(p9.SetAttrMask{Permissions: true}, p9.SetAttr{Permissions: 0o777}))

	if got := read(t, filepath.Join(dir, "f")); got != "keep" {
		t.Errorf("file changed to %q", got)
	}
	if list, _ := os.ReadDir(dir); len(list) != 2 {
		t.Errorf("folder now has %d entries, want 2", len(list))
	}
}

func TestWriteOperations(t *testing.T) {
	dir := t.TempDir()
	root := share(t, dir, false)

	f, _, _, err := walk(t, root).Create("a", p9.ReadWrite, 0o644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("hello world"), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.FSync(); err != nil {
		t.Errorf("fsync: %v", err)
	}
	f.Close()
	if err := walk(t, root, "a").SetAttr(p9.SetAttrMask{Size: true}, p9.SetAttr{Size: 5}); err != nil {
		t.Errorf("truncate: %v", err)
	}
	if got := read(t, filepath.Join(dir, "a")); got != "hello" {
		t.Errorf("content %q", got)
	}
	if err := walk(t, root, "a").SetAttr(
		p9.SetAttrMask{MTime: true, MTimeNotSystemTime: true}, p9.SetAttr{MTimeSeconds: 1_500_000_000}); err != nil {
		t.Errorf("set mtime: %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "a")); fi.ModTime().Unix() != 1_500_000_000 {
		t.Errorf("mtime %v", fi.ModTime())
	}

	if _, err := root.Mkdir("d", 0o755, 0, 0); err != nil {
		t.Fatal(err)
	}
	inner := walk(t, root, "d")
	if err := root.RenameAt("a", inner, "b"); err != nil {
		t.Fatal(err)
	}
	// A handle opened before its parent moved must follow the move.
	b := walk(t, inner, "b")
	if err := root.RenameAt("d", root, "e"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := b.GetAttr(p9.AttrMaskAll); err != nil {
		t.Errorf("handle lost after parent rename: %v", err)
	}
	wantErr(t, "rmdir of a full folder", root.UnlinkAt("e", atRemoveDir), linux.ENOTEMPTY)
	wantErr(t, "unlink of a folder", root.UnlinkAt("e", 0), linux.EISDIR)
	if err := walk(t, root, "e").UnlinkAt("b", 0); err != nil {
		t.Errorf("unlink: %v", err)
	}
	if err := root.UnlinkAt("e", atRemoveDir); err != nil {
		t.Errorf("rmdir: %v", err)
	}
	wantErr(t, "chown to another user", root.SetAttr(p9.SetAttrMask{UID: true}, p9.SetAttr{UID: 5}), linux.EPERM)
	_, err = root.Mknod("dev", p9.ModeCharacterDevice|0o644, 1, 3, 0, 0)
	wantErr(t, "device node", err, linux.EPERM)
}

func TestCannotEscapeShare(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "share")
	os.Mkdir(dir, 0o755)
	write(t, filepath.Join(base, "secret"), "secret")
	os.Mkdir(filepath.Join(base, "outside"), 0o755)
	write(t, filepath.Join(base, "outside", "secret"), "secret")
	root := share(t, dir, false)

	for _, names := range [][]string{{".."}, {"..", "secret"}, {"../secret"}, {`..\secret`}} {
		if _, _, err := root.Walk(names); err == nil {
			t.Errorf("walk %q succeeded", names)
		}
	}
	for _, target := range []string{"../secret", "/etc/passwd", "a/../../secret"} {
		_, err := root.Symlink(target, "planted", 0, 0)
		wantErr(t, "symlink to "+target, err, linux.EPERM)
	}

	// A link that already exists on the host is visible but not followed.
	if err := os.Symlink(filepath.Join(base, "outside"), filepath.Join(dir, "link")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "link")); err != nil {
		t.Skip("symlinks are silently not created here (Wine does this)")
	}
	link := walk(t, root, "link")
	if _, _, attr, err := link.GetAttr(p9.AttrMaskAll); err != nil || attr.Mode.FileType() != p9.ModeSymlink {
		t.Errorf("link shown as %v, %v", attr.Mode, err)
	}
	if _, _, err := root.Walk([]string{"link", "secret"}); err == nil {
		t.Error("walked through a link that leaves the share")
	}
}

func TestReaddirPages(t *testing.T) {
	dir := t.TempDir()
	const files = 500
	want := map[string]bool{".": true, "..": true, "sub": true}
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	for i := range files {
		name := fmt.Sprintf("file-%03d", i)
		write(t, filepath.Join(dir, name), "")
		want[name] = true
	}
	d := walk(t, share(t, dir, true))
	if _, _, err := d.Open(p9.ReadOnly); err != nil {
		t.Fatal(err)
	}
	// Two passes: the second one is what rewinddir(3) does.
	for pass := range 2 {
		got, offset, pages := map[string]bool{}, uint64(0), 0
		for {
			list, err := d.Readdir(offset, 4096)
			if err != nil && err != io.EOF {
				t.Fatal(err)
			}
			if len(list) == 0 {
				break
			}
			pages++
			for _, e := range list {
				if got[e.Name] {
					t.Errorf("pass %d: %s listed twice", pass, e.Name)
				}
				got[e.Name] = true
				if e.Name == "sub" && e.Type != dtDir || e.Name == "file-000" && e.Type != dtReg {
					t.Errorf("%s has entry type %d", e.Name, e.Type)
				}
				offset = e.Offset
			}
		}
		if len(got) != len(want) {
			t.Errorf("pass %d: %d entries, want %d", pass, len(got), len(want))
		}
		if pages < 2 {
			t.Errorf("listing came in %d page; the test is not exercising paging", pages)
		}
	}
}

func TestReaddirIDsMatchStat(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a"), "x")
	write(t, filepath.Join(dir, "b"), "x")
	root := share(t, dir, true)
	d := walk(t, root)
	if _, _, err := d.Open(p9.ReadOnly); err != nil {
		t.Fatal(err)
	}
	list, err := d.Readdir(0, 4096)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[uint64]string{}
	for _, e := range list {
		if e.Name == "." || e.Name == ".." {
			continue
		}
		qid, _, _, err := walk(t, root, e.Name).GetAttr(p9.AttrMaskAll)
		if err != nil {
			t.Fatal(err)
		}
		if qid.Path != e.QID.Path {
			t.Errorf("%s: listing says ID %x, stat says %x", e.Name, e.QID.Path, qid.Path)
		}
		if other, dup := seen[qid.Path]; dup {
			t.Errorf("%s and %s share an ID", e.Name, other)
		}
		seen[qid.Path] = e.Name
	}
}

func TestWindowsNames(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows naming rules")
	}
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	write(t, filepath.Join(dir, "sub", "f"), "x")
	root := share(t, dir, false)
	for _, name := range []string{`sub\f`, "f:stream", "dot.", "space ", "a?b", "tab\tname"} {
		_, _, _, err := walk(t, root).Create(name, p9.ReadWrite, 0o644, 0, 0)
		wantErr(t, "create "+name, err, linux.EINVAL)
		_, _, err = root.Walk([]string{name})
		wantErr(t, "walk "+name, err, linux.ENOENT)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	fi, err := r.Lstat(`sub\f`)
	if err != nil {
		t.Fatal(err)
	}
	if fileID(fi) == 0 {
		t.Error("no file ID: this Go version changed os.FileInfo; see fileID")
	}
}

// These work on Linux without thought but depend on how files are opened on
// Windows, where an open file normally cannot be replaced or removed.
func TestChangesToOpenFiles(t *testing.T) {
	dir := t.TempDir()
	root := share(t, dir, false)
	open := func(name, content string) p9.File {
		t.Helper()
		write(t, filepath.Join(dir, name), content)
		f := walk(t, root, name)
		if _, _, err := f.Open(p9.ReadWrite); err != nil {
			t.Fatal(err)
		}
		return f
	}

	old := open("target", "old")
	write(t, filepath.Join(dir, "new"), "new")
	if err := root.RenameAt("new", root, "target"); err != nil && underWine() {
		t.Logf("replacing an open file does not work on Wine: %v", err)
	} else if err != nil {
		t.Errorf("replace an open file: %v", err)
	} else if got := read(t, filepath.Join(dir, "target")); got != "new" {
		t.Errorf("target holds %q", got)
	}
	old.Close()

	moved := open("before", "x")
	if err := root.RenameAt("before", root, "after"); err != nil {
		t.Errorf("rename an open file: %v", err)
	}
	if _, err := moved.WriteAt([]byte("yz"), 1); err != nil {
		t.Errorf("write after rename: %v", err)
	}
	moved.Close()
	if got := read(t, filepath.Join(dir, "after")); got != "xyz" {
		t.Errorf("renamed file holds %q", got)
	}

	gone := open("gone", "data")
	if err := root.UnlinkAt("gone", 0); err != nil {
		t.Errorf("delete an open file: %v", err)
	}
	buf := make([]byte, 4)
	if n, err := gone.ReadAt(buf, 0); (err != nil && err != io.EOF) || string(buf[:n]) != "data" {
		t.Errorf("read after delete: %q, %v", buf[:n], err)
	}
	gone.Close()
	if _, err := os.Lstat(filepath.Join(dir, "gone")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("deleted file still there: %v", err)
	}
}
