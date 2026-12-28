// SPDX-License-Identifier: GPL-3.0-or-later

// Package host accepts guest connections and serves the shared folder on them.
package host

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/hugelgupf/p9/p9"

	"github.com/hybridmachine/linux-hyperv-tools/internal/sharefs"
	"github.com/hybridmachine/linux-hyperv-tools/internal/wire"
)

const (
	handshakeTimeout = 10 * time.Second
	// maxConns bounds what one guest can make the host allocate.
	maxConns = 64
)

// Server shares one folder.
type Server struct {
	root     *os.Root
	name     string
	readOnly bool
	// Authorize, if set, decides whether a peer may connect at all.
	Authorize func(net.Addr) error
}

// New opens dir for sharing.
func New(dir string, readOnly bool) (*Server, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	return &Server{root: root, name: filepath.Base(abs), readOnly: readOnly}, nil
}

// Dir returns the absolute path being shared.
func (s *Server) Dir() string { return s.root.Name() }

// Serve accepts connections until ctx is cancelled or the listener fails.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		conns = map[net.Conn]struct{}{}
		slots = make(chan struct{}, maxConns)
	)
	stop := context.AfterFunc(ctx, func() {
		l.Close()
		mu.Lock()
		defer mu.Unlock()
		for c := range conns {
			c.Close()
		}
	})
	defer stop()
	defer wg.Wait()

	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case slots <- struct{}{}:
		default:
			log.Printf("refused %v: too many connections", conn.RemoteAddr())
			conn.Close()
			continue
		}
		mu.Lock()
		conns[conn] = struct{}{}
		mu.Unlock()
		if ctx.Err() != nil {
			conn.Close()
		}
		wg.Go(func() {
			defer func() {
				conn.Close()
				mu.Lock()
				delete(conns, conn)
				mu.Unlock()
				<-slots
			}()
			if err := s.handle(conn); err != nil {
				log.Printf("%v: %v", conn.RemoteAddr(), err)
			}
		})
	}
}

func (s *Server) handle(conn net.Conn) error {
	if s.Authorize != nil {
		if err := s.Authorize(conn.RemoteAddr()); err != nil {
			return err
		}
	}
	if err := conn.SetDeadline(time.Now().Add(handshakeTimeout)); err != nil {
		return err
	}
	var hello wire.Hello
	if err := wire.Read(conn, &hello); err != nil {
		if errors.Is(err, io.EOF) {
			return nil // A probe that connected and left.
		}
		return err
	}
	if hello.Service != wire.ServiceFolder {
		wire.Write(conn, wire.Welcome{Error: "this host helper does not offer " + hello.Service})
		return errors.New("guest asked for an unknown service")
	}
	if err := wire.Write(conn, wire.Welcome{Name: s.name, ReadOnly: s.readOnly}); err != nil {
		return err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return err
	}
	log.Printf("%v: mounted %s", conn.RemoteAddr(), s.Dir())
	defer log.Printf("%v: disconnected", conn.RemoteAddr())
	fs := sharefs.New(s.root, sharefs.Options{ReadOnly: s.readOnly, UID: hello.UID, GID: hello.GID})
	return p9.NewServer(fs).Handle(conn, conn)
}
