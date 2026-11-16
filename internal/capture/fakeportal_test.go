package capture

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
)

// busConfig is the whole configuration of the private test bus.
//
// It must stay minimal. A stock "--session" config pulls in the system's D-Bus
// service directories, and then any call to a well-known name on the private
// bus can auto-launch the real desktop's services: the real
// xdg-desktop-portal-kde, which popped a consent dialog on the user's screen.
// There is deliberately no <servicedir>, <standard_session_servicedirs/> or
// <include>, so nothing on this bus is activatable.
const busConfig = `<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN"
 "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig>
  <type>session</type>
  <listen>unix:dir=%s</listen>
  <auth>EXTERNAL</auth>
  <policy context="default">
    <allow send_destination="*" eavesdrop="true"/>
    <allow eavesdrop="true"/>
    <allow own="*"/>
    <allow user="*"/>
  </policy>
</busconfig>
`

// scrubbedEnv is the environment minus everything that could connect a
// process started by the test to the user's desktop or session bus.
func scrubbedEnv() []string {
	drop := map[string]bool{
		"WAYLAND_DISPLAY":          true,
		"DISPLAY":                  true,
		"DBUS_SESSION_BUS_ADDRESS": true,
		"XDG_CURRENT_DESKTOP":      true,
	}
	var env []string
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); !drop[name] {
			env = append(env, kv)
		}
	}
	return env
}

// startBus runs a private dbus-daemon and returns its address, skipping the
// test if the binary is not installed. The daemon is killed and reaped when
// the test ends, so nothing outlives it. See busConfig for why the config is
// hand-written.
func startBus(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon not installed")
	}
	dir := t.TempDir()
	conf := filepath.Join(dir, "bus.conf")
	if err := os.WriteFile(conf, []byte(fmt.Sprintf(busConfig, dir)), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "--config-file="+conf, "--nofork", "--print-address")
	cmd.Env = scrubbedEnv()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start dbus-daemon: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || len(addr) < 2 {
		t.Fatalf("read dbus-daemon address: %q, %v", addr, err)
	}
	return addr[:len(addr)-1]
}

func dial(t *testing.T, addr string) *dbus.Conn {
	t.Helper()
	c, err := dbus.Connect(addr)
	if err != nil {
		t.Fatalf("connect to private bus: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// fakePortal exports org.freedesktop.portal.Desktop on a private bus exactly
// as the InputCapture, Request and Session XML describe it: CreateSession2
// replies directly, Start/GetZones/SetPointerBarriers/CreateSession answer
// through Request.Response on the path built from the caller's handle_token,
// and the session signals go out on the portal object with the session handle
// as their first argument.
//
// Only the D-Bus methods are exported (capitalised); godbus would expose any
// other exported method.
type fakePortal struct {
	conn *dbus.Conn

	mu sync.Mutex
	// behaviour, set before Open
	responseCode    uint32 // for Start and CreateSession
	restoreTokenOut string
	zones           []Zone
	zoneSet         uint32
	failedBarriers  []uint32
	hold            bool // never answer requests
	eisServer       int  // our end of the socketpair behind ConnectToEIS
	eisClient       int  // the end handed to the caller

	// recordings
	calls          []string
	handleTokens   []string
	sessionTokens  []string
	startOpts      map[string]dbus.Variant
	createOpts     map[string]dbus.Variant
	barriers       []map[string]dbus.Variant
	barrierZoneSet uint32
	releaseOpts    map[string]dbus.Variant
	sessionCloses  int
	requestCloses  []dbus.ObjectPath
	handle         dbus.ObjectPath
	senders        []string
}

func newFakePortal(t *testing.T, addr string, version uint32) *fakePortal {
	t.Helper()
	conn := dial(t, addr)
	f := &fakePortal{conn: conn, zoneSet: 5, restoreTokenOut: "fresh-token"}

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.eisServer, f.eisClient = fds[0], fds[1]
	t.Cleanup(func() {
		_ = syscall.Close(f.eisServer)
		_ = syscall.Close(f.eisClient)
	})

	if err := conn.Export(f, portalPath, ifaceCapture); err != nil {
		t.Fatal(err)
	}
	_, err = prop.Export(conn, portalPath, map[string]map[string]*prop.Prop{ifaceCapture: {
		"version":               {Value: version, Writable: false, Emit: prop.EmitFalse},
		"SupportedCapabilities": {Value: uint32(7), Writable: false, Emit: prop.EmitFalse},
	}})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := conn.RequestName(portalName, dbus.NameFlagDoNotQueue)
	if err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("own %s: %v, %v", portalName, reply, err)
	}
	return f
}

func (f *fakePortal) record(call string, sender dbus.Sender) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	f.senders = append(f.senders, string(sender))
}

func (f *fakePortal) called(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == name {
			n++
		}
	}
	return n
}

