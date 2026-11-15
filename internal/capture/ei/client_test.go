package ei

import (
	"context"
	"errors"
	"io"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

const serverIDBase = 0xff00000000000000

// fakeServer is the EIS half of a socketpair. It speaks through the same
// codec as the client, so a wire bug shows up as a handshake failure.
type fakeServer struct {
	t  *testing.T
	tr *transport
}

func newFakeServer(t *testing.T) (*fakeServer, int) {
	t.Helper()
	clientFD, serverFD := socketpairFDs(t)
	tr := newTransport(unixConn(t, serverFD))
	t.Cleanup(func() { tr.close() })
	return &fakeServer{t: t, tr: tr}, clientFD
}

func (s *fakeServer) frame(object uint64, opcode uint32, args ...any) []byte {
	data, _, err := encodeArgs(args...)
	if err != nil {
		s.t.Errorf("fake server encode: %v", err)
	}
	return marshal(object, opcode, data)
}

func (s *fakeServer) send(object uint64, opcode uint32, args ...any) {
	if err := s.tr.writeMessage(s.frame(object, opcode, args...), nil); err != nil {
		s.t.Errorf("fake server write: %v", err)
	}
}

// request is one decoded client request.
type request struct {
	Object uint64
	Opcode uint32
	Args   []any
}

// readHandshakeRequests reads client requests on object 0 up to and
// including finish.
func (s *fakeServer) readHandshakeRequests() ([]request, error) {
	var reqs []request
	for {
		h, body, err := s.tr.readMessage()
		if err != nil {
			return reqs, err
		}
		if h.Object != 0 || int(h.Opcode) >= len(ifaces["ei_handshake"].requests) {
			return reqs, errors.New("unexpected request")
		}
		args, err := decodeArgs(ifaces["ei_handshake"].requests[h.Opcode].sig, body, s.tr.popFD)
		if err != nil {
			return reqs, err
		}
		reqs = append(reqs, request{h.Object, h.Opcode, args})
		if h.Opcode == reqFinish {
			return reqs, nil
		}
	}
}

func TestHandshakeAsReceiver(t *testing.T) {
	srv, fd := newFakeServer(t)

	// KWin offers newer versions than we speak, and touch we must ignore.
	offered := []ifaceVersion{
		{"ei_connection", 1}, {"ei_callback", 1}, {"ei_pingpong", 1},
		{"ei_seat", 2}, {"ei_device", 3}, {"ei_pointer", 1},
		{"ei_pointer_absolute", 1}, {"ei_scroll", 1}, {"ei_button", 1},
		{"ei_keyboard", 1}, {"ei_touchscreen", 2},
	}
	connID := uint64(serverIDBase + 1)

	done := make(chan []request, 1)
	go func() {
		defer close(done)
		srv.send(0, evHandshakeVersion, uint32(1))
		reqs, err := srv.readHandshakeRequests()
		if err != nil {
			t.Errorf("server: %v", err)
			return
		}
		for _, o := range offered {
			srv.send(0, evInterfaceVersion, o.Name, o.Version)
		}
		srv.send(0, evConnection, uint32(77), objectID(connID), uint32(1))
		done <- reqs
	}()

	c, err := Dial(fd, "plasma-mwb")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()
	reqs := <-done

	// Request order: handshake_version first, finish last.
	if len(reqs) < 4 || reqs[0].Opcode != reqHandshakeVersion || reqs[len(reqs)-1].Opcode != reqFinish {
		t.Fatalf("unexpected request sequence: %+v", reqs)
	}
	if v := reqs[0].Args[0]; v != uint32(1) {
		t.Errorf("handshake_version = %v, want 1", v)
	}
	var contextTypes []uint32
	var names []string
	advertised := map[string]uint32{}
	for _, r := range reqs[1 : len(reqs)-1] {
		switch r.Opcode {
		case reqContextType:
			contextTypes = append(contextTypes, r.Args[0].(uint32))
		case reqName:
			names = append(names, r.Args[0].(string))
		case reqInterfaceVersion:
			n := r.Args[0].(string)
			if _, dup := advertised[n]; dup {
				t.Errorf("interface_version sent twice for %s", n)
			}
			advertised[n] = r.Args[1].(uint32)
		default:
			t.Errorf("unexpected handshake request opcode %d", r.Opcode)
		}
	}
	if !reflect.DeepEqual(contextTypes, []uint32{contextReceiver}) {
		t.Errorf("context_type requests = %v, want [receiver=%d]", contextTypes, contextReceiver)
	}
	if !reflect.DeepEqual(names, []string{"plasma-mwb"}) {
		t.Errorf("name requests = %v", names)
	}
	wantAdv := map[string]uint32{}
	for _, s := range supported {
		wantAdv[s.Name] = s.Version
	}
	if !reflect.DeepEqual(advertised, wantAdv) {
		t.Errorf("advertised %v, want %v", advertised, wantAdv)
	}
	if _, ok := advertised["ei_touchscreen"]; ok {
		t.Error("ei_touchscreen must not be advertised")
	}

	// Negotiated = min(server, ours); unadvertised interfaces stay 0.
	for name, want := range map[string]uint32{
		"ei_pointer": 1, "ei_keyboard": 1, "ei_seat": 1, "ei_device": 2,
		"ei_connection": 1, "ei_touchscreen": 0, "ei_text": 0,
	} {
		if got := c.InterfaceVersion(name); got != want {
			t.Errorf("InterfaceVersion(%s) = %d, want %d", name, got, want)
		}
	}
	if c.connection != connID {
		t.Errorf("connection id = %#x, want %#x", c.connection, connID)
	}
}

func TestHandshakeOmittedInterfaceIsZero(t *testing.T) {
	srv, fd := newFakeServer(t)
	go func() {
		srv.send(0, evHandshakeVersion, uint32(1))
		if _, err := srv.readHandshakeRequests(); err != nil {
			t.Errorf("server: %v", err)
			return
		}
		srv.send(0, evInterfaceVersion, "ei_connection", uint32(1))
		srv.send(0, evConnection, uint32(1), objectID(serverIDBase+1), uint32(1))
	}()
	c, err := Dial(fd, "x")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got := c.InterfaceVersion("ei_pointer"); got != 0 {
		t.Errorf("ei_pointer = %d, want 0 (server did not offer it)", got)
	}
}

func TestHandshakeRejectsSenderContext(t *testing.T) {
	srv, fd := newFakeServer(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.send(0, evHandshakeVersion, uint32(1))
		if _, err := srv.readHandshakeRequests(); err != nil {
			t.Errorf("server: %v", err)
		}
		srv.tr.close() // refuse: disconnect before sending connection
	}()
	c, err := Dial(fd, "plasma-mwb")
	if err == nil {
		c.Close()
		t.Fatal("Dial succeeded against a server that disconnected")
	}
	<-done
}

// Whatever the failure, Dial owns the descriptor and must release it: the
// server sees EOF once the client side is gone.
func TestDialClosesFDOnFailure(t *testing.T) {
	cases := map[string]func(srv *fakeServer){
		"unknown opcode": func(srv *fakeServer) { srv.send(0, 99) },
		"wrong object":   func(srv *fakeServer) { srv.send(5, evHandshakeVersion, uint32(1)) },
		"bad arguments": func(srv *fakeServer) {
			srv.tr.writeMessage(marshal(0, evHandshakeVersion, []byte{1}), nil)
		},
		"connection id of zero": func(srv *fakeServer) {
			srv.send(0, evHandshakeVersion, uint32(1))
			srv.send(0, evConnection, uint32(1), objectID(0), uint32(1))
		},
	}
	for name, misbehave := range cases {
		t.Run(name, func(t *testing.T) {
			srv, fd := newFakeServer(t)
			eof := make(chan error, 1)
			go func() {
				// The client may fail before or after sending requests.
				misbehave(srv)
				srv.tr.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				for {
					if _, _, err := srv.tr.readMessage(); err != nil {
						eof <- err
						return
					}
				}
			}()
			if c, err := Dial(fd, "x"); err == nil {
				c.Close()
				t.Fatal("Dial succeeded")
			}
			if err := <-eof; !errors.Is(err, io.EOF) {
				t.Errorf("server read ended with %v, want EOF (client fd not closed)", err)
			}
		})
	}
}

func TestDialInvalidFD(t *testing.T) {
	if c, err := Dial(-1, "x"); err == nil {
		c.Close()
		t.Error("Dial(-1) succeeded")
	}
	// A descriptor that is not a socket is closed and rejected.
	var p [2]int
	if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(p[1])
	if c, err := Dial(p[0], "x"); err == nil {
		c.Close()
		t.Error("Dial on a pipe succeeded")
	}
	if err := syscall.Fstat(p[0], &syscall.Stat_t{}); err != syscall.EBADF {
		t.Errorf("pipe fd still open after failed Dial: %v", err)
	}
}

// KWin sends the seat right behind the connection event, often in the same
// write. Dial must not eat it.
func TestDialLeavesBufferedEventsForRecv(t *testing.T) {
	srv, fd := newFakeServer(t)
	connID := uint64(serverIDBase + 1)
	seatID := uint64(serverIDBase + 2)
	go func() {
		srv.send(0, evHandshakeVersion, uint32(1))
		if _, err := srv.readHandshakeRequests(); err != nil {
			t.Errorf("server: %v", err)
			return
		}
		srv.send(0, evInterfaceVersion, "ei_connection", uint32(1))
		both := append(srv.frame(0, evConnection, uint32(1), objectID(connID), uint32(1)),
			srv.frame(connID, 1 /* seat */, objectID(seatID), uint32(1))...)
		if err := srv.tr.writeMessage(both, nil); err != nil {
			t.Errorf("server write: %v", err)
		}
	}()

	c, err := Dial(fd, "x")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	msg, err := c.recv()
	if err != nil {
		t.Fatalf("recv after Dial: %v", err)
	}
	if msg.Object != connID || msg.Opcode != 1 {
		t.Fatalf("got object %#x opcode %d, want the seat event on the connection", msg.Object, msg.Opcode)
	}
	want := []any{objectID(seatID), uint32(1)}
	if !reflect.DeepEqual(msg.Args, want) {
		t.Errorf("args = %#v, want %#v", msg.Args, want)
	}
}

// connected returns a Client that skipped the handshake, plus the server end,
// for exercising send/recv directly.
func connected(t *testing.T) (*Client, *fakeServer) {
	t.Helper()
	srv, fd := newFakeServer(t)
	f := unixConn(t, fd)
	c := newClient(f)
	t.Cleanup(func() { c.Close() })
	return c, srv
}

func TestSendEncodesRequest(t *testing.T) {
	c, srv := connected(t)
	if err := c.send(3, 1, uint64(5), "hi"); err != nil {
		t.Fatal(err)
	}
	h, body, err := srv.tr.readMessage()
	if err != nil {
		t.Fatal(err)
	}
	want := srv.frame(3, 1, uint64(5), "hi")
	got := marshal(h.Object, h.Opcode, body)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got % x, want % x", got, want)
	}
	if err := c.send(3, 1, 42); err == nil {
		t.Error("send accepted an int argument")
	}
}

