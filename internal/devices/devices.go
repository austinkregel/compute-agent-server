// Package devices decides which machines may connect, and what each may be asked to do.
// docs/DEVICE-IDENTITY.md in compute-agent describes the protocol, and docs/DEVICES.md
// here how to run it. The signatures are all made and checked by pkg/deviceauth.
package devices

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/austinkregel/compute-agent-server/internal/database"
	"github.com/austinkregel/compute-agent/pkg/deviceauth"
)

const (
	// CodeLifetime is how long a pairing code can be used.
	CodeLifetime = 10 * time.Minute
	// MaxCodes is how many open codes a person can have.
	MaxCodes = 5
	// MaxPending is how many machines that came with a code can wait for approval.
	MaxPending = 50
	// PendingLifetime is how long such a machine is remembered after it was seen last.
	PendingLifetime = 7 * 24 * time.Hour
)

const (
	settingAccepted  = "shared_secret_accepted"
	settingServerKey = "server_key_fingerprint"
)

var (
	ErrBadRequest    = errors.New("malformed registration")
	ErrRefused       = errors.New("not a registered machine")
	ErrRevoked       = errors.New("revoked")
	ErrKeyChanged    = errors.New("another key is registered")
	ErrScopeTooWide  = errors.New("the scope is wider than the machine's code allows")
	ErrNotConfigured = errors.New("the shared secret is not accepted")
)

// Live is what holds the connections. It is called while the registry is locked, so that
// no machine can connect between a change and its effect; it must not wait for the network.
type Live interface {
	// UsesSharedSecret says whether a machine of this name is connected with the shared secret.
	UsesSharedSecret(clientID string) bool
	// Apply gives a machine's connection its new state and scope.
	Apply(clientID, state, scope string)
	// Cut closes a machine's connection, whichever way it was made.
	Cut(clientID string, revoked bool)
	// CutSharedSecret closes all connections made with the shared secret.
	CutSharedSecret()
}

// Registry is the machines this server knows.
type Registry struct {
	store      *database.DeviceStore
	key        ed25519.PrivateKey
	configured bool // there is a shared secret
	now        func() time.Time

	// Set before the first request.
	live     Live
	onChange func()

	mu       sync.Mutex
	accepted bool // the switch
}

// Open reads the machines, and the server's own key from keyFile, which it makes at the
// first start. Machines know the server by that key. So once there are machines, a key that
// is missing or another one is an error, and not a reason to make a new one.
func Open(db *gorm.DB, keyFile string, sharedSecret bool, now func() time.Time) (*Registry, error) {
	if keyFile == "" {
		return nil, errors.New("no identity key file is configured")
	}
	r := &Registry{store: database.NewDeviceStore(db), configured: sharedSecret, now: now}
	known, err := r.store.Devices()
	if err != nil {
		return nil, err
	}
	pinned, _, err := r.store.Setting(settingServerKey)
	if err != nil {
		return nil, err
	}
	r.key, err = readKey(keyFile)
	switch {
	case errors.Is(err, errNoKey) && len(known) > 0:
		return nil, fmt.Errorf("the identity key %s is missing, and %d registered machines know this server by it; restore it from a backup", keyFile, len(known))
	case errors.Is(err, errNoKey):
		if r.key, err = createKey(keyFile); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	}
	if print := deviceauth.Fingerprint(r.ServerKey()); print != pinned {
		if len(known) > 0 {
			return nil, fmt.Errorf("the identity key %s is not the one that %d registered machines know this server by; restore it from a backup", keyFile, len(known))
		}
		if err := r.store.SetSetting(settingServerKey, print); err != nil {
			return nil, err
		}
	}
	value, stored, err := r.store.Setting(settingAccepted)
	if err != nil {
		return nil, err
	}
	r.accepted = !stored || value == strconv.FormatBool(true)
	return r, nil
}

// SetLive attaches the connections. Called during server wiring.
func (r *Registry) SetLive(l Live) { r.live = l }

// SetOnChange sets what is called after every change to what Devices and SharedSecret say.
func (r *Registry) SetOnChange(f func()) { r.onChange = f }

