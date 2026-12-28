package devices

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/austinkregel/compute-agent-server/internal/database"
	"github.com/austinkregel/compute-agent/pkg/deviceauth"
)

// noConnections is a server that nothing is connected to, but what a test says.
type noConnections struct {
	shared map[string]bool
	calls  []string
}

func (n *noConnections) UsesSharedSecret(name string) bool { return n.shared[name] }
func (n *noConnections) Apply(name, state, scope string) {
	n.calls = append(n.calls, "apply "+name+" "+state+" "+scope)
}
func (n *noConnections) Cut(name string, revoked bool) {
	n.calls = append(n.calls, fmt.Sprintf("cut %s %v", name, revoked))
}
func (n *noConnections) CutSharedSecret() { n.calls = append(n.calls, "cut shared") }

type fixture struct {
	*Registry
	dir  string
	now  time.Time
	live *noConnections
}

func openDB(t *testing.T, dir string) *gorm.DB {
	t.Helper()
	db, err := database.Open("sqlite://" + filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pool, err := db.DB(); err == nil {
			pool.Close()
		}
	})
	return db
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir(), now: time.UnixMilli(1_798_000_000_000), live: &noConnections{shared: map[string]bool{}}}
	r, err := Open(openDB(t, f.dir), filepath.Join(f.dir, "server.key"), true, func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	r.SetLive(f.live)
	f.Registry = r
	return f
}

func newKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func (f *fixture) code(t *testing.T, scope, owner string) string {
	t.Helper()
	code, _, err := f.NewCode(scope, owner, owner+"@example.com")
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func (f *fixture) register(t *testing.T, name, code string) error {
	t.Helper()
	reg, err := deviceauth.NewRegistration(newKey(t), name, code, f.now)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = f.Register(reg)
	return err
}

func want(t *testing.T, what string, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Errorf("%s: %v, want %v", what, got, want)
	}
}

func TestRegister_CodeWorksOnceAndNotForLong(t *testing.T) {
	f := newFixture(t)
	code := f.code(t, deviceauth.ScopeReporting, "ada")
	want(t, "never made", f.register(t, "attic-pc", "00000-00000"), database.ErrBadCode)
	want(t, "first use", f.register(t, "attic-pc", code), nil)
	want(t, "second use", f.register(t, "cellar-pc", code), database.ErrBadCode)

	code = f.code(t, deviceauth.ScopeFull, "ada")
	want(t, "taken name", f.register(t, "attic-pc", code), database.ErrNameTaken)
	f.live.shared["shed-pc"] = true
	want(t, "name in use with the shared secret", f.register(t, "shed-pc", code), database.ErrNameTaken)
	want(t, "the code is still good", f.register(t, "cellar-pc", code), nil)

	late := f.code(t, deviceauth.ScopeFull, "ada")
	f.now = f.now.Add(CodeLifetime)
	want(t, "expired", f.register(t, "garage-pc", late), database.ErrBadCode)

	all, err := f.Devices()
	if err != nil || len(all) != 2 {
		t.Fatalf("registered: %+v, %v", all, err)
	}
	for i, d := range all {
		scope, source := deviceauth.ScopeReporting, database.SourceSelf
		if i == 1 {
			scope, source = deviceauth.ScopeFull, database.SourceCode
		}
		if d.State != deviceauth.StatePending || d.MaxScope != scope || d.Scope != scope || d.Source != source || d.Owner != "ada@example.com" {
			t.Errorf("%+v", d)
		}
	}
}

func TestRegister_BadRequests(t *testing.T) {
	f := newFixture(t)
	code := f.code(t, deviceauth.ScopeFull, "ada")
	good, err := deviceauth.NewRegistration(newKey(t), "attic-pc", code, f.now)
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*deviceauth.Registration){
		"another name": func(r *deviceauth.Registration) { r.Name = "cellar-pc" },
		"no signature": func(r *deviceauth.Registration) { r.Signature = "" },
		"another time": func(r *deviceauth.Registration) { r.Ts++ },
	} {
		bad := good
		change(&bad)
		_, _, err := f.Register(bad)
		want(t, name, err, ErrBadRequest)
	}
	want(t, "a name that leads elsewhere", f.register(t, "..", code), ErrBadRequest)
	f.now = f.now.Add(deviceauth.MaxClockSkew + time.Second)
	_, _, err = f.Register(good)
	want(t, "too old", err, ErrBadRequest)
}

