// SPDX-License-Identifier: GPL-3.0-or-later

// Package wire defines the short handshake a guest and host exchange on a new
// Hyper-V socket connection, before the stream is handed over to a service.
//
// Messages are length-prefixed so that neither side ever reads past the end of
// the handshake: the guest gives the raw socket to the kernel's 9P client
// straight afterwards, and any over-read bytes would be lost.
package wire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// DefaultPort is the vsock port the host helper listens on ("HV" in ASCII).
const DefaultPort = 0x4856

// ServiceFolder is the shared-folder service.
const ServiceFolder = "folder"

const (
	magic    = "HVT1"
	maxFrame = 4096
)

// ErrNotHandshake is returned when the peer is not speaking this protocol.
var ErrNotHandshake = errors.New("peer is not a linux-hyperv-tools endpoint")

// Hello is sent by the guest.
type Hello struct {
	Service string `json:"service"`
	// UID and GID are the guest user that should own the files. Windows has
	// no equivalent, so the host reports whatever the guest asks for.
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
}

// Welcome is the host's reply. A non-empty Error means the host refused.
type Welcome struct {
	Error    string `json:"error,omitempty"`
	Name     string `json:"name,omitempty"`
	ReadOnly bool   `json:"readOnly"`
}

// Write sends one message.
func Write(w io.Writer, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(body) > maxFrame {
		return fmt.Errorf("handshake message too large: %d bytes", len(body))
	}
	buf := make([]byte, 0, len(magic)+4+len(body))
	buf = append(buf, magic...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(body)))
	buf = append(buf, body...)
	_, err = w.Write(buf)
	return err
}

// Read receives one message into v.
func Read(r io.Reader, v any) error {
	var head [len(magic) + 4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return err
	}
	if string(head[:len(magic)]) != magic {
		return ErrNotHandshake
	}
	n := binary.BigEndian.Uint32(head[len(magic):])
	if n > maxFrame {
		return ErrNotHandshake
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return err
	}
	return json.Unmarshal(body, v)
}