func (r *Registry) changed() {
	if r.onChange != nil {
		r.onChange()
	}
}

// ServerKey is the public half of the server's own key.
func (r *Registry) ServerKey() ed25519.PublicKey { return r.key.Public().(ed25519.PublicKey) }

// PrivateKey signs the commands (cmdsig.NewKeySigner).
func (r *Registry) PrivateKey() ed25519.PrivateKey { return r.key }

// --- Registering ---

// NewCode makes a pairing code, which can lead to no more than scope.
func (r *Registry) NewCode(scope, ownerSub, owner string) (code string, expires time.Time, err error) {
	code, err = deviceauth.NewCode()
	if err != nil {
		return "", time.Time{}, err
	}
	plain, err := deviceauth.NormalizeCode(code)
	if err != nil {
		return "", time.Time{}, err
	}
	source := database.SourceCode
	if scope == deviceauth.ScopeReporting {
		source = database.SourceSelf
	}
	now := r.now()
	expires = now.Add(CodeLifetime)
	r.mu.Lock()
	defer r.mu.Unlock()
	err = r.store.CreateCode(database.PairingCode{
		Hash: deviceauth.HashCode(plain), Scope: scope, Source: source,
		Owner: owner, OwnerSub: ownerSub, ExpiresAt: expires.UnixMilli(),
	}, now, MaxCodes)
	return code, expires, err
}

// Register adds a machine that has a pairing code. The errors are ErrBadRequest and those
// of database.DeviceStore.Register.
func (r *Registry) Register(reg deviceauth.Registration) (deviceauth.Registered, database.Device, error) {
	refuse := func(err error) (deviceauth.Registered, database.Device, error) {
		return deviceauth.Registered{}, database.Device{}, err
	}
	now := r.now()
	key, err := reg.Verify(now)
	if err == nil {
		err = manageable(reg.Name)
	}
	if err != nil {
		return refuse(fmt.Errorf("%w: %w", ErrBadRequest, err))
	}
	code, err := deviceauth.NormalizeCode(reg.Code)
	if err != nil {
		return refuse(fmt.Errorf("%w: %w", ErrBadRequest, err))
	}
	d, err := r.newDevice(reg.Name, key)
	if err != nil {
		return refuse(err)
	}

	r.mu.Lock()
	// A name in use with the shared secret has to move by itself (Migrate). Otherwise a code
	// would be enough to push another machine out.
	d, err = r.store.Register(d, deviceauth.HashCode(code), now, r.live.UsesSharedSecret(reg.Name), MaxPending)
	r.mu.Unlock()
	if err != nil {
		return refuse(err)
	}
	r.changed()
	return r.registered(d), d, nil
}

// manageable refuses the names that deviceauth allows, but that lead elsewhere in the path
// of a request, so that nobody could approve or delete the machine.
func manageable(name string) error {
	if name == "." || name == ".." {
		return deviceauth.ErrBadName
	}
	return deviceauth.CheckName(name)
}

// Migrate registers a machine that is connected with the shared secret, and proved that it
// has the key. apply is called when that is done, before anything else can change.
func (r *Registry) Migrate(clientID, publicKey, signature, nonce string, apply func(database.Device)) (deviceauth.Registered, database.Device, error) {
	key, err := deviceauth.DecodeKey(publicKey)
	if err == nil {
		err = manageable(clientID)
	}
	if err == nil {
		err = deviceauth.VerifyMigration(key, signature, clientID, nonce)
	}
	if err != nil {
		return deviceauth.Registered{}, database.Device{}, err
	}
	d, err := r.newDevice(clientID, key)
	if err != nil {
		return deviceauth.Registered{}, database.Device{}, err
	}
	d.Scope, d.MaxScope, d.Source = deviceauth.ScopeFull, deviceauth.ScopeFull, database.SourceMigrated
	d.LastSeenAt = d.CreatedAt

	r.mu.Lock()
	if err = r.store.CreateDevice(d); err == nil {
		apply(d)
	}
	r.mu.Unlock()
	if err != nil {
		return deviceauth.Registered{}, database.Device{}, err
	}
	r.changed()
	return r.registered(d), d, nil
}

