package ei

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"sync"
	"syscall"
)

const (
	headerSize = 16

	// maxMessageSize bounds a single message. Real traffic is tiny (bulky
	// data such as keymaps travels over an fd); the cap only stops a corrupt
	// length from making us buffer without limit.
	maxMessageSize = 1 << 16

	// maxFDsPerRead sizes the control-message buffer for one read.
	maxFDsPerRead = 16
)

// header is the fixed 16-byte prefix of every message. All integers on the
// wire are in the EIS implementation's native byte order, which for a unix
// socket is ours.
type header struct {
	Object uint64
	Length uint32 // total message size, header included
	Opcode uint32
}

func encodeHeader(h header) []byte {
	b := make([]byte, 0, headerSize)
	b = binary.NativeEndian.AppendUint64(b, h.Object)
	b = binary.NativeEndian.AppendUint32(b, h.Length)
	b = binary.NativeEndian.AppendUint32(b, h.Opcode)
	return b
}

func decodeHeader(b []byte) (header, error) {
	if len(b) < headerSize {
		return header{}, fmt.Errorf("ei: short header: %d bytes", len(b))
	}
	return header{
		Object: binary.NativeEndian.Uint64(b),
		Length: binary.NativeEndian.Uint32(b[8:]),
		Opcode: binary.NativeEndian.Uint32(b[12:]),
	}, nil
}

// marshal builds a complete message: header (with Length filled in) plus the
// already-encoded arguments.
func marshal(object uint64, opcode uint32, args []byte) []byte {
	b := encodeHeader(header{Object: object, Length: uint32(headerSize + len(args)), Opcode: opcode})
	return append(b, args...)
}

// objectID is a new_id argument: an object id chosen by the sender.
type objectID uint64

// fdArg is an fd argument. It occupies no bytes in the message; the
// descriptor travels as SCM_RIGHTS on the same socket write.
type fdArg int

// encodeArgs encodes arguments in order and returns the descriptors that must
// accompany the message. Supported Go types: uint32, int32, uint64, float32,
// string, objectID, fdArg. Enums are uint32.
func encodeArgs(args ...any) (data []byte, fds []int, err error) {
	for _, a := range args {
		switch v := a.(type) {
		case uint32:
			data = binary.NativeEndian.AppendUint32(data, v)
		case int32:
			data = binary.NativeEndian.AppendUint32(data, uint32(v))
		case uint64:
			data = binary.NativeEndian.AppendUint64(data, v)
		case objectID:
			data = binary.NativeEndian.AppendUint64(data, uint64(v))
		case float32:
			data = binary.NativeEndian.AppendUint32(data, math.Float32bits(v))
		case string:
			// Length counts the NUL; the whole field is padded to 4 bytes.
			data = binary.NativeEndian.AppendUint32(data, uint32(len(v)+1))
			data = append(data, v...)
			data = append(data, 0)
			for len(data)%4 != 0 {
				data = append(data, 0)
			}
		case fdArg:
			fds = append(fds, int(v))
		default:
			return nil, nil, fmt.Errorf("ei: cannot encode argument of type %T", a)
		}
	}
	return data, fds, nil
}

// decodeArgs decodes data according to sig (see the sig* constants). Each fd
// argument calls takeFD for the next queued descriptor; the caller owns
// returned descriptors. On error, descriptors already taken are closed.
// Trailing bytes are an error.
func decodeArgs(sig string, data []byte, takeFD func() (int, error)) (out []any, err error) {
	out = make([]any, 0, len(sig)) // non-nil even when empty
	defer func() {
		if err == nil {
			return
		}
		for _, v := range out {
			if f, ok := v.(fdArg); ok {
				syscall.Close(int(f))
			}
		}
		out = nil
	}()

	need := func(n int) error {
		if len(data) < n {
			return fmt.Errorf("ei: truncated arguments: need %d bytes, have %d", n, len(data))
		}
		return nil
	}
	for i := 0; i < len(sig); i++ {
		switch sig[i] {
		case sigUint32:
			if err := need(4); err != nil {
				return out, err
			}
			out = append(out, binary.NativeEndian.Uint32(data))
			data = data[4:]
		case sigInt32:
			if err := need(4); err != nil {
				return out, err
			}
			out = append(out, int32(binary.NativeEndian.Uint32(data)))
			data = data[4:]
		case sigUint64:
			if err := need(8); err != nil {
				return out, err
			}
			out = append(out, binary.NativeEndian.Uint64(data))
			data = data[8:]
		case sigNewID:
			if err := need(8); err != nil {
				return out, err
			}
			out = append(out, objectID(binary.NativeEndian.Uint64(data)))
			data = data[8:]
		case sigFloat:
			if err := need(4); err != nil {
				return out, err
			}
			out = append(out, math.Float32frombits(binary.NativeEndian.Uint32(data)))
			data = data[4:]
		case sigString:
			if err := need(4); err != nil {
				return out, err
			}
			n := int(binary.NativeEndian.Uint32(data))
			data = data[4:]
			padded := (n + 3) &^ 3
			if n > maxMessageSize {
				return out, fmt.Errorf("ei: string length %d exceeds the message limit", n)
			}
			if err := need(padded); err != nil {
				return out, err
			}
			s := ""
			if n > 0 { // a zero length is an empty string with no NUL
				if data[n-1] != 0 {
					return out, errors.New("ei: string is not NUL-terminated")
				}
				s = string(data[:n-1])
			}
			out = append(out, s)
			data = data[padded:]
		case sigFD:
			if takeFD == nil {
				return out, errors.New("ei: fd argument but no descriptor source")
			}
			fd, err := takeFD()
			if err != nil {
				return out, err
			}
			out = append(out, fdArg(fd))
		default:
			return out, fmt.Errorf("ei: unknown signature character %q", sig[i])
		}
	}
	if len(data) != 0 {
		return out, fmt.Errorf("ei: %d trailing bytes after arguments", len(data))
	}
	return out, nil
}