func TestRecvDecodesBySignatureWithFD(t *testing.T) {
	c, srv := connected(t)
	if err := c.register(serverIDBase+9, "ei_keyboard", 1); err != nil {
		t.Fatal(err)
	}

	var p [2]int
	if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(p[0])
	defer syscall.Close(p[1])

	// keymap (opcode 1) carries an fd, then a key event follows in the same
	// write: fd and bytes are matched up by order, not by read.
	keymap, fds, _ := encodeArgs(uint32(1), uint32(10), fdArg(p[1]))
	key, _, _ := encodeArgs(uint32(30), uint32(1))
	both := append(marshal(serverIDBase+9, 1, keymap), marshal(serverIDBase+9, 2, key)...)
	if err := srv.tr.writeMessage(both, fds); err != nil {
		t.Fatal(err)
	}

	m, err := c.recv()
	if err != nil {
		t.Fatal(err)
	}
	fd := int(m.Args[2].(fdArg))
	defer syscall.Close(fd)
	if _, err := syscall.Write(fd, []byte("k")); err != nil {
		t.Fatalf("keymap fd unusable: %v", err)
	}
	buf := make([]byte, 1)
	if _, err := syscall.Read(p[0], buf); err != nil || buf[0] != 'k' {
		t.Fatalf("pipe read: %v %q", err, buf)
	}

	m, err = c.recv()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m.Args, []any{uint32(30), uint32(1)}) {
		t.Errorf("key args = %#v", m.Args)
	}
}

