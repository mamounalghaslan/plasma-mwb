// Package idle is a minimal Wayland client that asks the compositor, through
// ext_idle_notifier_v1, when keyboard and mouse input stops and starts again.
//
// It speaks just enough of the Wayland wire protocol for that one question:
// wl_display, wl_registry, wl_callback, wl_seat (bound only to name the
// seat), ext_idle_notifier_v1 and ext_idle_notification_v1. No fds are ever
// exchanged, so any byte stream works as the transport. The package imports
// no other internal package.
package idle

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// headerSize is the fixed prefix of every message: a u32 object id and a u32
// holding size<<16 | opcode, where size counts the header too. Integers are
// in the compositor's native byte order, which on a unix socket is ours.
const headerSize = 8

type header struct {
	Object uint32
	Opcode uint16
	Size   uint16 // total message size, header included
}

func encodeHeader(h header) []byte {
	b := make([]byte, 0, headerSize)
	b = binary.NativeEndian.AppendUint32(b, h.Object)
	return binary.NativeEndian.AppendUint32(b, uint32(h.Size)<<16|uint32(h.Opcode))
}

func decodeHeader(b []byte) (header, error) {
	if len(b) < headerSize {
		return header{}, fmt.Errorf("idle: short header: %d bytes", len(b))
	}
	w := binary.NativeEndian.Uint32(b[4:])
	return header{
		Object: binary.NativeEndian.Uint32(b),
		Opcode: uint16(w),
		Size:   uint16(w >> 16),
	}, nil
}

// message builds a complete message from already-encoded arguments. Our
// requests are a few dozen bytes, far below the 16-bit size limit.
func message(object uint32, opcode uint16, args []byte) []byte {
	b := encodeHeader(header{Object: object, Opcode: opcode, Size: uint16(headerSize + len(args))})
	return append(b, args...)
}

func appendUint32(b []byte, v uint32) []byte {
	return binary.NativeEndian.AppendUint32(b, v)
}

// appendString encodes a Wayland string: a u32 length that counts the NUL,
// the bytes, the NUL, then zero padding to a multiple of 4.
func appendString(b []byte, s string) []byte {
	b = appendUint32(b, uint32(len(s)+1))
	b = append(b, s...)
	b = append(b, 0)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

// decoder reads arguments from a message body. The first failure sticks:
// later reads return zero values and finish reports it.
type decoder struct {
	b   []byte
	err error
}

func (d *decoder) uint32() uint32 {
	if d.err != nil {
		return 0
	}
	if len(d.b) < 4 {
		d.err = fmt.Errorf("idle: truncated arguments: need 4 bytes, have %d", len(d.b))
		return 0
	}
	v := binary.NativeEndian.Uint32(d.b)
	d.b = d.b[4:]
	return v
}

func (d *decoder) string() string {
	n := int(d.uint32())
	if d.err != nil {
		return ""
	}
	if n == 0 { // a null string
		return ""
	}
	padded := (n + 3) &^ 3
	if len(d.b) < padded {
		d.err = fmt.Errorf("idle: truncated string: need %d bytes, have %d", padded, len(d.b))
		return ""
	}
	if d.b[n-1] != 0 {
		d.err = errors.New("idle: string is not NUL-terminated")
		return ""
	}
	s := string(d.b[:n-1])
	d.b = d.b[padded:]
	return s
}

// finish returns the first decoding error, or an error if bytes are left.
func (d *decoder) finish() error {
	if d.err == nil && len(d.b) != 0 {
		d.err = fmt.Errorf("idle: %d trailing bytes after arguments", len(d.b))
	}
	return d.err
}

// global is a wl_registry.global event.
type global struct {
	Name      uint32
	Interface string
	Version   uint32
}

func decodeGlobal(body []byte) (global, error) {
	d := decoder{b: body}
	g := global{Name: d.uint32(), Interface: d.string(), Version: d.uint32()}
	return g, d.finish()
}

// displayError is a wl_display.error event.
type displayError struct {
	Object  uint32
	Code    uint32
	Message string
}

func decodeDisplayError(body []byte) (displayError, error) {
	d := decoder{b: body}
	e := displayError{Object: d.uint32(), Code: d.uint32(), Message: d.string()}
	return e, d.finish()
}

// reader cuts messages out of a byte stream by their size field.
type reader struct {
	r *bufio.Reader
}

func newReader(r io.Reader) *reader {
	return &reader{r: bufio.NewReader(r)}
}

// readMessage blocks until one whole message has arrived. A clean close
// between messages returns io.EOF; a close mid-message returns
// io.ErrUnexpectedEOF.
func (r *reader) readMessage() (header, []byte, error) {
	var hb [headerSize]byte
	if _, err := io.ReadFull(r.r, hb[:]); err != nil {
		return header{}, nil, err
	}
	h, _ := decodeHeader(hb[:])
	if h.Size < headerSize {
		return header{}, nil, fmt.Errorf("idle: invalid message size %d", h.Size)
	}
	body := make([]byte, h.Size-headerSize)
	if _, err := io.ReadFull(r.r, body); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return header{}, nil, err
	}
	return h, body, nil
}