func TestRegister_TwoUsesOfACodeAtOnce(t *testing.T) {
	f := newFixture(t)
	// Below the registry's lock, where another process with the same database would be.
	for round := range 10 {
		code, err := deviceauth.NormalizeCode(f.code(t, deviceauth.ScopeFull, "ada"))
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		results := make([]error, 8)
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				d := database.Device{ClientID: fmt.Sprintf("pc-%d-%d", round, i), State: deviceauth.StatePending}
				_, results[i] = f.store.Register(d, deviceauth.HashCode(code), f.now, false, MaxPending)
			}()
		}
		wg.Wait()
		won := 0
		for _, err := range results {
			if err == nil {
				won++
			} else if !errors.Is(err, database.ErrBadCode) {
				t.Errorf("the others: %v", err)
			}
		}
		if won != 1 {
			t.Fatalf("%d uses of one code", won)
		}
	}
	all, _ := f.Devices()
	if len(all) != 10 {
		t.Errorf("%d machines, want 10", len(all))
	}
}

func TestNewCode_FiveAPerson(t *testing.T) {
	f := newFixture(t)
	for range MaxCodes {
		f.code(t, deviceauth.ScopeReporting, "ada")
	}
	_, _, err := f.NewCode(deviceauth.ScopeReporting, "ada", "ada")
	want(t, "a sixth", err, database.ErrTooManyCodes)
	f.code(t, deviceauth.ScopeReporting, "bob")
	f.now = f.now.Add(CodeLifetime)
	f.code(t, deviceauth.ScopeReporting, "ada")
}

func (f *fixture) migrate(t *testing.T, name string) database.Device {
	t.Helper()
	key := newKey(t)
	applied := false
	_, d, err := f.Migrate(name, deviceauth.EncodeKey(key.Public().(ed25519.PublicKey)), deviceauth.SignMigration(key, name, "aa"), "aa",
		func(database.Device) { applied = true })
	if err != nil || !applied {
		t.Fatal(err, applied)
	}
	return d
}

func TestPending_LimitedAndForgotten(t *testing.T) {
	f := newFixture(t)
	f.migrate(t, "old-server")
	for i := range MaxPending {
		want(t, "within the limit", f.register(t, fmt.Sprintf("pc-%d", i), f.code(t, deviceauth.ScopeFull, fmt.Sprint(i))), nil)
	}
	code := f.code(t, deviceauth.ScopeFull, "ada")
	want(t, "one too many", f.register(t, "attic-pc", code), database.ErrTooManyPending)
	f.migrate(t, "older-server")

	pc0, err := f.store.Device("pc-0")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Approve("pc-0", deviceauth.ScopeReporting, f.Fingerprint(pc0), "ada"); err != nil {
		t.Fatal(err)
	}
	want(t, "after one was approved", f.register(t, "attic-pc", code), nil)

	f.now = f.now.Add(PendingLifetime)
	if err := f.Seen("pc-1"); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Second)
	gone, err := f.Sweep(func(name string) bool { return name == "pc-2" })
	if err != nil || len(gone) != MaxPending-2 {
		t.Errorf("forgot %d, %v", len(gone), err)
	}
	left, _ := f.Devices()
	names := ""
	for _, d := range left {
		names += d.ClientID + " "
	}
	if names != "old-server older-server pc-0 pc-1 pc-2 " {
		t.Errorf("left: %s", names)
	}
}

func TestApprove(t *testing.T) {
	f := newFixture(t)
	want(t, "unknown", errOf(f.Approve("attic-pc", deviceauth.ScopeFull, "x", "ada")), database.ErrNoDevice)
	want(t, "register", f.register(t, "attic-pc", f.code(t, deviceauth.ScopeReporting, "ada")), nil)
	d, _ := f.store.Device("attic-pc")
	print := f.Fingerprint(d)
	want(t, "another key", errOf(f.Approve("attic-pc", deviceauth.ScopeReporting, strings.Repeat("0", 64), "ada")), ErrKeyChanged)
	want(t, "no fingerprint", errOf(f.Approve("attic-pc", deviceauth.ScopeReporting, "", "ada")), ErrKeyChanged)
	want(t, "wider than the code", errOf(f.Approve("attic-pc", deviceauth.ScopeFull, print, "ada")), ErrScopeTooWide)
	if len(f.live.calls) != 0 {
		t.Errorf("refusals had effects: %v", f.live.calls)
	}
	want(t, "as it should be", errOf(f.Approve("attic-pc", deviceauth.ScopeReporting, print, "ada")), nil)
	if _, err := f.Revoke("attic-pc"); err != nil {
		t.Fatal(err)
	}
	want(t, "after a revocation", errOf(f.Approve("attic-pc", deviceauth.ScopeReporting, print, "ada")), nil)
	want(t, "delete", f.Delete("attic-pc"), nil)
	want(t, "delete again", f.Delete("attic-pc"), database.ErrNoDevice)
	if got := strings.Join(f.live.calls, ", "); got != "apply attic-pc approved reporting, cut attic-pc true, apply attic-pc approved reporting, cut attic-pc false" {
		t.Errorf("effects: %s", got)
	}
}