// set and get run fn under the lock the handlers take, so tests can read and
// write the fake's state while portal calls are in flight.
func (f *fakePortal) set(fn func(f *fakePortal)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func get[T any](f *fakePortal, fn func(f *fakePortal) T) T {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fn(f)
}

func (f *fakePortal) callOrder() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// respond answers a Request-pattern call and returns the request handle.
func (f *fakePortal) respond(sender dbus.Sender, opts map[string]dbus.Variant, code uint32, results map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	tok, _ := opts["handle_token"].Value().(string)
	if tok == "" {
		return "", dbus.MakeFailedError(fmt.Errorf("missing handle_token"))
	}
	path := dbus.ObjectPath(fmt.Sprintf("%s/request/%s/%s", portalPath,
		replaceDots(string(sender)[1:]), tok))

	f.mu.Lock()
	f.handleTokens = append(f.handleTokens, tok)
	hold := f.hold
	f.mu.Unlock()

	if hold {
		_ = f.conn.Export(&fakeRequest{f, path}, path, ifaceRequest)
		return path, nil
	}
	// Emitted before the method reply leaves, which is the ordering that
	// breaks clients that subscribe after calling.
	if err := f.conn.Emit(path, ifaceRequest+".Response", code, results); err != nil {
		return "", dbus.MakeFailedError(err)
	}
	return path, nil
}

func replaceDots(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c == '.' {
			b[i] = '_'
		}
	}
	return string(b)
}

func (f *fakePortal) newSession(sender dbus.Sender, token string) dbus.ObjectPath {
	path := dbus.ObjectPath(fmt.Sprintf("%s/session/%s/%s", portalPath,
		replaceDots(string(sender)[1:]), token))
	_ = f.conn.Export(&fakeSession{f}, path, ifaceSession)
	f.mu.Lock()
	f.handle = path
	f.sessionTokens = append(f.sessionTokens, token)
	f.mu.Unlock()
	return path
}

func (f *fakePortal) CreateSession2(sender dbus.Sender, opts map[string]dbus.Variant) (map[string]dbus.Variant, *dbus.Error) {
	f.record("CreateSession2", sender)
	f.mu.Lock()
	f.createOpts = opts
	f.mu.Unlock()
	tok, _ := opts["session_handle_token"].Value().(string)
	return map[string]dbus.Variant{"session_handle": dbus.MakeVariant(f.newSession(sender, tok))}, nil
}

func (f *fakePortal) CreateSession(sender dbus.Sender, parent string, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	f.record("CreateSession", sender)
	f.mu.Lock()
	f.createOpts = opts
	code := f.responseCode
	f.mu.Unlock()
	tok, _ := opts["session_handle_token"].Value().(string)
	h := f.newSession(sender, tok)
	return f.respond(sender, opts, code, map[string]dbus.Variant{
		"session_handle": dbus.MakeVariant(h),
		"capabilities":   dbus.MakeVariant(uint32(3)),
	})
}

func (f *fakePortal) Start(sender dbus.Sender, session dbus.ObjectPath, parent string, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	f.record("Start", sender)
	f.mu.Lock()
	f.startOpts = opts
	code, rt := f.responseCode, f.restoreTokenOut
	f.mu.Unlock()
	return f.respond(sender, opts, code, map[string]dbus.Variant{
		"capabilities":      dbus.MakeVariant(uint32(3)),
		"clipboard_enabled": dbus.MakeVariant(false),
		"restore_token":     dbus.MakeVariant(rt),
	})
}

func (f *fakePortal) GetZones(sender dbus.Sender, session dbus.ObjectPath, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	f.record("GetZones", sender)
	f.mu.Lock()
	zones, set := f.zones, f.zoneSet
	f.mu.Unlock()
	// a(uuii): width, height, x, y.
	type wire struct {
		W, H uint32
		X, Y int32
	}
	list := make([]wire, 0, len(zones))
	for _, z := range zones {
		list = append(list, wire{z.W, z.H, z.X, z.Y})
	}
	return f.respond(sender, opts, 0, map[string]dbus.Variant{
		"zones":    dbus.MakeVariant(list),
		"zone_set": dbus.MakeVariant(set),
	})
}

func (f *fakePortal) SetPointerBarriers(sender dbus.Sender, session dbus.ObjectPath, opts map[string]dbus.Variant, barriers []map[string]dbus.Variant, zoneSet uint32) (dbus.ObjectPath, *dbus.Error) {
	f.record("SetPointerBarriers", sender)
	f.mu.Lock()
	f.barriers = barriers
	f.barrierZoneSet = zoneSet
	failed := append([]uint32{}, f.failedBarriers...)
	f.mu.Unlock()
	return f.respond(sender, opts, 0, map[string]dbus.Variant{
		"failed_barriers": dbus.MakeVariant(failed),
	})
}

func (f *fakePortal) Enable(sender dbus.Sender, session dbus.ObjectPath, opts map[string]dbus.Variant) *dbus.Error {
	f.record("Enable", sender)
	return nil
}