// An event for an object we do not know (for example, one we just released)
// is not a protocol failure; recv hands it up undecoded.
func TestRecvUnknownObjectIsUndecoded(t *testing.T) {
	c, srv := connected(t)
	srv.send(serverIDBase+50, 7, uint32(1))
	m, err := c.recv()
	if err != nil {
		t.Fatal(err)
	}
	if m.Args != nil || m.Object != serverIDBase+50 || len(m.Raw) != 4 {
		t.Errorf("got %+v", m)
	}
}

func TestRecvMalformedArgsIsError(t *testing.T) {
	c, srv := connected(t)
	if err := c.register(serverIDBase+9, "ei_keyboard", 1); err != nil {
		t.Fatal(err)
	}
	srv.tr.writeMessage(marshal(serverIDBase+9, 2, []byte{1, 2, 3, 4}), nil) // key needs 8 bytes
	if _, err := c.recv(); err == nil {
		t.Error("truncated key event decoded without error")
	}
}

func TestNewIDAndRegistry(t *testing.T) {
	c, _ := connected(t)
	a, b := c.newID(), c.newID()
	if a != 1 || b != 2 {
		t.Errorf("first ids = %d, %d; want 1, 2", a, b)
	}

	if err := c.register(0, "ei_seat", 1); err == nil {
		t.Error("registered id 0")
	}
	if err := c.register(1<<20, "ei_seat", 1); err != nil {
		t.Errorf("fresh id rejected: %v", err)
	}
	if err := c.register(a, "ei_callback", 1); err != nil {
		t.Errorf("binding a reserved client id: %v", err)
	}
	if err := c.register(a, "ei_seat", 1); err == nil {
		t.Error("rebound an id that already has an interface")
	}
	if err := c.register(b+100, "ei_nonsense", 1); err == nil {
		t.Error("registered an unknown interface")
	}
	if err := c.register(serverIDBase+1, "ei_seat", 1); err != nil {
		t.Fatal(err)
	}
	if err := c.register(serverIDBase+1, "ei_device", 1); err == nil {
		t.Error("registered the same server id twice")
	}

	// The allocator never hands out an id the server already uses.
	c.mu.Lock()
	c.nextID = serverIDBase + 1
	c.mu.Unlock()
	if got := c.newID(); got != serverIDBase+2 {
		t.Errorf("newID collided with a server id: got %#x", got)
	}

	c.release(serverIDBase + 1)
	if _, ok := c.lookup(serverIDBase + 1); ok {
		t.Error("released object still registered")
	}
}

