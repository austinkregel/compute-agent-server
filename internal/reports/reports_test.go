package reports

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

var report = append([]byte{0x1f, 0x8b}, "the rest"...)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "device-reports")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestSaveKeepsItPrivate(t *testing.T) {
	s, dir := open(t)
	saved, err := s.Save(bytes.NewReader(report))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, saved.Name))
	if err != nil || !bytes.Equal(got, report) || saved.Size != int64(len(report)) {
		t.Fatalf("stored %q (%d bytes), %v", got, saved.Size, err)
	}
	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, saved.Name): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %o, want %o", path, info.Mode().Perm(), want)
		}
	}
}

func TestSaveRefusesOtherThings(t *testing.T) {
	s, dir := open(t)
	for _, body := range []string{"", "\x1f", "plain text"} {
		if _, err := s.Save(strings.NewReader(body)); !errors.Is(err, ErrNotGzip) {
			t.Errorf("%q: %v", body, err)
		}
	}
	if names := files(t, dir); len(names) != 0 {
		t.Errorf("left %v", names)
	}
}

func TestSaveLeavesNothingOfACutUpload(t *testing.T) {
	s, dir := open(t)
	cut := errors.New("cut")
	_, err := s.Save(io.MultiReader(bytes.NewReader(report), iotest.ErrReader(cut)))
	if !errors.Is(err, cut) {
		t.Fatalf("err = %v", err)
	}
	if names := files(t, dir); len(names) != 0 {
		t.Errorf("left %v", names)
	}
}

func TestSaveRemovesTheOldest(t *testing.T) {
	s, dir := open(t)
	other := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { at = at.Add(time.Second); return at }
	var first string
	for i := 0; i < Keep+1; i++ {
		saved, err := s.Save(bytes.NewReader(report))
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case i == 0:
			first = saved.Name
		case i < Keep && len(saved.Removed) != 0:
			t.Fatalf("report %d removed %v", i, saved.Removed)
		case i == Keep && (len(saved.Removed) != 1 || saved.Removed[0] != first):
			t.Fatalf("removed %v, want %s", saved.Removed, first)
		}
	}
	if n := len(files(t, dir)); n != Keep+1 {
		t.Errorf("%d files, want %d reports and the other file", n, Keep)
	}
}

func TestOpenClearsUnfinishedUploads(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, incoming+"1"), report, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err != nil {
		t.Fatal(err)
	}
	if names := files(t, dir); len(names) != 0 {
		t.Errorf("left %v", names)
	}
}

func TestListAndRead(t *testing.T) {
	s, dir := open(t)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { at = at.Add(time.Hour); return at }
	var names []string
	for i := 0; i < 2; i++ {
		saved, err := s.Save(bytes.NewReader(report))
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, saved.Name)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	list, err := s.List()
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if list[0].Name != names[1] || !list[0].ReceivedAt.Equal(at) || list[0].Size != int64(len(report)) {
		t.Errorf("newest = %+v", list[0])
	}

	f, err := s.Read(names[0])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got, err := io.ReadAll(f); err != nil || !bytes.Equal(got, report) {
		t.Errorf("read %q, %v", got, err)
	}
	for _, name := range []string{"", "notes.txt", "../" + names[0], "report-20260101T000000.000Z-00000000.txt.gz"} {
		if _, err := s.Read(name); !errors.Is(err, ErrNotFound) {
			t.Errorf("%q: %v", name, err)
		}
	}
}
