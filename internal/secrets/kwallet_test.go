// internal/secrets/kwallet_test.go
package secrets

import (
	"errors"
	"testing"

	"github.com/godbus/dbus/v5"
)

// fakeObject records the calls made against it and returns canned values.
type fakeObject struct {
	calls  []call
	ret    map[string][]any
	failOn map[string]error
}

type call struct {
	method string
	args   []any
}

func newFake() *fakeObject {
	return &fakeObject{
		ret:    map[string][]any{},
		failOn: map[string]error{},
	}
}

func (f *fakeObject) Call(method string, _ dbus.Flags, args ...any) *dbus.Call {
	f.calls = append(f.calls, call{method: method, args: args})
	c := &dbus.Call{Method: method}
	if err, ok := f.failOn[method]; ok {
		c.Err = err
		return c
	}
	c.Body = f.ret[method]
	return c
}

func (f *fakeObject) methods() []string {
	var out []string
	for _, c := range f.calls {
		out = append(out, c.method)
	}
	return out
}

func (f *fakeObject) argsOf(method string) []any {
	for _, c := range f.calls {
		if c.method == method {
			return c.args
		}
	}
	return nil
}

// happyWallet is a fake that opens wallet "kdewallet" as handle 7.
func happyWallet() *fakeObject {
	f := newFake()
	f.ret["org.kde.KWallet.localWallet"] = []any{"kdewallet"}
	f.ret["org.kde.KWallet.open"] = []any{int32(7)}
	f.ret["org.kde.KWallet.hasFolder"] = []any{true}
	f.ret["org.kde.KWallet.createFolder"] = []any{true}
	f.ret["org.kde.KWallet.readPassword"] = []any{"s3cret"}
	f.ret["org.kde.KWallet.writePassword"] = []any{int32(0)}
	f.ret["org.kde.KWallet.removeEntry"] = []any{int32(0)}
	f.ret["org.kde.KWallet.close"] = []any{int32(0)}
	return f
}

func TestReadReturnsTheStoredKey(t *testing.T) {
	f := happyWallet()
	got, err := New(f).Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got != "s3cret" {
		t.Errorf("Read = %q, want %q", got, "s3cret")
	}
}

// TestReadUsesTheDocumentedCallSequence pins the wire contract. KWallet's
// readPassword takes (handle, folder, key, appid) in that order; getting it
// wrong returns an empty string rather than an error, which would look like
// "no key configured" forever.
func TestReadUsesTheDocumentedCallSequence(t *testing.T) {
	f := happyWallet()
	if _, err := New(f).Read(); err != nil {
		t.Fatalf("Read: %v", err)
	}

	args := f.argsOf("org.kde.KWallet.readPassword")
	if len(args) != 4 {
		t.Fatalf("readPassword got %d args, want 4: %v", len(args), args)
	}
	if args[0] != int32(7) {
		t.Errorf("readPassword handle = %v, want the handle open returned (7)", args[0])
	}
	if args[1] != folder {
		t.Errorf("readPassword folder = %v, want %q", args[1], folder)
	}
	if args[2] != entryKey {
		t.Errorf("readPassword key = %v, want %q", args[2], entryKey)
	}
	if args[3] != appID {
		t.Errorf("readPassword appid = %v, want %q", args[3], appID)
	}
}

// TestOpenPassesTheAppID: open takes (wallet, wId, appid); wId is 0 because the
// daemon has no window for kwalletd to parent an unlock prompt to.
func TestOpenPassesTheAppID(t *testing.T) {
	f := happyWallet()
	if _, err := New(f).Read(); err != nil {
		t.Fatalf("Read: %v", err)
	}
	args := f.argsOf("org.kde.KWallet.open")
	if len(args) != 3 {
		t.Fatalf("open got %d args, want 3: %v", len(args), args)
	}
	if args[0] != "kdewallet" {
		t.Errorf("open wallet = %v, want the name localWallet returned", args[0])
	}
	if args[1] != int64(0) {
		t.Errorf("open wId = %v, want int64(0)", args[1])
	}
	if args[2] != appID {
		t.Errorf("open appid = %v, want %q", args[2], appID)
	}
}

// TestReadReportsAMissingKeyDistinctly: an empty entry is not a fault, it means
// the user has not set a key yet, and the daemon has to tell those apart to
// produce a useful LastError.
func TestReadReportsAMissingKeyDistinctly(t *testing.T) {
	f := happyWallet()
	f.ret["org.kde.KWallet.readPassword"] = []any{""}

	_, err := New(f).Read()
	if !errors.Is(err, ErrNoKey) {
		t.Errorf("Read with an empty entry returned %v, want ErrNoKey", err)
	}
}

