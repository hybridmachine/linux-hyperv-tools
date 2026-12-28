// SPDX-License-Identifier: GPL-3.0-or-later

// Command devserver runs the shared-folder server over ordinary transports so
// it can be tested without a Hyper-V host. It has no access control: never use
// it to share real files.
package main

import (
	"context"
	"flag"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"

	"github.com/hybridmachine/linux-hyperv-tools/internal/host"
)

func main() {
	listen := flag.String("listen", "tcp:127.0.0.1:18518", "tcp:HOST:PORT, or vsock:PORT on Linux")
	write := flag.Bool("write", false, "let the client change files")
	flag.Parse()
	if flag.NArg() != 1 {
		log.Fatal("usage: devserver [options] DIR")
	}
	srv, err := host.New(flag.Arg(0), !*write)
	if err != nil {
		log.Fatal(err)
	}
	var l net.Listener
	if addr, ok := strings.CutPrefix(*listen, "vsock:"); ok {
		l, err = listenVsock(addr)
	} else {
		l, err = net.Listen("tcp", strings.TrimPrefix(*listen, "tcp:"))
	}
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	log.Printf("serving %s on %s", srv.Dir(), *listen)
	if err := srv.Serve(ctx, l); err != nil {
		log.Fatal(err)
	}
}
