package ei

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
)

// object is a live protocol object. An empty iface marks an id the client
// reserved with newID but has not yet bound to an interface.
type object struct {
	iface   string
	version uint32
}

// message is one received message. Args holds the arguments decoded by the
// signature of the receiving object's interface, with each fd argument
// already claimed from the connection's descriptor queue (the caller owns
// those descriptors). Args is nil when the object or opcode is unknown; the
// undecoded bytes are always available in Raw.
//
// Iface and Version describe the receiving object; Iface is empty when the
// object is unknown. Released is set when the object was once live but has
// since been released or destroyed: the message is decoded as usual (its
// descriptors must still be claimed) but is a late arrival the caller may
// discard.
//
// Decoding happens inside recv, in arrival order, because descriptors are
// matched to fd arguments by order (see transport).
type message struct {
	header
	Raw      []byte
	Args     []any
	Iface    string
	Version  uint32
	Released bool
}

// Client is a receiver-context ei connection. After Dial returns it is
// idle: nothing reads from the socket until the caller calls recv.
//
// send and the object registry are safe for concurrent use. recv must be
// called from one goroutine at a time.
type Client struct {
	t *transport

	mu      sync.Mutex
	objects map[uint64]object
	// released remembers objects that were live until release. Servers may
	// have events in flight for an object when it is destroyed; remembering
	// its interface lets recv decode them (and claim their descriptors)
	// instead of mistaking them for traffic on an unknown object. Server
	// object ids are never reused, so the entries are never stale.
	released map[uint64]object
	nextID   uint64

	// Fixed once Dial returns.
	versions   map[string]uint32
	connection uint64

	closeOnce sync.Once
	closeErr  error

	// Event loop state (see Run). lastSerial is written only by the loop
	// goroutine and is safe to read once Run's channel is closed.
	running    atomic.Bool
	runDone    chan struct{} // closed when the loop goroutine has exited
	lastSerial uint32
}

func newClient(conn *net.UnixConn) *Client {
	return &Client{
		t:        newTransport(conn),
		objects:  map[uint64]object{0: {iface: "ei_handshake", version: handshakeVersion}},
		released: map[uint64]object{},
		nextID:   1,
		versions: map[string]uint32{},
		runDone:  make(chan struct{}),
	}
}

// Dial is DialContext with a background context: it waits as long as the
// server takes. Prefer DialContext where the server may be slow or stuck.
func Dial(fd int, clientName string) (*Client, error) {
	return DialContext(context.Background(), fd, clientName)
}

// DialContext takes ownership of fd (a connected unix stream socket from the
// portal's ConnectToEIS) and completes the handshake as a receiver. On any
// failure the descriptor is closed.
//
// The handshake can block indefinitely (the server may gate the final
// connection event on user interaction), so it is aborted when ctx is done:
// the socket is closed to wake the blocked read and the returned error wraps
// ctx.Err(). No goroutine outlives the call, on success or failure.
//
// Events the server sent right behind the final handshake message stay
// buffered for recv.
func DialContext(ctx context.Context, fd int, clientName string) (*Client, error) {
	f := os.NewFile(uintptr(fd), "ei-socket")
	if f == nil {
		return nil, fmt.Errorf("ei: invalid file descriptor %d", fd)
	}
	// FileConn dups the descriptor; closing f releases the original so
	// exactly one descriptor (the conn's) remains, on success or failure.
	conn, err := net.FileConn(f)
	f.Close()
	if err != nil {
		return nil, fmt.Errorf("ei: wrap descriptor: %w", err)
	}
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		conn.Close()
		return nil, fmt.Errorf("ei: descriptor is a %T, want a unix stream socket", conn)
	}
	c := newClient(uc)
	if err := ctx.Err(); err != nil {
		c.Close()
		return nil, fmt.Errorf("ei: dial: %w", err)
	}

	// Watch ctx for the duration of the handshake. aborted is written by the
	// watcher before it closes the socket and read only after <-watcherDone,
	// so it needs no lock.
	var aborted bool
	stop, watcherDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			aborted = true
			c.Close()
		case <-stop:
		}
	}()
	err = c.handshake(clientName)
	close(stop)
	<-watcherDone

	if aborted {
		// Even if the handshake finished just as ctx fired, the socket is
		// already closed, so the Client would be unusable.
		c.Close()
		return nil, fmt.Errorf("ei: handshake aborted: %w", ctx.Err())
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Close closes the socket. It unblocks a pending recv and is safe to call
// more than once.
func (c *Client) Close() error {
	c.closeOnce.Do(func() { c.closeErr = c.t.close() })
	return c.closeErr
}

// InterfaceVersion returns the version negotiated for an interface during
// the handshake: min(server's maximum, ours). Zero means the server does not
// offer it or we did not advertise it.
func (c *Client) InterfaceVersion(name string) uint32 {
	return c.versions[name]
}

// send encodes and writes one request. Descriptors passed as fdArg stay
// owned by the caller.
func (c *Client) send(object uint64, opcode uint32, args ...any) error {
	data, fds, err := encodeArgs(args...)
	if err != nil {
		return err
	}
	if headerSize+len(data) > maxMessageSize {
		return fmt.Errorf("ei: message of %d bytes exceeds the limit", headerSize+len(data))
	}
	return c.t.writeMessage(marshal(object, opcode, data), fds)
}

// recv blocks for the next message. A message for an unknown object, or with
// an opcode the object's interface does not have, is returned undecoded
// (Args nil) rather than failing here; it is up to the caller to treat that as
// a protocol error, because any descriptors it carried were not claimed.
func (c *Client) recv() (message, error) {
	h, raw, err := c.t.readMessage()
	if err != nil {
		return message{}, err
	}
	msg := message{header: h, Raw: raw}
	obj, released, ok := c.resolve(h.Object)
	if !ok {
		return msg, nil
	}
	msg.Iface, msg.Version, msg.Released = obj.iface, obj.version, released
	sig, ok := eventSig(obj.iface, h.Opcode)
	if !ok {
		return msg, nil
	}
	msg.Args, err = decodeArgs(sig, raw, c.t.popFD)
	if err != nil {
		return message{}, fmt.Errorf("ei: %s event %d on object %#x: %w", obj.iface, h.Opcode, h.Object, err)
	}
	return msg, nil
}

// newID reserves the next client-side object id. Ids start at 1 and never
// collide with an id the server has registered.
func (c *Client) newID() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		id := c.nextID
		c.nextID++
		if _, used := c.objects[id]; !used && id != 0 {
			c.objects[id] = object{} // reserved, interface not yet known
			return id
		}
	}
}

