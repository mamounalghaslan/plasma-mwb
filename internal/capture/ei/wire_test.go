package ei

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"math"
	"net"
	"os"
	"reflect"
	"syscall"
	"testing"
)

// socketpairFDs returns both ends of a connected unix stream socket as raw
// descriptors. The test owns them until it hands them off.
func socketpairFDs(t *testing.T) (int, int) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	return fds[0], fds[1]
}

// unixConn wraps a raw descriptor in a *net.UnixConn and closes the raw
// descriptor (FileConn dups it).
func unixConn(t *testing.T, fd int) *net.UnixConn {
	t.Helper()
	f := os.NewFile(uintptr(fd), "sock")
	conn, err := net.FileConn(f)
	f.Close()
	if err != nil {
		t.Fatalf("FileConn: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn.(*net.UnixConn)
}

func connPair(t *testing.T) (*transport, *transport) {
	t.Helper()
	a, b := socketpairFDs(t)
	ta, tb := newTransport(unixConn(t, a)), newTransport(unixConn(t, b))
	t.Cleanup(func() { ta.close(); tb.close() })
	return ta, tb
}

func TestHeaderRoundTrip(t *testing.T) {
	want := header{Object: 0xff00000000000007, Length: headerSize + 12, Opcode: 3}
	b := encodeHeader(want)
	if len(b) != headerSize {
		t.Fatalf("encoded header is %d bytes, want %d", len(b), headerSize)
	}
	got, err := decodeHeader(b)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("round trip: got %+v, want %+v", got, want)
	}

	msg := marshal(5, 2, make([]byte, 12))
	h, err := decodeHeader(msg)
	if err != nil {
		t.Fatal(err)
	}
	if h.Length != uint32(len(msg)) || h.Length != headerSize+12 {
		t.Errorf("Length = %d, want %d (header included)", h.Length, headerSize+12)
	}

	if _, err := decodeHeader(b[:headerSize-1]); err == nil {
		t.Error("short header decoded without error")
	}
}

func TestEncodeStringPadding(t *testing.T) {
	cases := []struct {
		in      string
		wantLen uint32
		want    []byte
	}{
		{"abc", 4, []byte("abc\x00")},
		{"abcd", 5, []byte("abcd\x00\x00\x00\x00")},
		{"", 1, []byte("\x00\x00\x00\x00")},
	}
	for _, tc := range cases {
		b, fds, err := encodeArgs(tc.in)
		if err != nil || len(fds) != 0 {
			t.Fatalf("encodeArgs(%q): %v %v", tc.in, err, fds)
		}
		if got := binary.NativeEndian.Uint32(b); got != tc.wantLen {
			t.Errorf("%q: length prefix %d, want %d", tc.in, got, tc.wantLen)
		}
		if !bytes.Equal(b[4:], tc.want) {
			t.Errorf("%q: body %q, want %q", tc.in, b[4:], tc.want)
		}
		if len(b)%4 != 0 {
			t.Errorf("%q: total %d not 4-aligned", tc.in, len(b))
		}
	}
	if b, _, _ := encodeArgs("abc"); len(b) != 8 {
		t.Errorf(`"abc" total %d, want 8`, len(b))
	}
	if b, _, _ := encodeArgs("abcd"); len(b) != 12 {
		t.Errorf(`"abcd" total %d, want 12`, len(b))
	}
}

func TestEncodeFloat(t *testing.T) {
	b, _, err := encodeArgs(float32(1.5))
	if err != nil {
		t.Fatal(err)
	}
	var want [4]byte
	binary.NativeEndian.PutUint32(want[:], math.Float32bits(1.5))
	if !bytes.Equal(b, want[:]) {
		t.Errorf("got % x, want % x", b, want)
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	args := []any{uint32(7), int32(-3), uint64(1 << 40), float32(-2.25), "hello", objectID(0xff00000000000002), "", fdArg(11)}
	const sig = "uiUfsnsh"
	b, fds, err := encodeArgs(args...)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fds, []int{11}) {
		t.Errorf("fds = %v, want [11]", fds)
	}
	got, err := decodeArgs(sig, b, func() (int, error) { return 42, nil })
	if err != nil {
		t.Fatal(err)
	}
	want := append([]any(nil), args...)
	want[7] = fdArg(42) // the decoder substitutes the received descriptor
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v\nwant %#v", got, want)
	}
}

