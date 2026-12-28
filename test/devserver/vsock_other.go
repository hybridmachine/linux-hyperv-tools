// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !linux

package main

import (
	"errors"
	"net"
)

func listenVsock(string) (net.Listener, error) {
	return nil, errors.New("vsock is only supported on Linux")
}
