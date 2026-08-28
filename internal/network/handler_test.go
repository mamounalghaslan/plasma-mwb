// internal/network/handler_test.go
package network

import (
	"sync"
	"testing"

	"github.com/mamounalghaslan/plasma-mwb/internal/display"
	"github.com/mamounalghaslan/plasma-mwb/internal/input"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// MockInputDevice records calls for testing.
type MockInputDevice struct {
	MouseMoves  []struct{ X, Y int32 }
	ButtonDowns []uint16
	ButtonUps   []uint16
	Wheels      []int32
	KeyDowns    []uint16
	KeyUps      []uint16
}

func (m *MockInputDevice) MoveTo(x, y int32) error {
	m.MouseMoves = append(m.MouseMoves, struct{ X, Y int32 }{x, y})
	return nil
}
func (m *MockInputDevice) ButtonDown(btn uint16) error {
	m.ButtonDowns = append(m.ButtonDowns, btn)
	return nil
}
func (m *MockInputDevice) ButtonUp(btn uint16) error {
	m.ButtonUps = append(m.ButtonUps, btn)
	return nil
}
func (m *MockInputDevice) Wheel(delta int32) error {
	m.Wheels = append(m.Wheels, delta)
	return nil
}
func (m *MockInputDevice) KeyDown(code uint16) error {
	m.KeyDowns = append(m.KeyDowns, code)
	return nil
}
func (m *MockInputDevice) KeyUp(code uint16) error {
	m.KeyUps = append(m.KeyUps, code)
	return nil
}

func TestHandleMouseMove(t *testing.T) {
	mock := &MockInputDevice{}
	h := &Handler{Mouse: mock, Keyboard: mock}

	pkt := &protocol.Packet{Type: protocol.Mouse}
	pkt.Mouse.X = 32768
	pkt.Mouse.Y = 16384
	pkt.Mouse.DwFlags = protocol.WM_MOUSEMOVE

	h.HandlePacket(pkt)

	if len(mock.MouseMoves) != 1 {
		t.Fatalf("expected 1 move, got %d", len(mock.MouseMoves))
	}
	if mock.MouseMoves[0].X != 32768 || mock.MouseMoves[0].Y != 16384 {
		t.Errorf("move = (%d,%d), want (32768,16384)", mock.MouseMoves[0].X, mock.MouseMoves[0].Y)
	}
}

func TestHandleMouseButtons(t *testing.T) {
	mock := &MockInputDevice{}
	h := &Handler{Mouse: mock, Keyboard: mock}

	pkt := &protocol.Packet{Type: protocol.Mouse}
	pkt.Mouse.DwFlags = protocol.WM_LBUTTONDOWN
	h.HandlePacket(pkt)
	if len(mock.ButtonDowns) != 1 || mock.ButtonDowns[0] != input.BTN_LEFT {
		t.Errorf("expected BTN_LEFT down, got %v", mock.ButtonDowns)
	}

	pkt.Mouse.DwFlags = protocol.WM_LBUTTONUP
	h.HandlePacket(pkt)
	if len(mock.ButtonUps) != 1 || mock.ButtonUps[0] != input.BTN_LEFT {
		t.Errorf("expected BTN_LEFT up, got %v", mock.ButtonUps)
	}
}

func TestHandleKeyboard(t *testing.T) {
	mock := &MockInputDevice{}
	h := &Handler{Mouse: mock, Keyboard: mock}

	expectedCode, ok := input.VKToKeyCode(0x41)
	if !ok {
		t.Fatal("VKToKeyCode(0x41) should map VK_A")
	}

	// Key down: VK_A (0x41)
	pkt := &protocol.Packet{Type: protocol.Keyboard}
	pkt.Keyboard.WVk = 0x41
	pkt.Keyboard.DwFlags = 0

	h.HandlePacket(pkt)
	if len(mock.KeyDowns) != 1 || mock.KeyDowns[0] != expectedCode {
		t.Errorf("expected keycode %d down, got %v", expectedCode, mock.KeyDowns)
	}

	// Key up: VK_A with LLKHF_UP (0x80)
	pkt.Keyboard.DwFlags = protocol.LLKHF_UP
	h.HandlePacket(pkt)
	if len(mock.KeyUps) != 1 || mock.KeyUps[0] != expectedCode {
		t.Errorf("expected keycode %d up, got %v", expectedCode, mock.KeyUps)
	}
}

func TestHandleMouseWheel(t *testing.T) {
	mock := &MockInputDevice{}
	h := &Handler{Mouse: mock, Keyboard: mock}

	pkt := &protocol.Packet{Type: protocol.Mouse}
	pkt.Mouse.DwFlags = protocol.WM_MOUSEWHEEL
	pkt.Mouse.WheelDelta = 120

	h.HandlePacket(pkt)
	if len(mock.Wheels) != 1 || mock.Wheels[0] != 1 {
		t.Errorf("expected wheel=1, got %v", mock.Wheels)
	}
}

func TestHandleRightButton(t *testing.T) {
	mock := &MockInputDevice{}
	h := &Handler{Mouse: mock, Keyboard: mock}

	pkt := &protocol.Packet{Type: protocol.Mouse}
	pkt.Mouse.DwFlags = protocol.WM_RBUTTONDOWN
	h.HandlePacket(pkt)
	if len(mock.ButtonDowns) != 1 || mock.ButtonDowns[0] != input.BTN_RIGHT {
		t.Errorf("expected BTN_RIGHT down, got %v", mock.ButtonDowns)
	}
}

func TestHandleMiddleButton(t *testing.T) {
	mock := &MockInputDevice{}
	h := &Handler{Mouse: mock, Keyboard: mock}

	pkt := &protocol.Packet{Type: protocol.Mouse}
	pkt.Mouse.DwFlags = protocol.WM_MBUTTONDOWN
	h.HandlePacket(pkt)
	if len(mock.ButtonDowns) != 1 || mock.ButtonDowns[0] != input.BTN_MIDDLE {
		t.Errorf("expected BTN_MIDDLE down, got %v", mock.ButtonDowns)
	}
}

type fakeMouse struct {
	moves [][2]int32
}

func (f *fakeMouse) MoveTo(x, y int32) error {
	f.moves = append(f.moves, [2]int32{x, y})
	return nil
}
func (f *fakeMouse) ButtonDown(b uint16) error { return nil }
func (f *fakeMouse) ButtonUp(b uint16) error   { return nil }
func (f *fakeMouse) Wheel(d int32) error       { return nil }

func TestHandleMouseMapsAbsoluteCoordinates(t *testing.T) {
	fm := &fakeMouse{}
	desktop := display.Rect{X: 0, Y: 0, W: 5120, H: 2640}
	target := display.Rect{X: 0, Y: 0, W: 5120, H: 1440}
	h := &Handler{Mouse: fm}
	h.SetMapper(input.NewMapper(desktop, target))

	pkt := &protocol.Packet{Type: protocol.Mouse}
	pkt.Mouse.X = 65535
	pkt.Mouse.Y = 65535
	pkt.Mouse.DwFlags = protocol.WM_MOUSEMOVE
	h.HandlePacket(pkt)

	if len(fm.moves) != 1 {
		t.Fatalf("got %d moves, want 1", len(fm.moves))
	}
	if got := fm.moves[0]; got[0] != 65535 || got[1] != 35746 {
		t.Errorf("MoveTo = %v, want [65535 35746]", got)
	}
}

func TestHandleMouseReplaysRelativeMotionAsAbsolute(t *testing.T) {
	fm := &fakeMouse{}
	d := display.Rect{X: 0, Y: 0, W: 1920, H: 1200}
	h := &Handler{Mouse: fm}
	h.SetMapper(input.NewMapper(d, d))

	// An absolute move first, so the cursor has a known origin.
	abs := &protocol.Packet{Type: protocol.Mouse}
	abs.Mouse.X, abs.Mouse.Y = 32768, 32768
	abs.Mouse.DwFlags = protocol.WM_MOUSEMOVE
	h.HandlePacket(abs)

	rel := &protocol.Packet{Type: protocol.Mouse}
	rel.Mouse.X = protocol.MoveMouseRelative + 7
	rel.Mouse.Y = protocol.MoveMouseRelative - 3
	rel.Mouse.DwFlags = protocol.WM_MOUSEMOVE
	h.HandlePacket(rel)

	if len(fm.moves) != 2 {
		t.Fatalf("got %d moves, want 2", len(fm.moves))
	}
	// +7px -> +238.93 ABS units; -3px -> -163.84, from (32768,32768). The
	// device gets the whole part, 33006.93 -> 33006 and 32604.16 -> 32604, and
	// the cursor carries the rest into the next packet. The y value was 32605
	// while ScaleDelta truncated toward zero, which pushed negative moves a
	// fraction too far on every packet.
	if got := fm.moves[1]; got[0] != 33006 || got[1] != 32604 {
		t.Errorf("relative move = %v, want [33006 32604]", got)
	}
}

// TestHandlerMapperIsSafeForConcurrentUse locks in the race the display watcher
// introduces. Before the hotplug fix, Mapper was written only by connectLoop and
// read only by ReceiveLoop — the same goroutine, so a plain field was safe. The
// watcher now rewrites it from its own goroutine whenever a monitor is plugged
// in, which is a data race against every pointer packet. Run under -race.
func TestHandlerMapperIsSafeForConcurrentUse(t *testing.T) {
	fm := &fakeMouse{}
	wide := display.Rect{X: 0, Y: 0, W: 5760, H: 1200}
	narrow := display.Rect{X: 0, Y: 0, W: 1920, H: 1200}

	h := &Handler{Mouse: fm}
	h.SetMapper(input.NewMapper(narrow, narrow))

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// The watcher: republishes a new layout as fast as it can.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				h.SetMapper(input.NewMapper(wide, wide))
			} else {
				h.SetMapper(input.NewMapper(narrow, narrow))
			}
		}
	}()

	// ReceiveLoop's side: dispatch pointer motion through the same handler.
	for i := 0; i < 500; i++ {
		pkt := &protocol.Packet{Type: protocol.Mouse}
		pkt.Mouse.X, pkt.Mouse.Y = int32(i%65535), int32(i%65535)
		pkt.Mouse.DwFlags = protocol.WM_MOUSEMOVE
		h.HandlePacket(pkt)
	}

	close(stop)
	wg.Wait()

	if len(fm.moves) != 500 {
		t.Errorf("got %d moves, want 500", len(fm.moves))
	}
}
