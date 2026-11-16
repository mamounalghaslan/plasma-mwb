// Package ei is a pure-Go client for the libei "ei" wire protocol, receiver
// context. It talks to the EIS socket that the xdg InputCapture portal hands
// out (ConnectToEIS), so the daemon can capture the local mouse and keyboard
// without cgo and without libei headers.
//
// protocol.xml is vendored verbatim from libei 1.6.0 (proto/protocol.xml,
// MIT licensed, header kept). To update it, replace the file with the same
// path from the new libei tag, bump the version named here, and run the
// tests: TestOpcodesMatchProtocolXML fails if the hand-written opcode tables
// in opcodes.go no longer match the XML.
//
// The package is deliberately self-contained and imports no other internal
// package.
package ei
