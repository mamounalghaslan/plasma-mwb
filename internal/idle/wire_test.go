package idle

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

func TestHeaderRoundTrip(t *testing.T) {
	want := header{Object: 7, Opcode: 2, Size: 20}
	b := encodeHeader(want)
	if len(b) != headerSize {
		t.Fatalf("encoded header is %d bytes, want %d", len(b), headerSize)
	}
	if got := binary.NativeEndian.Uint32(b[4:]); got != 20<<16|2 {
		t.Errorf("second word = %#x, want size<<16|opcode = %#x", got, 20<<16|2)
	}
	got, err := decodeHeader(b)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("round trip: got %+v, want %+v", got, want)
	}

	msg := message(5, 1, make([]byte, 12))
	h, err := decodeHeader(msg)
	if err != nil {
		t.Fatal(err)
	}
	if int(h.Size) != len(msg) || h.Size != headerSize+12 {
		t.Errorf("Size = %d, want %d (header included)", h.Size, headerSize+12)
	}

	if _, err := decodeHeader(b[:headerSize-1]); err == nil {
		t.Error("short header decoded without error")
	}
}

func TestStringEncoding(t *testing.T) {
	cases := []struct {
		in      string
		wantLen uint32
		want    []byte // the bytes after the length field
	}{
		{"wl_seat", 8, []byte("wl_seat\x00")},
		{"wl_shm", 7, []byte("wl_shm\x00\x00")},
		{"", 1, []byte{0, 0, 0, 0}},
	}
	for _, c := range cases {
		b := appendString(nil, c.in)
		if len(b) != 4+len(c.want) {
			t.Errorf("%q: encoded %d bytes, want %d", c.in, len(b), 4+len(c.want))
			continue
		}
		if n := binary.NativeEndian.Uint32(b); n != c.wantLen {
			t.Errorf("%q: length field %d, want %d", c.in, n, c.wantLen)
		}
		if !bytes.Equal(b[4:], c.want) {
			t.Errorf("%q: body %q, want %q", c.in, b[4:], c.want)
		}

		d := decoder{b: b}
		if s := d.string(); s != c.in || d.finish() != nil {
			t.Errorf("%q: decoded %q, err %v", c.in, s, d.finish())
		}
	}
}

func TestDecodeGlobal(t *testing.T) {
	var body []byte
	body = binary.NativeEndian.AppendUint32(body, 42)
	body = appendString(body, "ext_idle_notifier_v1")
	body = binary.NativeEndian.AppendUint32(body, 2)

	g, err := decodeGlobal(body)
	if err != nil {
		t.Fatal(err)
	}
	if g != (global{Name: 42, Interface: "ext_idle_notifier_v1", Version: 2}) {
		t.Errorf("decoded %+v", g)
	}

	if _, err := decodeGlobal(body[:len(body)-1]); err == nil {
		t.Error("truncated global decoded without error")
	}
	if _, err := decodeGlobal(append(body, 0, 0, 0, 0)); err == nil {
		t.Error("global with trailing bytes decoded without error")
	}
}

func TestDecoderRejectsBadStrings(t *testing.T) {
	unterminated := binary.NativeEndian.AppendUint32(nil, 4)
	unterminated = append(unterminated, "abcd"...)
	overlong := binary.NativeEndian.AppendUint32(nil, 100)
	overlong = append(overlong, "ab\x00\x00"...)

	for name, b := range map[string][]byte{"unterminated": unterminated, "overlong": overlong} {
		d := decoder{b: b}
		d.string()
		if d.finish() == nil {
			t.Errorf("%s string decoded without error", name)
		}
	}
}

func TestReadMessage(t *testing.T) {
	var stream []byte
	stream = append(stream, message(1, 0, appendUint32(nil, 9))...)
	stream = append(stream, message(3, 1, nil)...)
	r := newReader(bytes.NewReader(stream))

	h, body, err := r.readMessage()
	if err != nil {
		t.Fatal(err)
	}
	if h.Object != 1 || h.Opcode != 0 || !bytes.Equal(body, appendUint32(nil, 9)) {
		t.Errorf("first message: %+v %v", h, body)
	}
	h, body, err = r.readMessage()
	if err != nil {
		t.Fatal(err)
	}
	if h.Object != 3 || h.Opcode != 1 || len(body) != 0 {
		t.Errorf("second message: %+v %v", h, body)
	}
	if _, _, err := r.readMessage(); !errors.Is(err, io.EOF) {
		t.Errorf("at end of stream: err = %v, want io.EOF", err)
	}

	// A size smaller than the header is corrupt, not a message.
	bad := encodeHeader(header{Object: 1, Opcode: 0, Size: 4})
	if _, _, err := newReader(bytes.NewReader(bad)).readMessage(); err == nil {
		t.Error("size below header size accepted")
	}
	// A message cut off mid-body is not a clean close.
	cut := message(1, 0, appendUint32(nil, 9))
	if _, _, err := newReader(bytes.NewReader(cut[:10])).readMessage(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("truncated message: err = %v, want io.ErrUnexpectedEOF", err)
	}
}
