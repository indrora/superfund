package keys

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/indrora/superfund/internal/fsutil"
	"golang.org/x/crypto/ssh"
)

func genKey(t *testing.T, comment string) (ssh.PublicKey, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
	if comment != "" {
		line += " " + comment
	}
	return sp, line
}

func quiet() *log.Logger { return log.New(io.Discard) }

func TestParse(t *testing.T) {
	p1, l1 := genKey(t, "alice@laptop")
	_, l2 := genKey(t, "")
	data := "# header\n\n" + l1 + "\r\n" + `restrict,command="x" ` + l2 + "\n" + l1 + "\n"
	ks, err := Parse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(ks) != 3 {
		t.Fatalf("got %d keys", len(ks))
	}
	s := NewSet(ks)
	if s.Len() != 2 {
		t.Fatalf("set len %d, want 2 (duplicate collapsed)", s.Len())
	}
	k, ok := s.Lookup(p1)
	if !ok || k.Name() != "alice@laptop" {
		t.Fatalf("lookup = %+v, %v", k, ok)
	}
	if n := s.Keys()[1].Name(); !strings.HasPrefix(n, "SHA256:") || len(n) != len("SHA256:")+12 {
		t.Fatalf("short name = %q", n)
	}

	if _, err := Parse([]byte(l1 + "\nnot a key\n")); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("want line 2 error, got %v", err)
	}
	var nilSet *Set
	if nilSet.Has("x") || nilSet.Len() != 0 {
		t.Fatal("nil set should be empty")
	}
}

func TestFileAddRemove(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys")
	f, err := OpenFile(path, quiet())
	if err != nil {
		t.Fatal(err)
	}
	if f.Set().Len() != 0 {
		t.Fatal("missing file should be empty")
	}

	p1, l1 := genKey(t, "one")
	_, l2 := genKey(t, "two")
	if _, err := f.Add(l1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Add(l1); !errors.Is(err, ErrExists) {
		t.Fatalf("dup add: %v", err)
	}
	// A hand-written comment survives edits.
	data, _ := os.ReadFile(path)
	if err := os.WriteFile(path, append([]byte("# keep me\n"), data...), 0o644); err != nil {
		t.Fatal(err)
	}
	k2, err := f.Add(l2)
	if err != nil {
		t.Fatal(err)
	}
	if f.Set().Len() != 2 {
		t.Fatalf("len = %d", f.Set().Len())
	}

	removed, err := f.Remove(Fingerprint(p1))
	if err != nil || len(removed) != 1 {
		t.Fatalf("remove: %v %v", removed, err)
	}
	if _, err := f.Remove(Fingerprint(p1)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second remove: %v", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "# keep me\n"+k2.AuthorizedLine()+"\n" {
		t.Fatalf("file = %q", got)
	}
	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Fatalf("no backup: %v", err)
	}
}

// TestFileEditKeepsHandEdits checks that Add and Remove refuse to write
// when the keyfile was changed by hand while they ran, instead of
// overwriting (and so silently dropping) the hand edit.
func TestFileEditKeepsHandEdits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys")
	p1, l1 := genKey(t, "one")
	if err := os.WriteFile(path, []byte(l1+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := OpenFile(path, quiet())
	if err != nil {
		t.Fatal(err)
	}
	// Each edit races a hand edit that appends a comment line.
	editHook = func() {
		data, err := os.ReadFile(path)
		if err == nil {
			err = os.WriteFile(path, append(data, "# by hand\n"...), 0o644)
		}
		if err != nil {
			t.Error(err)
		}
	}
	defer func() { editHook = nil }()

	_, l2 := genKey(t, "two")
	if _, err := f.Add(l2); !errors.Is(err, fsutil.ErrChanged) {
		t.Errorf("Add during a hand edit: err = %v", err)
	}
	if _, err := f.Remove(Fingerprint(p1)); !errors.Is(err, fsutil.ErrChanged) {
		t.Errorf("Remove during a hand edit: err = %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != l1+"\n# by hand\n# by hand\n" {
		t.Fatalf("hand edits lost: file = %q", got)
	}
}

func TestFileRefusesBrokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(path, []byte("garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFile(path, quiet()); err == nil {
		t.Fatal("OpenFile should fail on a broken keyfile")
	}

	// Start valid, then break it: Reload keeps the old set, edits refuse.
	_, l1 := genKey(t, "one")
	if err := os.WriteFile(path, []byte(l1+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := OpenFile(path, quiet())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(l1+"\ngarbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.Reload(); err == nil {
		t.Fatal("Reload should report the parse error")
	}
	if f.Set().Len() != 1 {
		t.Fatal("previous set should be kept")
	}
	_, l2 := genKey(t, "two")
	if _, err := f.Add(l2); err == nil {
		t.Fatal("Add should refuse to edit a broken file")
	}
}

func TestWatch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys")
	f, err := OpenFile(path, quiet())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Watch(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, l1 := genKey(t, "one")
	if err := os.WriteFile(path, []byte(l1+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for f.Set().Len() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("watcher did not pick up the change")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
