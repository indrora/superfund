package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// A reload keeps the running values of settings read only at startup, so
// what Config (and functl status) reports is what is in effect, and still
// applies the settings that reload hot.
func TestReloadKeepsStartupOnlySettings(t *testing.T) {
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
	defer a.Close()

	writeConfig(t, dir, "[search]\nworkers = 4\ndebounce = \"1s\"\n")
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	got := a.Config().Search
	if got.Workers != cfg.Search.Workers {
		t.Errorf("search.workers = %d after reload, want the running %d", got.Workers, cfg.Search.Workers)
	}
	if got.Debounce.D() != time.Second {
		t.Errorf("search.debounce = %s after reload, want 1s", got.Debounce)
	}
}

// freePort finds a port nothing is listening on. Racy in principle, but
// config rejects port 0, and nothing else here grabs ports.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// Run hooks the archive cache to the bus, so a deleted repo's cached
// archives go too (a push deleting the last branch publishes the same
// event as functl).
func TestRunDropsArchivesOnDelete(t *testing.T) {
	dir := t.TempDir()
	extra := fmt.Sprintf("[server.ssh]\nhost = \"127.0.0.1\"\nport = %d\n[server.http]\nhost = \"127.0.0.1\"\nport = %d\n",
		freePort(t), freePort(t))
	cfg, err := config.Load(writeConfig(t, dir, extra))
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(cfg, log.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	cached := filepath.Join(a.Repos.ArchiveCacheDir(), "gone")
	if err := os.MkdirAll(cached, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cached, "x.zip"), []byte("zip"), 0o640); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- a.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-ran; err != nil {
			t.Error(err)
		}
		_ = a.Close()
	}()

	ev, err := events.New(events.TypeRepoDelete, "gone", events.SystemActor, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Run subscribes a moment after it starts; publish until it's listening.
	for deadline := time.Now().Add(5 * time.Second); ; {
		_, _ = a.Bus.Publish(ev)
		time.Sleep(20 * time.Millisecond)
		if _, err := os.Stat(cached); errors.Is(err, os.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("deleted repo's archives are still cached")
		}
	}
}