// register records the interface of an object so its events can be decoded.
// It accepts an id reserved by newID (binding its interface) or a fresh
// server-allocated id; it rejects 0, an id already bound, and an unreserved
// id inside the range the client allocates from.
func (c *Client) register(id uint64, iface string, version uint32) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id == 0 {
		return errors.New("ei: object id 0 is the handshake object")
	}
	if _, known := ifaces[iface]; !known {
		return fmt.Errorf("ei: unknown interface %q", iface)
	}
	cur, exists := c.objects[id]
	switch {
	case exists && cur.iface != "":
		return fmt.Errorf("ei: object id %#x is already in use by %s", id, cur.iface)
	case !exists && id < c.nextID:
		return fmt.Errorf("ei: object id %#x lies in the client-allocated range", id)
	}
	c.objects[id] = object{iface: iface, version: version}
	delete(c.released, id)
	return nil
}

func (c *Client) lookup(id uint64) (object, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o, ok := c.objects[id]
	return o, ok && o.iface != ""
}

// resolve finds the interface of an object that is live or was released.
func (c *Client) resolve(id uint64) (o object, released, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if o, ok := c.objects[id]; ok && o.iface != "" {
		return o, false, true
	}
	o, ok = c.released[id]
	return o, ok, ok
}

// release forgets an object, for example after its destroyed event. Late
// events for it stay decodable (see Client.released). The handshake object is
// not remembered: nothing may follow its connection event.
func (c *Client) release(id uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if o, ok := c.objects[id]; ok && o.iface != "" && id != 0 {
		c.released[id] = o
	}
	delete(c.objects, id)
}

// handshake runs the receiver-context handshake. See the ei_handshake
// interface in protocol.xml: the server speaks first, the client sends its
// version, name, context type and interface versions, then finish, and the
// server answers with interface_version events and a final connection event.
func (c *Client) handshake(clientName string) error {
	h, err := c.recvHandshake()
	if err != nil {
		return err
	}
	if h.Opcode != evHandshakeVersion {
		return fmt.Errorf("ei: handshake: expected handshake_version, got event %d", h.Opcode)
	}
	serverVersion := h.Args[0].(uint32)

	sends := []struct {
		opcode uint32
		args   []any
	}{
		{reqHandshakeVersion, []any{min(serverVersion, handshakeVersion)}},
		{reqName, []any{clientName}},
		{reqContextType, []any{contextReceiver}},
	}
	for _, s := range supported {
		sends = append(sends, struct {
			opcode uint32
			args   []any
		}{reqInterfaceVersion, []any{s.Name, s.Version}})
	}
	sends = append(sends, struct {
		opcode uint32
		args   []any
	}{reqFinish, nil})
	for _, s := range sends {
		if err := c.send(0, s.opcode, s.args...); err != nil {
			return fmt.Errorf("ei: handshake: %w", err)
		}
	}

	ours := map[string]uint32{}
	for _, s := range supported {
		ours[s.Name] = s.Version
	}
	for {
		m, err := c.recvHandshake()
		if err != nil {
			return err
		}
		switch m.Opcode {
		case evInterfaceVersion:
			name, version := m.Args[0].(string), m.Args[1].(uint32)
			if mine, ok := ours[name]; ok {
				c.versions[name] = min(version, mine)
			}
		case evConnection:
			id, version := uint64(m.Args[1].(objectID)), m.Args[2].(uint32)
			// The handshake object is destroyed by the server at this point.
			c.release(0)
			if err := c.register(id, "ei_connection", min(version, c.versions["ei_connection"])); err != nil {
				return fmt.Errorf("ei: handshake: connection object: %w", err)
			}
			if c.versions["ei_connection"] == 0 {
				return errors.New("ei: handshake: server did not offer ei_connection")
			}
			c.connection = id
			return nil
		default:
			return fmt.Errorf("ei: handshake: unexpected event %d", m.Opcode)
		}
	}
}

// recvHandshake reads one message and requires it to be a decoded event on
// the handshake object.
func (c *Client) recvHandshake() (message, error) {
	m, err := c.recv()
	if err != nil {
		return message{}, fmt.Errorf("ei: handshake: %w", err)
	}
	if m.Object != 0 {
		return message{}, fmt.Errorf("ei: handshake: message for object %#x before the connection was established", m.Object)
	}
	if m.Args == nil {
		return message{}, fmt.Errorf("ei: handshake: unknown event %d", m.Opcode)
	}
	return m, nil
}