func TestDecodeArgsRejectsMalformed(t *testing.T) {
	str := func(n uint32, body string) []byte {
		b := binary.NativeEndian.AppendUint32(nil, n)
		return append(b, body...)
	}
	cases := []struct {
		name string
		sig  string
		data []byte
	}{
		{"truncated uint32", "u", []byte{1, 2}},
		{"trailing bytes", "u", make([]byte, 8)},
		{"string overruns", "s", str(100, "abc\x00")},
		{"string missing NUL", "s", str(4, "abcd")},
		{"string missing pad", "s", str(2, "a\x00")},
		{"unknown signature", "z", nil},
	}
	for _, tc := range cases {
		if _, err := decodeArgs(tc.sig, tc.data, nil); err == nil {
			t.Errorf("%s: decoded without error", tc.name)
		}
	}
}

func TestFDPassing(t *testing.T) {
	a, b := connPair(t)

	var pipe [2]int
	if err := syscall.Pipe2(pipe[:], syscall.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(pipe[0])
	defer syscall.Close(pipe[1])

	args, fds, err := encodeArgs(uint32(1), uint32(4), fdArg(pipe[1]))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.writeMessage(marshal(9, 1, args), fds); err != nil {
		t.Fatal(err)
	}

	h, body, err := b.readMessage()
	if err != nil {
		t.Fatal(err)
	}
	if h.Object != 9 || h.Opcode != 1 || !bytes.Equal(body, args) {
		t.Fatalf("got %+v %x", h, body)
	}
	got, err := decodeArgs("uuh", body, b.popFD)
	if err != nil {
		t.Fatal(err)
	}
	fd := int(got[2].(fdArg))
	defer syscall.Close(fd)
	if fd == pipe[1] {
		t.Error("received fd equals the sender's fd; expected a new descriptor")
	}

	if _, err := syscall.Write(fd, []byte("ok")); err != nil {
		t.Fatalf("write through received fd: %v", err)
	}
	buf := make([]byte, 2)
	if _, err := syscall.Read(pipe[0], buf); err != nil || string(buf) != "ok" {
		t.Fatalf("read from pipe: %q, %v", buf, err)
	}
}

// SOCK_STREAM has no message boundaries, so the fd rides with whichever read
// happens to cover its byte. The decoder must take fds in order, not pin them
// to the read that carried them.
func TestFDQueueSurvivesCoalescedAndSplitReads(t *testing.T) {
	a, b := connPair(t)

	var p1, p2 [2]int
	for _, p := range []*[2]int{&p1, &p2} {
		if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC); err != nil {
			t.Fatal(err)
		}
		defer syscall.Close(p[0])
		defer syscall.Close(p[1])
	}

	m1 := marshal(1, 0, nil)
	m2 := marshal(2, 0, nil)
	// Both fds and both messages' bytes in one write sequence: m1 carries
	// p1, then m2 is split so its fd arrives with the second half.
	if err := a.writeMessage(m1[:headerSize-4], []int{p1[1]}); err != nil {
		t.Fatal(err)
	}
	if err := a.writeMessage(append(append([]byte{}, m1[headerSize-4:]...), m2[:6]...), nil); err != nil {
		t.Fatal(err)
	}
	if err := a.writeMessage(m2[6:], []int{p2[1]}); err != nil {
		t.Fatal(err)
	}

	for i, p := range [][2]int{p1, p2} {
		h, _, err := b.readMessage()
		if err != nil {
			t.Fatal(err)
		}
		if h.Object != uint64(i+1) {
			t.Fatalf("message %d: object %d", i, h.Object)
		}
		fd, err := b.popFD()
		if err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
		syscall.Write(fd, []byte{byte('a' + i)})
		syscall.Close(fd)
		buf := make([]byte, 1)
		syscall.Read(p[0], buf)
		if buf[0] != byte('a'+i) {
			t.Errorf("message %d: fd mapped to the wrong pipe", i)
		}
	}
	if _, err := b.popFD(); err == nil {
		t.Error("popFD on an empty queue succeeded")
	}
}

func TestReadMessageEOF(t *testing.T) {
	a, b := connPair(t)
	a.conn.Close()
	if _, _, err := b.readMessage(); err == nil {
		t.Fatal("expected EOF")
	}

	// EOF in the middle of a message is distinct from a clean close.
	a2, b2 := connPair(t)
	if err := a2.writeMessage(marshal(1, 1, make([]byte, 8))[:10], nil); err != nil {
		t.Fatal(err)
	}
	a2.conn.Close()
	if _, _, err := b2.readMessage(); err == nil || err.Error() == "EOF" {
		t.Fatalf("got %v, want an unexpected-EOF error", err)
	}
}

func TestReadMessageRejectsBadLength(t *testing.T) {
	for _, length := range []uint32{0, headerSize - 1, maxMessageSize + 1} {
		a, b := connPair(t)
		raw := encodeHeader(header{Object: 1, Length: length})
		if err := a.writeMessage(raw, nil); err != nil {
			t.Fatal(err)
		}
		if _, _, err := b.readMessage(); err == nil {
			t.Errorf("length %d accepted", length)
		}
	}
}

