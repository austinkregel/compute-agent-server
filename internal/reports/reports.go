// Package reports keeps the diagnostics reports that devices send.
//
// A report holds a device's full logs, network names and serial numbers, so the
// directory and its files are readable by the server's own user only, and nothing
// serves them back over HTTP: they are read on the host.
package reports

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// MaxBytes is the largest report accepted, compressed as it is sent.
	MaxBytes = 32 << 20
	// Keep is how many reports are kept. The oldest go first, so that signed-in
	// devices can't fill the disk: at most Keep*MaxBytes.
	Keep = 30

	prefix   = "report-"
	suffix   = ".txt.gz"
	incoming = ".incoming-"
)

// ErrNotGzip is returned for a body that isn't a gzip stream.
var ErrNotGzip = errors.New("reports: not gzip")

var gzipMagic = []byte{0x1f, 0x8b}

// Store writes reports into one directory.
type Store struct {
	dir string
	mu  sync.Mutex
	now func() time.Time
}

// Open creates the directory if needed, and clears what uploads cut short by a
// crash have left there.
func Open(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("reports: empty path")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("reports: create directory: %w", err)
	}
	// MkdirAll leaves the mode of a directory that is there already.
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("reports: make directory private: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reports: read directory: %w", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), incoming) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return nil, fmt.Errorf("reports: clear unfinished upload: %w", err)
			}
		}
	}
	return &Store{dir: dir, now: time.Now}, nil
}

// Saved describes a stored report.
type Saved struct {
	Name string
	Size int64
	// Removed names the older reports that made room for it.
	Removed []string
}

// Save stores a gzip-compressed report under a name of the server's choosing. A
// report appears under that name only once all of it is on the disk. An error from
// body, such as *http.MaxBytesError, is wrapped.
//
// The contents are not decompressed: only the first bytes are checked.
func (s *Store) Save(body io.Reader) (Saved, error) {
	in := bufio.NewReader(body)
	head, err := in.Peek(len(gzipMagic))
	if err != nil && !errors.Is(err, io.EOF) {
		return Saved{}, fmt.Errorf("reports: receive: %w", err)
	}
	if !bytes.Equal(head, gzipMagic) {
		return Saved{}, ErrNotGzip
	}

	// CreateTemp makes it 0600.
	f, err := os.CreateTemp(s.dir, incoming+"*")
	if err != nil {
		return Saved{}, fmt.Errorf("reports: create: %w", err)
	}
	defer os.Remove(f.Name()) // Fails once it has been renamed.
	size, err := io.Copy(f, in)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return Saved{}, fmt.Errorf("reports: receive: %w", err)
	}

	var id [4]byte
	if _, err := rand.Read(id[:]); err != nil {
		return Saved{}, fmt.Errorf("reports: name: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Names sort by age.
	name := prefix + s.now().UTC().Format("20060102T150405.000Z") + "-" + hex.EncodeToString(id[:]) + suffix
	if err := os.Rename(f.Name(), filepath.Join(s.dir, name)); err != nil {
		return Saved{}, fmt.Errorf("reports: store: %w", err)
	}
	saved := Saved{Name: name, Size: size}
	saved.Removed, err = s.prune()
	return saved, err
}

// prune removes the oldest reports beyond Keep. Files with other names are not touched.
func (s *Store) prune() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("reports: read directory: %w", err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) && strings.HasSuffix(e.Name(), suffix) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	var removed []string
	for len(names) > Keep {
		if err := os.Remove(filepath.Join(s.dir, names[0])); err != nil {
			return removed, fmt.Errorf("reports: remove oldest: %w", err)
		}
		removed = append(removed, names[0])
		names = names[1:]
	}
	return removed, nil
}
