package ei

// Argument signature characters used in the opcode tables. They mirror the
// XML argument types one for one.
//
//	u uint32 (and enums)   i int32      U uint64     f float32
//	s string               h fd         n new_id (uint64 object id)
const (
	sigUint32 = 'u'
	sigInt32  = 'i'
	sigUint64 = 'U'
	sigFloat  = 'f'
	sigString = 's'
	sigFD     = 'h'
	sigNewID  = 'n'
)

// ifaceVersion names an interface and the highest version of it we speak.
type ifaceVersion struct {
	Name    string
	Version uint32
}

// supported is what the client advertises in the handshake. ei_touchscreen is
// intentionally absent: without it the EIS implementation (KWin) drops the
// touch device instead of offering one we cannot use. The versions are the
// ones the code handles, not the newest in the XML (ei_seat 2 and ei_device 3
// add requests we do not send).
var supported = []ifaceVersion{
	{"ei_connection", 1},
	{"ei_callback", 1},
	{"ei_pingpong", 1},
	{"ei_seat", 1},
	{"ei_device", 2},
	{"ei_pointer", 1},
	{"ei_pointer_absolute", 1},
	{"ei_scroll", 1},
	{"ei_button", 1},
	{"ei_keyboard", 1},
}

// op is one request or event: its name and argument signature.
type op struct {
	name string
	sig  string
}

// ifaceDef lists an interface's requests and events. Opcodes are positions in
// these slices, exactly as in protocol.xml (requests and events are numbered
// independently, in document order, regardless of "since").
type ifaceDef struct {
	requests []op
	events   []op
}

// Handshake opcodes (object 0, interface ei_handshake).
const (
	reqHandshakeVersion uint32 = iota
	reqFinish
	reqContextType
	reqName
	reqInterfaceVersion
)

const (
	evHandshakeVersion uint32 = iota
	evInterfaceVersion
	evConnection
)

// Requests the receiver event loop sends (see TestRequestConstantsMatchTable).
const (
	reqSeatBind     uint32 = 1 // ei_seat.bind
	reqPingpongDone uint32 = 0 // ei_pingpong.done
)

// contextReceiver is ei_handshake.context_type.receiver.
const contextReceiver uint32 = 1

// handshakeVersion is the highest ei_handshake version we speak.
const handshakeVersion uint32 = 1

// ifaces is the opcode table for ei_handshake and every supported interface.
// It is hand-written and checked against the vendored XML by
// TestOpcodesMatchProtocolXML.
var ifaces = map[string]ifaceDef{
	"ei_handshake": {
		requests: []op{
			{"handshake_version", "u"},
			{"finish", ""},
			{"context_type", "u"},
			{"name", "s"},
			{"interface_version", "su"},
		},
		events: []op{
			{"handshake_version", "u"},
			{"interface_version", "su"},
			{"connection", "unu"},
		},
	},
	"ei_connection": {
		requests: []op{
			{"sync", "nu"},
			{"disconnect", ""},
		},
		events: []op{
			{"disconnected", "uus"},
			{"seat", "nu"},
			{"invalid_object", "uU"},
			{"ping", "nu"},
		},
	},
	"ei_callback": {
		events: []op{
			{"done", "U"},
		},
	},
	"ei_pingpong": {
		requests: []op{
			{"done", "U"},
		},
	},
	"ei_seat": {
		requests: []op{
			{"release", ""},
			{"bind", "U"},
			{"request_device", "U"},
		},
		events: []op{
			{"destroyed", "u"},
			{"name", "s"},
			{"capability", "Us"},
			{"done", ""},
			{"device", "nu"},
		},
	},
	"ei_device": {
		requests: []op{
			{"release", ""},
			{"start_emulating", "uu"},
			{"stop_emulating", "u"},
			{"frame", "uU"},
			{"ready", ""},
		},
		events: []op{
			{"destroyed", "u"},
			{"name", "s"},
			{"device_type", "u"},
			{"dimensions", "uu"},
			{"region", "uuuuf"},
			{"interface", "nsu"},
			{"done", ""},
			{"resumed", "u"},
			{"paused", "u"},
			{"start_emulating", "uu"},
			{"stop_emulating", "u"},
			{"frame", "uU"},
			{"region_mapping_id", "s"},
		},
	},
	"ei_pointer": {
		requests: []op{
			{"release", ""},
			{"motion_relative", "ff"},
		},
		events: []op{
			{"destroyed", "u"},
			{"motion_relative", "ff"},
		},
	},
	"ei_pointer_absolute": {
		requests: []op{
			{"release", ""},
			{"motion_absolute", "ff"},
		},
		events: []op{
			{"destroyed", "u"},
			{"motion_absolute", "ff"},
		},
	},
	"ei_scroll": {
		requests: []op{
			{"release", ""},
			{"scroll", "ff"},
			{"scroll_discrete", "ii"},
			{"scroll_stop", "uuu"},
		},
		events: []op{
			{"destroyed", "u"},
			{"scroll", "ff"},
			{"scroll_discrete", "ii"},
			{"scroll_stop", "uuu"},
		},
	},
	"ei_button": {
		requests: []op{
			{"release", ""},
			{"button", "uu"},
		},
		events: []op{
			{"destroyed", "u"},
			{"button", "uu"},
		},
	},
	"ei_keyboard": {
		requests: []op{
			{"release", ""},
			{"key", "uu"},
		},
		events: []op{
			{"destroyed", "u"},
			{"keymap", "uuh"},
			{"key", "uu"},
			{"modifiers", "uuuuu"},
		},
	},
}

// eventSig returns the argument signature of an event, or false when the
// interface or opcode is not in the table.
func eventSig(iface string, opcode uint32) (string, bool) {
	def, ok := ifaces[iface]
	if !ok || int(opcode) >= len(def.events) {
		return "", false
	}
	return def.events[opcode].sig, true
}