// transport moves framed messages over a unix stream socket. Stream sockets
// keep no message boundaries for SCM_RIGHTS, so incoming bytes and incoming
// descriptors are queued independently: readMessage cuts messages out of the
// byte buffer by their length field, and descriptors are handed out in
// arrival order by popFD when the decoder reaches an fd argument.
//
// Reads must come from a single goroutine; writes are serialised internally.
type transport struct {
	conn *net.UnixConn

	rbuf []byte // received bytes not yet consumed as messages

	// rfds holds received descriptors not yet claimed by a decoder. It has
	// its own lock because close, which may run on another goroutine while
	// the reader is blocked, releases whatever is left.
	fdmu sync.Mutex
	rfds []int

	wmu sync.Mutex
}

func newTransport(conn *net.UnixConn) *transport {
	return &transport{conn: conn}
}

// writeMessage writes one complete message. fds, if any, are attached to the
// first byte written. The caller keeps ownership of fds (the kernel dups).
func (t *transport) writeMessage(msg []byte, fds []int) error {
	var oob []byte
	if len(fds) > 0 {
		oob = syscall.UnixRights(fds...)
	}
	t.wmu.Lock()
	defer t.wmu.Unlock()
	for len(msg) > 0 {
		n, _, err := t.conn.WriteMsgUnix(msg, oob, nil)
		if err != nil {
			return fmt.Errorf("ei: write: %w", err)
		}
		msg = msg[n:]
		oob = nil // descriptors go out with the first chunk only
	}
	return nil
}

// readMessage blocks until one complete message is buffered and returns its
// header and argument bytes. Any bytes after the message, and any descriptors
// received, stay queued for later calls. A clean close between messages
// returns io.EOF; a close mid-message returns io.ErrUnexpectedEOF.
func (t *transport) readMessage() (header, []byte, error) {
	var scratch [4096]byte
	oobBuf := make([]byte, syscall.CmsgSpace(4*maxFDsPerRead))
	for {
		if len(t.rbuf) >= headerSize {
			h, _ := decodeHeader(t.rbuf)
			if h.Length < headerSize || h.Length > maxMessageSize {
				return header{}, nil, fmt.Errorf("ei: invalid message length %d", h.Length)
			}
			if uint32(len(t.rbuf)) >= h.Length {
				args := append([]byte(nil), t.rbuf[headerSize:h.Length]...)
				t.rbuf = t.rbuf[h.Length:]
				return h, args, nil
			}
		}

		n, oobn, flags, _, err := t.conn.ReadMsgUnix(scratch[:], oobBuf)
		if oobn > 0 {
			if perr := t.queueFDs(oobBuf[:oobn]); perr != nil {
				return header{}, nil, perr
			}
		}
		if flags&syscall.MSG_CTRUNC != 0 {
			return header{}, nil, errors.New("ei: control data truncated; too many descriptors in one read")
		}
		if n > 0 { // n is -1 on error
			t.rbuf = append(t.rbuf, scratch[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(t.rbuf) > 0 {
				return header{}, nil, io.ErrUnexpectedEOF
			}
			return header{}, nil, err
		}
	}
}

func (t *transport) queueFDs(oob []byte) error {
	msgs, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		return fmt.Errorf("ei: parse control message: %w", err)
	}
	t.fdmu.Lock()
	defer t.fdmu.Unlock()
	for i := range msgs {
		fds, err := syscall.ParseUnixRights(&msgs[i])
		if err != nil {
			continue // not SCM_RIGHTS
		}
		t.rfds = append(t.rfds, fds...)
	}
	return nil
}

// popFD claims the oldest received descriptor. The caller owns it.
func (t *transport) popFD() (int, error) {
	t.fdmu.Lock()
	defer t.fdmu.Unlock()
	if len(t.rfds) == 0 {
		return -1, errors.New("ei: message carries an fd argument but no descriptor was received")
	}
	fd := t.rfds[0]
	t.rfds = t.rfds[1:]
	return fd, nil
}

// close closes the socket and any descriptors nobody claimed.
func (t *transport) close() error {
	err := t.conn.Close()
	t.fdmu.Lock()
	defer t.fdmu.Unlock()
	for _, fd := range t.rfds {
		syscall.Close(fd)
	}
	t.rfds = nil
	return err
}
