package app

import (
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/log/v2"
	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"golang.org/x/crypto/ssh"
)

func keyLine(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, _ := ssh.NewPublicKey(pub)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))) + " admin"
}

func writeConfig(t *testing.T, dir, extra string) string {
	t.Helper()
	p := filepath.Join(dir, "config.toml")
	src := "[repos]\nkeyfile = \"keys\"\nroot = \"data\"\n" + extra
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNewReloadClose(t *testing.T) {
	dir := t.TempDir()
	p := writeConfig(t, dir, "")
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(cfg, log.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	if a.Admins().Len() != 0 {
		t.Fatal("unexpected admins")
	}

	// Add an admin and a mirror, then reload.
	admin := keyLine(t)
	extra := "\n[[repos.mirror]]\nname = \"up\"\nupstream = \"https://example.com/x.git\"\n"
	if err := os.WriteFile(p, []byte("[server]\nadmin_keys = [\""+admin+"\"]\n[repos]\nkeyfile = \"keys\"\nroot = \"data\"\n"+extra), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	if a.Admins().Len() != 1 {
		t.Fatal("admin not loaded on reload")
	}
	if meta, err := a.Repos.Get("up"); err != nil || !meta.Mirror {
		t.Fatalf("mirror repo = %+v, %v", meta, err)
	}
	evs, _, err := a.Events.List(events.Query{Type: events.TypeRepoCreate})
	if err != nil || len(evs) != 1 || evs[0].Repo != "up" {
		t.Fatalf("events = %+v %v", evs, err)
	}

	// A broken config is rejected and the running one is kept.
	if err := os.WriteFile(p, []byte("[server]\nbogus = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.Reload(); err == nil {
		t.Fatal("bad reload accepted")
	}
	if a.Admins().Len() != 1 {
		t.Fatal("bad reload changed state")
	}

	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	// The same root can be opened again after Close.
	a2, err := New(cfg, log.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	if !a2.Repos.Exists("up") {
		t.Fatal("state not persisted")
	}
	_ = a2.Close()
}
