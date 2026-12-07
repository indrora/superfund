package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f")

	if err := WriteFileAtomic(p, []byte("one"), 0o644, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("no backup expected for a new file, stat err = %v", err)
	}
	if err := WriteFileAtomic(p, []byte("two"), 0o644, true); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "two" {
		t.Fatalf("content = %q", b)
	}
	if b, _ := os.ReadFile(p + ".bak"); string(b) != "one" {
		t.Fatalf("backup = %q", b)
	}

	// No temp files left behind.
	ents, _ := os.ReadDir(dir)
	if len(ents) != 2 {
		t.Fatalf("dir has %d entries, want 2", len(ents))
	}
}

func TestEditFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")

	// A missing file is passed as nil and created without a backup.
	err := EditFile(p, 0o644, func(old []byte) ([]byte, error) {
		if old != nil {
			t.Errorf("missing file passed as %q", old)
		}
		return []byte("one"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("no backup expected for a new file, stat err = %v", err)
	}

	// An existing file is passed as is and backed up.
	err = EditFile(p, 0o644, func(old []byte) ([]byte, error) { return append(old, " two"...), nil })
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "one two" {
		t.Fatalf("content = %q", b)
	}
	if b, _ := os.ReadFile(p + ".bak"); string(b) != "one" {
		t.Fatalf("backup = %q", b)
	}

	// A hand edit made while the edit runs wins; the edit is refused.
	err = EditFile(p, 0o644, func(old []byte) ([]byte, error) {
		if err := os.WriteFile(p, []byte("by hand"), 0o644); err != nil {
			t.Fatal(err)
		}
		return []byte("clobbered"), nil
	})
	if !errors.Is(err, ErrChanged) {
		t.Fatalf("concurrent edit: err = %v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != "by hand" {
		t.Fatalf("hand edit lost: content = %q", b)
	}

	// So does a file created by hand while the edit runs.
	q := filepath.Join(t.TempDir(), "g")
	err = EditFile(q, 0o644, func([]byte) ([]byte, error) {
		if err := os.WriteFile(q, []byte("by hand"), 0o644); err != nil {
			t.Fatal(err)
		}
		return []byte("clobbered"), nil
	})
	if !errors.Is(err, ErrChanged) {
		t.Fatalf("concurrent create: err = %v", err)
	}
}