// UndoMigration forgets a machine that couldn't be told that it is registered. It would
// come back with the shared secret, and be refused for good.
func (r *Registry) UndoMigration(d database.Device) error {
	r.mu.Lock()
	now, err := r.store.Device(d.ClientID)
	if err == nil && now.PublicKey == d.PublicKey && now.State == deviceauth.StatePending {
		err = r.store.DeleteDevice(d.ClientID)
	}
	r.mu.Unlock()
	r.changed()
	if errors.Is(err, database.ErrNoDevice) {
		return nil
	}
	return err
}

func (r *Registry) newDevice(name string, key ed25519.PublicKey) (database.Device, error) {
	nonce, err := deviceauth.NewNonce()
	return database.Device{
		ClientID: name, PublicKey: deviceauth.EncodeKey(key), Nonce: nonce,
		State: deviceauth.StatePending, CreatedAt: r.now().UnixMilli(),
	}, err
}

func (r *Registry) registered(d database.Device) deviceauth.Registered {
	return deviceauth.Registered{ServerKey: deviceauth.EncodeKey(r.ServerKey()), Nonce: d.Nonce, State: d.State}
}

// --- Connecting ---

// Authenticate checks a machine's proof. ErrRevoked is only for somebody who has the key.
func (r *Registry) Authenticate(s deviceauth.Session, signature string) (database.Device, error) {
	d, err := r.store.Device(s.Name)
	if err != nil && !errors.Is(err, database.ErrNoDevice) {
		return database.Device{}, err
	}
	// An unknown name takes as long as a wrong signature.
	key := r.ServerKey()
	if err == nil {
		known, decodeErr := deviceauth.DecodeKey(d.PublicKey)
		if decodeErr != nil {
			return database.Device{}, decodeErr
		}
		key = known
	}
	if verifyErr := s.VerifyConnect(key, signature, r.ServerKey()); verifyErr != nil || err != nil {
		return database.Device{}, ErrRefused
	}
	if d.State == deviceauth.StateRevoked {
		return database.Device{}, ErrRevoked
	}
	return d, nil
}

// Admit calls add for a machine that was authenticated, with what is known of it now. No
// change can come between that and add.
func (r *Registry) Admit(was database.Device, add func(database.Device)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, err := r.store.Device(was.ClientID)
	switch {
	case errors.Is(err, database.ErrNoDevice):
		return ErrRefused
	case err != nil:
		return err
	case d.PublicKey != was.PublicKey:
		return ErrRefused
	case d.State == deviceauth.StateRevoked:
		return ErrRevoked
	}
	if d, err = r.store.UpdateDevice(d.ClientID, map[string]any{"last_seen_at": r.now().UnixMilli()}); err != nil {
		return err
	}
	add(d)
	return nil
}

// AdmitSharedSecret calls add for a machine that proved it has the shared secret, unless
// that isn't accepted, or the name has a key: then only the key will do, in any state.
func (r *Registry) AdmitSharedSecret(clientID string, add func()) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.configured || !r.accepted {
		return ErrNotConfigured
	}
	switch _, err := r.store.Device(clientID); {
	case err == nil:
		return database.ErrNameTaken
	case !errors.Is(err, database.ErrNoDevice):
		return err
	}
	add()
	return nil
}

// Seen notes that a machine is connected, or was until now.
func (r *Registry) Seen(clientID string) error {
	_, err := r.store.UpdateDevice(clientID, map[string]any{"last_seen_at": r.now().UnixMilli()})
	if errors.Is(err, database.ErrNoDevice) {
		return nil
	}
	return err
}

// SetSharedSecretPresent keeps what a machine says about its own configuration.
func (r *Registry) SetSharedSecretPresent(clientID string, present bool) error {
	_, err := r.store.UpdateDevice(clientID, map[string]any{"shared_secret_present": present})
	if err == nil {
		r.changed()
	}
	return err
}

// --- Managing ---

// Devices lists the registered machines.
func (r *Registry) Devices() ([]database.Device, error) { return r.store.Devices() }

