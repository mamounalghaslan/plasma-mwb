// internal/network/handler.go
package network

import (
	"log/slog"
	"sync"

	"github.com/mamounalghaslan/plasma-mwb/internal/input"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// MouseDevice is the interface for mouse injection.
type MouseDevice interface {
	MoveTo(x, y int32) error
	ButtonDown(button uint16) error
	ButtonUp(button uint16) error
	Wheel(delta int32) error
}

// KeyboardDevice is the interface for keyboard injection.
type KeyboardDevice interface {
	KeyDown(code uint16) error
	KeyUp(code uint16) error
}

// Handler processes incoming MWB packets and injects input events.
type Handler struct {
	Mouse    MouseDevice
	Keyboard KeyboardDevice

	// mu guards mapper. The display watcher rewrites it from its own goroutine
	// whenever a monitor is plugged in or removed, while ReceiveLoop reads it
	// on every pointer packet. It was a plain field while connectLoop was the
	// only writer and ran on ReceiveLoop's own goroutine; the watcher makes
	// that no longer true.
	mu     sync.RWMutex
	mapper input.Mapper

	Cursor input.Cursor

	logged int // raw-coordinate samples logged this process
}

// SetMapper republishes the coordinate mapper. Safe to call from any goroutine.
func (h *Handler) SetMapper(m input.Mapper) {
	h.mu.Lock()
	h.mapper = m
	h.mu.Unlock()
}

// currentMapper returns the mapper in force for this packet. It is read once
// per pointer event so a layout change mid-stream cannot apply to one axis and
// not the other.
func (h *Handler) currentMapper() input.Mapper {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.mapper
}

// move injects pointer motion. Relative packets are replayed as absolute
// positions so the uinput device can stay ABS-only.
func (h *Handler) move(x, y int32) error {
	// Sample the first few raw coordinates: this is what confirms the
	// 0..65535 normalization assumption against a live peer.
	if h.logged < 10 {
		slog.Debug("raw mouse coordinates", "x", x, "y", y, "relative", input.IsRelative(x, y))
		h.logged++
	}

	m := h.currentMapper()

	var mx, my int32
	if input.IsRelative(x, y) {
		dx, dy := input.RelativeDelta(x, y)
		sx, sy := m.ScaleDelta(dx, dy)
		mx, my = h.Cursor.ApplyDelta(sx, sy)
	} else {
		mx, my = m.MapAbsolute(x, y)
		h.Cursor.Set(mx, my)
	}
	return h.Mouse.MoveTo(mx, my)
}

// HandlePacket dispatches a packet to the appropriate handler.
func (h *Handler) HandlePacket(pkt *protocol.Packet) {
	switch pkt.Type {
	case protocol.Mouse:
		h.handleMouse(pkt)
	case protocol.Keyboard:
		h.handleKeyboard(pkt)
	case protocol.Hello, protocol.Awake, protocol.HandshakeAck:
		// expected control packets — ignore silently
	default:
		slog.Debug("unhandled packet type", "type", pkt.Type)
	}
}

func (h *Handler) handleMouse(pkt *protocol.Packet) {
	md := pkt.Mouse
	var err error
	switch int(md.DwFlags) {
	case protocol.WM_MOUSEMOVE:
		err = h.move(md.X, md.Y)
	case protocol.WM_LBUTTONDOWN:
		if err = h.move(md.X, md.Y); err == nil {
			err = h.Mouse.ButtonDown(input.BTN_LEFT)
		}
	case protocol.WM_LBUTTONUP:
		if err = h.move(md.X, md.Y); err == nil {
			err = h.Mouse.ButtonUp(input.BTN_LEFT)
		}
	case protocol.WM_RBUTTONDOWN:
		if err = h.move(md.X, md.Y); err == nil {
			err = h.Mouse.ButtonDown(input.BTN_RIGHT)
		}
	case protocol.WM_RBUTTONUP:
		if err = h.move(md.X, md.Y); err == nil {
			err = h.Mouse.ButtonUp(input.BTN_RIGHT)
		}
	case protocol.WM_MBUTTONDOWN:
		if err = h.move(md.X, md.Y); err == nil {
			err = h.Mouse.ButtonDown(input.BTN_MIDDLE)
		}
	case protocol.WM_MBUTTONUP:
		if err = h.move(md.X, md.Y); err == nil {
			err = h.Mouse.ButtonUp(input.BTN_MIDDLE)
		}
	case protocol.WM_MOUSEWHEEL:
		delta := md.WheelDelta / 120
		if delta == 0 && md.WheelDelta > 0 {
			delta = 1
		} else if delta == 0 && md.WheelDelta < 0 {
			delta = -1
		}
		err = h.Mouse.Wheel(delta)
	default:
		slog.Debug("unhandled mouse event", "flags", md.DwFlags)
		return
	}
	if err != nil {
		slog.Error("mouse input error", "err", err)
	}
}

func (h *Handler) handleKeyboard(pkt *protocol.Packet) {
	kd := pkt.Keyboard
	keyCode, ok := input.VKToKeyCode(kd.WVk)
	if !ok {
		slog.Debug("unknown VK code", "vk", kd.WVk)
		return
	}
	var err error
	isUp := (kd.DwFlags & protocol.LLKHF_UP) != 0
	if isUp {
		err = h.Keyboard.KeyUp(keyCode)
	} else {
		err = h.Keyboard.KeyDown(keyCode)
	}
	if err != nil {
		slog.Error("keyboard input error", "err", err)
	}
}