func (f *fakePortal) Disable(sender dbus.Sender, session dbus.ObjectPath, opts map[string]dbus.Variant) *dbus.Error {
	f.record("Disable", sender)
	return nil
}

func (f *fakePortal) Release(sender dbus.Sender, session dbus.ObjectPath, opts map[string]dbus.Variant) *dbus.Error {
	f.record("Release", sender)
	f.mu.Lock()
	f.releaseOpts = opts
	f.mu.Unlock()
	return nil
}

func (f *fakePortal) ConnectToEIS(sender dbus.Sender, session dbus.ObjectPath, opts map[string]dbus.Variant) (dbus.UnixFD, *dbus.Error) {
	f.record("ConnectToEIS", sender)
	return dbus.UnixFD(f.eisClient), nil
}

// emit sends an InputCapture signal on the portal object for session.
func (f *fakePortal) emit(t *testing.T, session dbus.ObjectPath, member string, opts map[string]dbus.Variant) {
	t.Helper()
	if opts == nil {
		opts = map[string]dbus.Variant{}
	}
	if err := f.conn.Emit(portalPath, ifaceCapture+"."+member, session, opts); err != nil {
		t.Fatalf("emit %s: %v", member, err)
	}
}

// closeFromPortal emits Session.Closed, as the portal does when it ends a
// session itself.
func (f *fakePortal) closeFromPortal(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	h := f.handle
	f.mu.Unlock()
	if err := f.conn.Emit(h, ifaceSession+".Closed", map[string]dbus.Variant{}); err != nil {
		t.Fatal(err)
	}
}

func (f *fakePortal) sessionHandle() dbus.ObjectPath {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.handle
}

type fakeSession struct{ f *fakePortal }

func (s *fakeSession) Close() *dbus.Error {
	s.f.mu.Lock()
	s.f.sessionCloses++
	s.f.mu.Unlock()
	return nil
}

type fakeRequest struct {
	f    *fakePortal
	path dbus.ObjectPath
}

func (r *fakeRequest) Close() *dbus.Error {
	r.f.mu.Lock()
	r.f.requestCloses = append(r.f.requestCloses, r.path)
	r.f.mu.Unlock()
	return nil
}

// monitor records the method calls the client sends, as they appear on the
// wire. A handler on the fake sees arguments after godbus has decoded them,
// which loses the signature of variants (a struct arrives as "av"), so wire
// signatures are checked here instead.
type monitor struct {
	mu    sync.Mutex
	calls []*dbus.Message
}

func newMonitor(t *testing.T, addr string) *monitor {
	t.Helper()
	conn := dial(t, addr)
	m := &monitor{}
	ch := make(chan *dbus.Message, 256)
	conn.Eavesdrop(ch)

	// Once eavesdropping, godbus hands every message to ch, including the
	// reply to BecomeMonitor itself, so the call is made asynchronously and
	// its reply awaited on ch.
	ready := make(chan error, 1)
	go func() {
		first := true
		for msg := range ch {
			if first && msg.Type != dbus.TypeMethodCall {
				first = false
				if msg.Type == dbus.TypeError {
					ready <- fmt.Errorf("%v", msg.Body)
				} else {
					ready <- nil
				}
				continue
			}
			m.mu.Lock()
			m.calls = append(m.calls, msg)
			m.mu.Unlock()
		}
	}()
	rules := []string{"type='method_call',interface='" + ifaceCapture + "'"}
	conn.BusObject().Go("org.freedesktop.DBus.Monitoring.BecomeMonitor", 0, nil, rules, uint32(0))
	select {
	case err := <-ready:
		if err != nil {
			t.Skipf("dbus-daemon cannot monitor: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("BecomeMonitor did not reply")
	}
	return m
}

// call returns the last recorded call to member, waiting briefly because the
// monitor's copy is delivered independently of the call's own reply.
func (m *monitor) call(t *testing.T, member string) *dbus.Message {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		m.mu.Lock()
		for i := len(m.calls) - 1; i >= 0; i-- {
			if name, _ := m.calls[i].Headers[dbus.FieldMember].Value().(string); name == member {
				msg := m.calls[i]
				m.mu.Unlock()
				return msg
			}
		}
		m.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("monitor saw no %s call", member)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// rig is a private bus with a fake portal, a wire monitor and a separate
// client connection.
type rig struct {
	f      *fakePortal
	client *dbus.Conn
	mon    *monitor
}

func newRig(t *testing.T, version uint32) *rig {
	t.Helper()
	addr := startBus(t)
	f := newFakePortal(t, addr, version)
	mon := newMonitor(t, addr)
	return &rig{f: f, client: dial(t, addr), mon: mon}
}

func (r *rig) open(t *testing.T, o Options) Session {
	t.Helper()
	s, err := Open(ctxT(t), r.client, o)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}