// xmlProtocol is just enough of protocol.xml to compare opcode tables.
type xmlProtocol struct {
	Interfaces []struct {
		Name     string  `xml:"name,attr"`
		Version  uint32  `xml:"version,attr"`
		Requests []xmlOp `xml:"request"`
		Events   []xmlOp `xml:"event"`
	} `xml:"interface"`
}

type xmlOp struct {
	Name string `xml:"name,attr"`
	Args []struct {
		Type string `xml:"type,attr"`
	} `xml:"arg"`
}

func (o xmlOp) sig(t *testing.T) string {
	var s []byte
	for _, a := range o.Args {
		switch a.Type {
		case "uint32":
			s = append(s, sigUint32)
		case "int32":
			s = append(s, sigInt32)
		case "uint64":
			s = append(s, sigUint64)
		case "float":
			s = append(s, sigFloat)
		case "string":
			s = append(s, sigString)
		case "fd":
			s = append(s, sigFD)
		case "new_id":
			s = append(s, sigNewID)
		default:
			t.Fatalf("unknown XML arg type %q in %s", a.Type, o.Name)
		}
	}
	return string(s)
}

func TestOpcodesMatchProtocolXML(t *testing.T) {
	raw, err := os.ReadFile("protocol.xml")
	if err != nil {
		t.Fatal(err)
	}
	var proto xmlProtocol
	if err := xml.Unmarshal(raw, &proto); err != nil {
		t.Fatal(err)
	}
	byName := map[string]int{}
	for i, in := range proto.Interfaces {
		byName[in.Name] = i
	}

	check := func(iface, kind string, xmlOps []xmlOp, ours []op) {
		if len(xmlOps) != len(ours) {
			t.Errorf("%s %ss: XML has %d, table has %d", iface, kind, len(xmlOps), len(ours))
			return
		}
		for i, x := range xmlOps {
			if ours[i].name != x.Name || ours[i].sig != x.sig(t) {
				t.Errorf("%s %s opcode %d: table has %s(%q), XML has %s(%q)",
					iface, kind, i, ours[i].name, ours[i].sig, x.Name, x.sig(t))
			}
		}
	}

	names := []string{"ei_handshake"}
	for _, s := range supported {
		names = append(names, s.Name)
		idx, ok := byName[s.Name]
		if !ok {
			t.Errorf("supported interface %s is not in protocol.xml", s.Name)
			continue
		}
		if s.Version > proto.Interfaces[idx].Version {
			t.Errorf("%s: advertising version %d, XML tops out at %d", s.Name, s.Version, proto.Interfaces[idx].Version)
		}
	}
	for _, name := range names {
		idx, ok := byName[name]
		if !ok {
			t.Errorf("%s missing from protocol.xml", name)
			continue
		}
		def, ok := ifaces[name]
		if !ok {
			t.Errorf("%s missing from the opcode table", name)
			continue
		}
		check(name, "request", proto.Interfaces[idx].Requests, def.requests)
		check(name, "event", proto.Interfaces[idx].Events, def.events)
	}
	if _, ok := ifaces["ei_touchscreen"]; ok {
		t.Error("ei_touchscreen must not be in the table; it is not advertised")
	}
}

func TestHandshakeConstantsMatchTable(t *testing.T) {
	hs := ifaces["ei_handshake"]
	for _, c := range []struct {
		ops  []op
		code uint32
		name string
	}{
		{hs.requests, reqHandshakeVersion, "handshake_version"},
		{hs.requests, reqFinish, "finish"},
		{hs.requests, reqContextType, "context_type"},
		{hs.requests, reqName, "name"},
		{hs.requests, reqInterfaceVersion, "interface_version"},
		{hs.events, evHandshakeVersion, "handshake_version"},
		{hs.events, evInterfaceVersion, "interface_version"},
		{hs.events, evConnection, "connection"},
	} {
		if c.ops[c.code].name != c.name {
			t.Errorf("opcode %d is %s, constant says %s", c.code, c.ops[c.code].name, c.name)
		}
	}
}

func TestRequestConstantsMatchTable(t *testing.T) {
	for _, c := range []struct {
		iface string
		code  uint32
		name  string
	}{
		{"ei_seat", reqSeatBind, "bind"},
		{"ei_pingpong", reqPingpongDone, "done"},
	} {
		if got := ifaces[c.iface].requests[c.code].name; got != c.name {
			t.Errorf("%s request %d is %s, constant says %s", c.iface, c.code, got, c.name)
		}
	}
}