// Fingerprint names a machine's key in full.
func (r *Registry) Fingerprint(d database.Device) string {
	key, err := deviceauth.DecodeKey(d.PublicKey)
	if err != nil {
		return ""
	}
	return deviceauth.Fingerprint(key)
}

// CheckNumber is what the machine shows too, for people to compare.
func (r *Registry) CheckNumber(d database.Device) string {
	key, err := deviceauth.DecodeKey(d.PublicKey)
	if err != nil {
		return ""
	}
	return deviceauth.CheckNumber(key, r.ServerKey(), d.Nonce)
}

// Approve gives a machine a scope, whatever its state. fingerprint is the key that the
// administrator saw. It returns the machine as it was, and as it is.
func (r *Registry) Approve(clientID, scope, fingerprint, by string) (before, after database.Device, err error) {
	r.mu.Lock()
	before, err = r.store.Device(clientID)
	switch {
	case err != nil:
	case fingerprint == "" || fingerprint != r.Fingerprint(before):
		err = ErrKeyChanged
	case scope != deviceauth.ScopeReporting && before.MaxScope != deviceauth.ScopeFull:
		err = ErrScopeTooWide
	default:
		after, err = r.store.UpdateDevice(clientID, map[string]any{
			"state": deviceauth.StateApproved, "scope": scope,
			"approved_at": r.now().UnixMilli(), "approved_by": by,
		})
		if err == nil {
			r.live.Apply(clientID, after.State, after.Scope)
		}
	}
	r.mu.Unlock()
	if err == nil {
		r.changed()
	}
	return before, after, err
}

// Revoke refuses a machine from now on, and closes its connection.
func (r *Registry) Revoke(clientID string) (database.Device, error) {
	r.mu.Lock()
	d, err := r.store.UpdateDevice(clientID, map[string]any{"state": deviceauth.StateRevoked})
	if err == nil {
		r.live.Cut(clientID, true)
	}
	r.mu.Unlock()
	if err == nil {
		r.changed()
	}
	return d, err
}

// Delete forgets a machine, and closes its connection.
func (r *Registry) Delete(clientID string) error {
	r.mu.Lock()
	err := r.store.DeleteDevice(clientID)
	if err == nil {
		r.live.Cut(clientID, false)
	}
	r.mu.Unlock()
	if err == nil {
		r.changed()
	}
	return err
}

// SharedSecret says whether there is a shared secret, and whether machines may use it.
func (r *Registry) SharedSecret() (configured, accepted bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.configured, r.configured && r.accepted
}

// SetSharedSecretAccepted is the switch. Off closes the connections that use the secret.
func (r *Registry) SetSharedSecretAccepted(accepted bool) error {
	r.mu.Lock()
	var err error
	if accepted && !r.configured {
		err = ErrNotConfigured
	} else if err = r.store.SetSetting(settingAccepted, strconv.FormatBool(accepted)); err == nil {
		r.accepted = accepted
		if !accepted {
			r.live.CutSharedSecret()
		}
	}
	r.mu.Unlock()
	if err == nil {
		r.changed()
	}
	return err
}

// Sweep forgets the machines that came with a code, were never approved, and weren't seen
// for PendingLifetime. It returns those.
func (r *Registry) Sweep(connected func(clientID string) bool) ([]database.Device, error) {
	r.mu.Lock()
	gone, err := r.sweep(connected)
	r.mu.Unlock()
	if len(gone) > 0 {
		r.changed()
	}
	return gone, err
}

func (r *Registry) sweep(connected func(clientID string) bool) (gone []database.Device, err error) {
	stale, err := r.store.WaitingSince(r.now().Add(-PendingLifetime))
	if err != nil {
		return nil, err
	}
	for _, d := range stale {
		// It may have been connected all the time.
		if connected(d.ClientID) {
			if err := r.Seen(d.ClientID); err != nil {
				return gone, err
			}
			continue
		}
		if err := r.store.DeleteDevice(d.ClientID); err != nil {
			return gone, err
		}
		gone = append(gone, d)
	}
	return gone, nil
}