func TestCloseIsIdempotentAndUnblocksRecv(t *testing.T) {
	c, _ := connected(t)
	errc := make(chan error, 1)
	go func() { _, err := c.recv(); errc <- err }()
	time.Sleep(20 * time.Millisecond) // let recv block
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-errc:
		if err == nil {
			t.Error("recv returned nil after Close")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recv still blocked after Close")
	}
	if err := c.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestSupportedListIsStable(t *testing.T) {
	var names []string
	for _, s := range supported {
		names = append(names, s.Name)
	}
	sort.Strings(names)
	want := []string{"ei_button", "ei_callback", "ei_connection", "ei_device", "ei_keyboard",
		"ei_pingpong", "ei_pointer", "ei_pointer_absolute", "ei_scroll", "ei_seat"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("supported = %v", names)
	}
}

func TestDialContextAbortsStuckHandshake(t *testing.T) {
	cases := map[string]struct {
		ctx  func() (context.Context, context.CancelFunc)
		want error
	}{
		"timeout": {
			func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 100*time.Millisecond)
			},
			context.DeadlineExceeded,
		},
		"cancel": {
			func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(100*time.Millisecond, cancel)
				return ctx, cancel
			},
			context.Canceled,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv, fd := newFakeServer(t)
			eof := make(chan error, 1)
			go func() {
				// Speak the first half of the handshake, then go silent
				// (as a server waiting on user interaction would).
				srv.send(0, evHandshakeVersion, uint32(1))
				srv.tr.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				for {
					if _, _, err := srv.tr.readMessage(); err != nil {
						eof <- err
						return
					}
				}
			}()

			ctx, cancel := tc.ctx()
			defer cancel()
			start := time.Now()
			c, err := DialContext(ctx, fd, "x")
			if err == nil {
				c.Close()
				t.Fatal("DialContext succeeded against a silent server")
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want one wrapping %v", err, tc.want)
			}
			if d := time.Since(start); d > 3*time.Second {
				t.Errorf("DialContext took %v to abort", d)
			}
			if err := <-eof; !errors.Is(err, io.EOF) {
				t.Errorf("server read ended with %v, want EOF (client fd not closed)", err)
			}
			if watcherRunning() {
				t.Error("ctx watcher goroutine still running after DialContext returned")
			}
		})
	}
}

func TestDialContextAlreadyCancelled(t *testing.T) {
	srv, fd := newFakeServer(t)
	_ = srv
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if c, err := DialContext(ctx, fd, "x"); !errors.Is(err, context.Canceled) {
		if c != nil {
			c.Close()
		}
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestDialContextSuccessLeavesNoWatcher(t *testing.T) {
	srv, fd := newFakeServer(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.send(0, evHandshakeVersion, uint32(1))
		if _, err := srv.readHandshakeRequests(); err != nil {
			t.Errorf("server: %v", err)
			return
		}
		srv.send(0, evInterfaceVersion, "ei_connection", uint32(1))
		srv.send(0, evConnection, uint32(1), objectID(serverIDBase+1), uint32(1))
	}()

	ctx, cancel := context.WithCancel(context.Background())
	c, err := DialContext(ctx, fd, "x")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	<-done
	if watcherRunning() {
		t.Error("ctx watcher goroutine still running after a successful DialContext")
	}

	// Cancelling afterwards must not tear down the established connection.
	cancel()
	time.Sleep(20 * time.Millisecond)
	if err := c.send(c.connection, 0, objectID(c.newID()), uint32(1)); err != nil {
		t.Errorf("send after cancel: %v", err)
	}
}

// watcherRunning reports whether DialContext's ctx-watcher goroutine exists.
func watcherRunning() bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	return strings.Contains(string(buf), "ei.DialContext.func")
}