// TestReadFailsWhenTheWalletCannotBeOpened covers a locked or absent wallet.
// The daemon retries on its normal backoff, so this must be an ordinary error
// and must not be mistaken for "no key set".
func TestReadFailsWhenTheWalletCannotBeOpened(t *testing.T) {
	f := happyWallet()
	f.ret["org.kde.KWallet.open"] = []any{int32(-1)}

	if _, err := New(f).Read(); err == nil {
		t.Error("Read succeeded against a wallet that would not open")
	} else if errors.Is(err, ErrNoKey) {
		t.Error("a wallet that will not open reported ErrNoKey, hiding the real fault")
	}
}

func TestReadPropagatesBusErrors(t *testing.T) {
	f := happyWallet()
	f.failOn["org.kde.KWallet.localWallet"] = errors.New("no such service")

	if _, err := New(f).Read(); err == nil {
		t.Error("Read succeeded with a dead bus")
	}
}

func TestWriteStoresUnderTheAgreedFolderAndKey(t *testing.T) {
	f := happyWallet()
	if err := New(f).Write("hunter2"); err != nil {
		t.Fatalf("Write: %v", err)
	}

	args := f.argsOf("org.kde.KWallet.writePassword")
	if len(args) != 5 {
		t.Fatalf("writePassword got %d args, want 5: %v", len(args), args)
	}
	if args[1] != folder || args[2] != entryKey || args[3] != "hunter2" || args[4] != appID {
		t.Errorf("writePassword args = %v, want (handle, %q, %q, %q, %q)",
			args, folder, entryKey, "hunter2", appID)
	}
}

// TestWriteCreatesTheFolderWhenAbsent: writePassword into a folder that does
// not exist fails, and on a fresh machine it never exists.
func TestWriteCreatesTheFolderWhenAbsent(t *testing.T) {
	f := happyWallet()
	f.ret["org.kde.KWallet.hasFolder"] = []any{false}

	if err := New(f).Write("hunter2"); err != nil {
		t.Fatalf("Write: %v", err)
	}

	var sawCreate bool
	for _, m := range f.methods() {
		if m == "org.kde.KWallet.createFolder" {
			sawCreate = true
		}
		if m == "org.kde.KWallet.writePassword" && !sawCreate {
			t.Fatal("wrote the password before creating the folder it lives in")
		}
	}
	if !sawCreate {
		t.Error("folder was absent but createFolder was never called")
	}
}

func TestWriteDoesNotRecreateAnExistingFolder(t *testing.T) {
	f := happyWallet()
	if err := New(f).Write("hunter2"); err != nil {
		t.Fatalf("Write: %v", err)
	}
	for _, m := range f.methods() {
		if m == "org.kde.KWallet.createFolder" {
			t.Error("createFolder was called for a folder that already exists")
		}
	}
}

func TestWriteReportsFailure(t *testing.T) {
	f := happyWallet()
	f.ret["org.kde.KWallet.writePassword"] = []any{int32(-1)}

	if err := New(f).Write("hunter2"); err == nil {
		t.Error("Write succeeded when KWallet reported a failure code")
	}
}

func TestClearRemovesTheEntry(t *testing.T) {
	f := happyWallet()
	if err := New(f).Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	args := f.argsOf("org.kde.KWallet.removeEntry")
	if len(args) != 4 || args[1] != folder || args[2] != entryKey || args[3] != appID {
		t.Errorf("removeEntry args = %v, want (handle, %q, %q, %q)", args, folder, entryKey, appID)
	}
}

// TestClearOnAnAbsentFolderIsNotAnError: clearing a key that was never set is a
// no-op the user is allowed to perform.
func TestClearOnAnAbsentFolderIsNotAnError(t *testing.T) {
	f := happyWallet()
	f.ret["org.kde.KWallet.hasFolder"] = []any{false}

	if err := New(f).Clear(); err != nil {
		t.Errorf("Clear on an absent folder returned %v, want nil", err)
	}
}

// TestTheWalletIsAlwaysClosed: handles are a finite resource in kwalletd, and
// the daemon reads on every reconnect.
func TestTheWalletIsAlwaysClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*Wallet) error
	}{
		{"Read", func(w *Wallet) error { _, err := w.Read(); return err }},
		{"Write", func(w *Wallet) error { return w.Write("k") }},
		{"Clear", func(w *Wallet) error { return w.Clear() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := happyWallet()
			_ = tc.run(New(f))

			var closed bool
			for _, m := range f.methods() {
				if m == "org.kde.KWallet.close" {
					closed = true
				}
			}
			if !closed {
				t.Errorf("%s did not close the wallet handle", tc.name)
			}
		})
	}
}