func errOf(_, _ database.Device, err error) error { return err }

func TestSharedSecret_NameWithAKey(t *testing.T) {
	f := newFixture(t)
	admitted := func(name string) error {
		added := false
		err := f.AdmitSharedSecret(name, func() { added = true })
		if added != (err == nil) {
			t.Errorf("%s: added %v, %v", name, added, err)
		}
		return err
	}
	want(t, "no key", admitted("old-server"), nil)
	d := f.migrate(t, "old-server")
	want(t, "pending", admitted("old-server"), database.ErrNameTaken)
	if _, _, err := f.Approve("old-server", deviceauth.ScopeFull, f.Fingerprint(d), "ada"); err != nil {
		t.Fatal(err)
	}
	want(t, "approved", admitted("old-server"), database.ErrNameTaken)
	if _, err := f.Revoke("old-server"); err != nil {
		t.Fatal(err)
	}
	want(t, "revoked", admitted("old-server"), database.ErrNameTaken)

	want(t, "switch", f.SetSharedSecretAccepted(false), nil)
	want(t, "switched off", admitted("shed-pc"), ErrNotConfigured)
	if f.live.calls[len(f.live.calls)-1] != "cut shared" {
		t.Error("the connections stay")
	}
}

func TestRestart(t *testing.T) {
	f := newFixture(t)
	path := filepath.Join(f.dir, "server.key")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v, %v", info, err)
	}
	if left, _ := filepath.Glob(filepath.Join(f.dir, ".identity-key-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	code := f.code(t, deviceauth.ScopeFull, "ada")
	f.migrate(t, "old-server")
	want(t, "switch", f.SetSharedSecretAccepted(false), nil)

	db := openDB(t, f.dir)
	now := func() time.Time { return f.now }
	again, err := Open(db, path, true, now)
	if err != nil {
		t.Fatal(err)
	}
	if !again.ServerKey().Equal(f.ServerKey()) {
		t.Error("the server has another key")
	}
	if configured, accepted := again.SharedSecret(); !configured || accepted {
		t.Errorf("shared secret: %v, %v", configured, accepted)
	}
	again.SetLive(f.live)
	f.Registry = again
	want(t, "a code from before", f.register(t, "attic-pc", code), nil)
	if all, _ := again.Devices(); len(all) != 2 {
		t.Errorf("machines: %+v", all)
	}

	without, err := Open(db, path, false, now)
	if err != nil {
		t.Fatal(err)
	}
	without.SetLive(f.live)
	want(t, "switch on without a secret", without.SetSharedSecretAccepted(true), ErrNotConfigured)
	want(t, "admit without a secret", without.AdmitSharedSecret("shed-pc", func() { t.Error("added") }), ErrNotConfigured)
}

func TestOpen_RefusesTheWrongKey(t *testing.T) {
	f := newFixture(t)
	path := filepath.Join(f.dir, "server.key")
	db := openDB(t, f.dir)
	open := func(path string) error {
		_, err := Open(db, path, true, time.Now)
		return err
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := open(path); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Errorf("a key that others can read: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	// Nobody knows the server yet, so it can have another key.
	other := filepath.Join(f.dir, "new", "server.key")
	if err := open(other); err != nil {
		t.Fatal(err)
	}
	if err := open(path); err != nil {
		t.Fatal(err)
	}
	f.migrate(t, "old-server")
	if err := open(other); err == nil || !strings.Contains(err.Error(), "restore") {
		t.Errorf("another key: %v", err)
	}
	missing := filepath.Join(f.dir, "missing.key")
	if err := open(missing); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("no key: %v", err)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("it made a new one")
	}
	if err := os.WriteFile(missing, []byte("AAAA"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := open(missing); err == nil {
		t.Error("it took a damaged one")
	}
}
