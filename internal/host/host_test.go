// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hugelgupf/p9/p9"

	"github.com/hybridmachine/linux-hyperv-tools/internal/wire"
)

func start(t *testing.T, readOnly bool, auth func(net.Addr) error) (addr string, stop func() error) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "docs")
	os.Mkdir(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644)
	s, err := New(dir, readOnly)
	if err != nil {
		t.Fatal(err)
	}
	s.Authorize = auth
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, l) }()
	stop = func() error {
		cancel()
		select {
		case err := <-done:
			done <- err
			return err
		case <-time.After(5 * time.Second):
			return errors.New("server did not stop")
		}
	}
	t.Cleanup(func() { stop(); s.root.Close() })
	return l.Addr().String(), stop
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(5 * time.Second))
	t.Cleanup(func() { c.Close() })
	return c
}

func TestHandshakeThen9P(t *testing.T) {
	addr, stop := start(t, true, nil)
	c := dial(t, addr)
	if err := wire.Write(c, wire.Hello{Service: wire.ServiceFolder, UID: 7, GID: 8}); err != nil {
		t.Fatal(err)
	}
	var w wire.Welcome
	if err := wire.Read(c, &w); err != nil {
		t.Fatal(err)
	}
	if w.Error != "" || w.Name != "docs" || !w.ReadOnly {
		t.Errorf("unexpected welcome %+v", w)
	}
	client, err := p9.NewClient(c)
	if err != nil {
		t.Fatal(err)
	}
	root, err := client.Attach("")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, attr, err := root.GetAttr(p9.AttrMaskAll); err != nil || attr.UID != 7 || attr.GID != 8 {
		t.Errorf("owner %d:%d, %v", attr.UID, attr.GID, err)
	}
	// Stopping must not wait for guests to unmount.
	if err := stop(); err != nil {
		t.Errorf("stop: %v", err)
	}
}

func TestUnknownServiceRefused(t *testing.T) {
	addr, _ := start(t, true, nil)
	c := dial(t, addr)
	wire.Write(c, wire.Hello{Service: "clipboard"})
	var w wire.Welcome
	if err := wire.Read(c, &w); err != nil || w.Error == "" {
		t.Errorf("got %+v, %v; want a refusal", w, err)
	}
}

func TestStrangersAreDisconnected(t *testing.T) {
	refuse, _ := start(t, true, func(net.Addr) error { return errors.New("no") })
	open, _ := start(t, true, nil)
	for name, tc := range map[string]struct{ addr, send string }{
		"unauthorised peer":  {refuse, "HVT1\x00\x00\x00\x02{}"},
		"raw 9P, no hello":   {open, "\x15\x00\x00\x00\x64\xff\xff\x00\x20\x00\x00\x08\x009P2000.L"},
		"oversized greeting": {open, "HVT1\xff\xff\xff\xff"},
	} {
		c := dial(t, tc.addr)
		c.Write([]byte(tc.send))
		buf := make([]byte, 1)
		_, err := c.Read(buf)
		var ne net.Error
		if err == nil || errors.As(err, &ne) && ne.Timeout() {
			t.Errorf("%s: connection was not closed (%v)", name, err)
		}
	}
}
