package database

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/austinkregel/compute-agent/pkg/deviceauth"
)

var (
	ErrNoDevice       = errors.New("no such device")
	ErrBadCode        = errors.New("no such pairing code")
	ErrNameTaken      = errors.New("the name is registered already")
	ErrTooManyPending = errors.New("too many devices wait for approval")
	ErrTooManyCodes   = errors.New("too many open pairing codes")
)

// DeviceStore keeps the registered machines, the open pairing codes and the settings
// that go with them. What may happen to a machine is up to internal/devices.
type DeviceStore struct{ db *gorm.DB }

// NewDeviceStore wraps a GORM DB.
func NewDeviceStore(db *gorm.DB) *DeviceStore { return &DeviceStore{db: db} }

// Device returns one machine, or ErrNoDevice.
func (s *DeviceStore) Device(clientID string) (Device, error) { return device(s.db, clientID) }

func device(db *gorm.DB, clientID string) (Device, error) {
	var found []Device
	if err := db.Where("client_id = ?", clientID).Limit(1).Find(&found).Error; err != nil {
		return Device{}, fmt.Errorf("lookup device: %w", err)
	}
	if len(found) == 0 {
		return Device{}, ErrNoDevice
	}
	return found[0], nil
}

// Devices returns all machines by name.
func (s *DeviceStore) Devices() ([]Device, error) {
	var all []Device
	if err := s.db.Order("client_id").Find(&all).Error; err != nil {
		return nil, fmt.Errorf("list devices: %w", err)
	}
	return all, nil
}

// CreateDevice adds a machine, unless the name is taken.
func (s *DeviceStore) CreateDevice(d Device) error {
	return s.db.Transaction(func(tx *gorm.DB) error { return createDevice(tx, d) })
}

func createDevice(tx *gorm.DB, d Device) error {
	switch _, err := device(tx, d.ClientID); {
	case err == nil:
		return ErrNameTaken
	case !errors.Is(err, ErrNoDevice):
		return err
	}
	if err := tx.Create(&d).Error; err != nil {
		return fmt.Errorf("create device: %w", err)
	}
	return nil
}

// Register uses up a code and adds the machine as the code allows. It does both or
// neither, so the code stays good when the name is taken or too many are waiting.
func (s *DeviceStore) Register(d Device, codeHash string, now time.Time, taken bool, maxPending int64) (Device, error) {
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var codes []PairingCode
		if err := tx.Where("hash = ? AND expires_at > ?", codeHash, now.UnixMilli()).Limit(1).Find(&codes).Error; err != nil {
			return fmt.Errorf("lookup pairing code: %w", err)
		}
		if len(codes) == 0 {
			return ErrBadCode
		}
		// Whoever deletes the row has the code. A second use at the same time finds none.
		used := tx.Where("hash = ?", codeHash).Delete(&PairingCode{})
		if used.Error != nil {
			return fmt.Errorf("use pairing code: %w", used.Error)
		}
		if used.RowsAffected != 1 {
			return ErrBadCode
		}
		if taken {
			return ErrNameTaken
		}
		code := codes[0]
		d.Scope, d.MaxScope, d.Source, d.Owner = code.Scope, code.Scope, code.Source, code.Owner
		if err := createDevice(tx, d); err != nil {
			return err
		}
		var waiting int64
		if err := waitingByCode(tx.Model(&Device{})).Count(&waiting).Error; err != nil {
			return fmt.Errorf("count pending devices: %w", err)
		}
		if waiting > maxPending {
			return ErrTooManyPending
		}
		return nil
	})
	return d, err
}

// waitingByCode selects the pending machines that came with a code. Those that moved off
// the shared secret were trusted before, so they are neither limited nor forgotten.
func waitingByCode(db *gorm.DB) *gorm.DB {
	return db.Where("state = ? AND source <> ?", deviceauth.StatePending, SourceMigrated)
}

// UpdateDevice changes some columns of a machine, and returns it as it is then.
func (s *DeviceStore) UpdateDevice(clientID string, columns map[string]any) (Device, error) {
	res := s.db.Model(&Device{}).Where("client_id = ?", clientID).Updates(columns)
	if res.Error != nil {
		return Device{}, fmt.Errorf("update device: %w", res.Error)
	}
	return s.Device(clientID)
}

// DeleteDevice forgets a machine.
func (s *DeviceStore) DeleteDevice(clientID string) error {
	res := s.db.Where("client_id = ?", clientID).Delete(&Device{})
	if res.Error != nil {
		return fmt.Errorf("delete device: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return ErrNoDevice
	}
	return nil
}

// WaitingSince returns the pending machines that came with a code and that were last seen
// before the given time.
func (s *DeviceStore) WaitingSince(before time.Time) ([]Device, error) {
	var out []Device
	ms := before.UnixMilli()
	if err := waitingByCode(s.db).Where("created_at < ? AND last_seen_at < ?", ms, ms).Find(&out).Error; err != nil {
		return nil, fmt.Errorf("list stale devices: %w", err)
	}
	return out, nil
}

// CreateCode adds a pairing code, unless its owner has too many open ones. Those that
// expired are forgotten.
func (s *DeviceStore) CreateCode(code PairingCode, now time.Time, maxOpen int64) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("expires_at <= ?", now.UnixMilli()).Delete(&PairingCode{}).Error; err != nil {
			return fmt.Errorf("forget pairing codes: %w", err)
		}
		var open int64
		if err := tx.Model(&PairingCode{}).Where("owner_sub = ?", code.OwnerSub).Count(&open).Error; err != nil {
			return fmt.Errorf("count pairing codes: %w", err)
		}
		if open >= maxOpen {
			return ErrTooManyCodes
		}
		if err := tx.Create(&code).Error; err != nil {
			return fmt.Errorf("create pairing code: %w", err)
		}
		return nil
	})
}

// Setting returns a stored setting, and whether there is one.
func (s *DeviceStore) Setting(name string) (string, bool, error) {
	var found []Setting
	if err := s.db.Where("name = ?", name).Limit(1).Find(&found).Error; err != nil {
		return "", false, fmt.Errorf("read setting %s: %w", name, err)
	}
	if len(found) == 0 {
		return "", false, nil
	}
	return found[0].Value, true, nil
}

// SetSetting stores a setting.
func (s *DeviceStore) SetSetting(name, value string) error {
	if err := s.db.Save(&Setting{Name: name, Value: value}).Error; err != nil {
		return fmt.Errorf("store setting %s: %w", name, err)
	}
	return nil
}
