package ei

import "fmt"

// Kind says what an Event is.
type Kind int

const (
	// Connected is sent once, after the seat was bound: the receiver is set
	// up and devices will follow.
	Connected Kind = iota + 1
	// Disconnected is always the last event. Reason (an ei_connection
	// disconnect_reason, 0 when the server ended the session on purpose) and
	// Explanation say why. It is not sent when Run's context is cancelled.
	Disconnected
	// DeviceAdded announces a complete device. Device and Caps are set.
	DeviceAdded
	// DeviceRemoved reports that a previously added device is gone.
	DeviceRemoved
	// StartEmulating begins a capture on Device. Sequence is the portal's
	// activation_id.
	StartEmulating
	// StopEmulating ends the capture on Device.
	StopEmulating
	// Motion is relative pointer motion: DX, DY in logical pixels.
	Motion
	// Button is a button change: Button is an evdev BTN_* code.
	Button
	// Scroll is smooth scrolling: DX, DY in logical pixels.
	Scroll
	// ScrollDiscrete is wheel scrolling: DX, DY in 1/120 units.
	ScrollDiscrete
	// ScrollStop ends a scroll. DX and DY are non-zero for each axis that
	// stopped; a cancel is reported the same way.
	ScrollStop
	// Key is a key change: Key is an evdev KEY_* code.
	Key
	// Modifiers is the keyboard's modifier and group state.
	Modifiers
	// Frame closes a group of events that belong together. Timestamp is in
	// microseconds.
	Frame
)

var kindNames = [...]string{
	Connected: "Connected", Disconnected: "Disconnected", DeviceAdded: "DeviceAdded",
	DeviceRemoved: "DeviceRemoved", StartEmulating: "StartEmulating", StopEmulating: "StopEmulating",
	Motion: "Motion", Button: "Button", Scroll: "Scroll", ScrollDiscrete: "ScrollDiscrete",
	ScrollStop: "ScrollStop", Key: "Key", Modifiers: "Modifiers", Frame: "Frame",
}

func (k Kind) String() string {
	if k >= Connected && int(k) < len(kindNames) {
		return kindNames[k]
	}
	return fmt.Sprintf("Kind(%d)", int(k))
}

// Cap is a set of device capabilities. The values match libei's capability
// bits, but they are our own: the bits the server uses in ei_seat.bind are
// whatever it announced.
type Cap uint32

const (
	CapPointer Cap = 1 << iota
	CapPointerAbsolute
	CapKeyboard
	CapTouch
	CapScroll
	CapButton
)

// Event is one thing that happened on the connection. It is plain data; which
// fields are meaningful depends on Kind (see the Kind constants).
type Event struct {
	Kind Kind
	// Device identifies the device the event belongs to. It is the device's
	// object id and stays unique for the life of the connection.
	Device    uint64
	Caps      Cap
	Sequence  uint32
	Timestamp uint64
	DX, DY    float32
	Button    uint32
	Key       uint32
	Pressed   bool

	Depressed, Latched, Locked, Group uint32

	Reason      uint32
	Explanation string
}
