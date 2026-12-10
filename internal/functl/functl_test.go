package functl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/indrora/superfund/internal/archive"
	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/githost"
	"github.com/indrora/superfund/internal/keys"
	"github.com/indrora/superfund/internal/keys/keytest"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
	"github.com/indrora/superfund/internal/testenv"
)

type fixture struct {
	t         *testing.T
	f         *Functl
	b         Backend
	admin     githost.Identity
	user      githost.Identity // a push key that is not an admin
	as        githost.Identity // who run runs as; the admin unless a test says otherwise
	reloads   int
	reloadErr error
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	logger := log.New(io.Discard)
	repos, st := testenv.Repos(t, filepath.Join(dir, "data"), logger)
	kf, err := keys.OpenFile(filepath.Join(dir, "keys"), logger)
	if err != nil {
		t.Fatal(err)
	}
	evlog := events.NewLog(st, 0, func(string) bool { return true })
	// App startup creates repos for configured mirrors; do the same.
	if _, err := repos.Create("upstream", repo.CreateOptions{Mirror: true}); err != nil {
		t.Fatal(err)
	}

	adminLine := keytest.New(t, "root").Line
	adminKey, _ := keys.ParseLine(adminLine)
	admins := keys.NewSet([]keys.Key{adminKey})

	cfg := config.Default()
	cfg.Path = filepath.Join(dir, "config.toml")
	cfg.Repos.Mirror = []config.MirrorConfig{{Name: "upstream", Upstream: "https://example.com/x.git"}}

	fx := &fixture{t: t, admin: githost.Identity{Key: adminKey, Admin: true, RemoteAddr: "192.0.2.1:5000"}}
	userKey, _ := keys.ParseLine(keytest.New(t, "alice").Line)
	fx.user = githost.Identity{Key: userKey, RemoteAddr: "192.0.2.2:5000"}
	fx.as = fx.admin
	bus := events.NewBus(evlog, logger)
	fx.b = Backend{
		Repos:   repos,
		Keys:    kf,
		Admins:  func() *keys.Set { return admins },
		Events:  evlog,
		Bus:     bus,
		Store:   st,
		Config:  func() *config.Config { return cfg },
		Reload:  func() error { fx.reloads++; return fx.reloadErr },
		Started: time.Now().Add(-time.Hour),
		Log:     logger,
		// The real push rules, as the app wires them.
		CanPush: (&githost.Service{Repos: repos, Bus: bus, Log: logger}).CanPush,
	}
	fx.f = New(fx.b)
	return fx
}

// run runs a functl command line and returns stdout, stderr and the exit code.
func (fx *fixture) run(args ...string) (string, string, int) {
	fx.t.Helper()
	var out, errb strings.Builder
	code := fx.f.Run(context.Background(), fx.as, args, &out, &errb)
	return out.String(), errb.String(), code
}

func (fx *fixture) ok(args ...string) string {
	fx.t.Helper()
	out, errs, code := fx.run(args...)
	if code != 0 {
		fx.t.Fatalf("functl %s: exit %d\n%s%s", strings.Join(args, " "), code, out, errs)
	}
	return out
}

func (fx *fixture) fail(code int, want string, args ...string) {
	fx.t.Helper()
	out, errs, got := fx.run(args...)
	if got != code || !strings.Contains(errs, want) {
		fx.t.Fatalf("functl %s: exit %d, stderr %q (stdout %q); want exit %d containing %q",
			strings.Join(args, " "), got, errs, out, code, want)
	}
}

func (fx *fixture) lastEvent(repoName string) events.Event {
	fx.t.Helper()
	evs, _, err := fx.b.Events.List(events.Query{Repo: repoName, Limit: 1})
	if err != nil || len(evs) == 0 {
		fx.t.Fatalf("no events for %q: %v", repoName, err)
	}
	return evs[0]
}

func TestHelpAndUsage(t *testing.T) {
	fx := newFixture(t)
	// Help is Cobra's: the root lists the top-level commands, a group lists
	// its subcommands, and a command shows its usage line and flags.
	for _, args := range [][]string{{}, {"help"}, {"--help"}, {"-h"}} {
		if out := fx.ok(args...); !strings.Contains(out, "manage repositories") || !strings.Contains(out, "show server status") {
			t.Fatalf("functl %v:\n%s", args, out)
		}
	}
	for _, args := range [][]string{{"help", "trash"}, {"trash", "--help"}, {"trash"}} {
		if out := fx.ok(args...); strings.Contains(out, "create") || !strings.Contains(out, "purge") {
			t.Fatalf("functl %v:\n%s", args, out)
		}
	}
	if out := fx.ok("help", "repo", "create"); !strings.Contains(out, "functl repo create <name>") || !strings.Contains(out, "--unlisted") {
		t.Fatalf("help repo create:\n%s", out)
	}
	if out := fx.ok("help"); strings.Contains(out, "completion") {
		t.Fatalf("help offers shell completion:\n%s", out)
	}
	fx.fail(2, "unknown command", "frobnicate")
	fx.fail(2, "unknown command", "repo", "frobnicate")
	fx.fail(2, "usage: functl repo lock <name>", "repo", "lock")
	fx.fail(2, "unknown flag: --bogus", "repo", "list", "--bogus")
	// Flags may come before or after the positional arguments.
	fx.ok("repo", "create", "--unlisted", "flags-first")
	fx.ok("repo", "create", "flags-last", "--unlisted")
	// Free text is not searched for flags once it has begun.
	fx.ok("repo", "describe", "flags-first", "--fast", "parser")
	if out := fx.ok("repo", "show", "flags-first"); !strings.Contains(out, "--fast parser") {
		t.Fatalf("description lost its dashes:\n%s", out)
	}
	// Nothing parsed in one invocation is left set in the next.
	fx.ok("repo", "list", "--all")
	if out := fx.ok("repo", "list"); strings.Contains(out, "trash is empty") {
		t.Fatalf("--all leaked into the next run:\n%s", out)
	}
}

func TestKeys(t *testing.T) {
	fx := newFixture(t)
	line := keytest.New(t, "bob@laptop").Line
	out := fx.ok(append([]string{"key", "add"}, strings.Fields(line)...)...) // unquoted, as ssh splits it
	if !strings.Contains(out, "bob@laptop") {
		t.Fatalf("add said %q", out)
	}
	k, _ := keys.ParseLine(line)
	if !fx.b.Keys.Set().Has(k.Fingerprint) {
		t.Fatal("key not in keyfile")
	}
	if ev := fx.lastEvent(""); ev.Type != events.TypeKeyAdd || ev.Actor.Name != "root" || ev.Actor.RemoteAddr == "" {
		t.Fatalf("event = %+v", ev)
	}
	fx.fail(1, "already present", append([]string{"key", "add"}, strings.Fields(line)...)...)
	fx.fail(1, "already an admin key", "key", "add", fx.admin.Key.AuthorizedLine())
	fx.fail(1, "not a valid public key", "key", "add", "ssh-ed25519", "nope")

	list := fx.ok("key", "list")
	if !strings.Contains(list, "admin") || !strings.Contains(list, k.Fingerprint) {
		t.Fatalf("list:\n%s", list)
	}

	fx.fail(1, "admin key", "key", "del", fx.admin.Key.Fingerprint)
	fx.ok("key", "del", strings.TrimPrefix(k.Fingerprint, "SHA256:")) // prefix is optional
	if fx.b.Keys.Set().Has(k.Fingerprint) {
		t.Fatal("key not removed")
	}
	if ev := fx.lastEvent(""); ev.Type != events.TypeKeyDel {
		t.Fatalf("event = %s", ev.Type)
	}
	fx.fail(1, "not found", "key", "del", k.Fingerprint)
}

func TestRepoLifecycle(t *testing.T) {
	fx := newFixture(t)
	fx.ok("repo", "create", "Junk", "--description", "first", "--unlisted")
	m, err := fx.b.Repos.Get("junk")
	if err != nil || m.Visibility != repo.Unlisted || m.Description != "first" {
		t.Fatalf("meta = %+v %v", m, err)
	}
	fx.fail(1, "already exists", "repo", "create", "junk")
	fx.fail(1, "printable", "repo", "create", "evil", "--description", "hi\x1b[2Jthere")
	if fx.b.Repos.Exists("evil") {
		t.Fatal("repo created despite a refused description")
	}
	fx.fail(1, "printable", "repo", "describe", "junk", "hi\x1b[2Jthere")
	fx.fail(1, "configured mirror", "repo", "create", "upstream")

	fx.ok("repo", "describe", "junk", "a", "longer", "--description-like", "text")
	if m, _ := fx.b.Repos.Get("junk"); m.Description != "a longer --description-like text" {
		t.Fatalf("description = %q", m.Description)
	}
	fx.ok("repo", "visibility", "junk", "public")
	fx.fail(2, "visibility must be", "repo", "visibility", "junk", "secret")
	fx.ok("repo", "set", "junk", "global-log", "off")
	if m, _ := fx.b.Repos.Get("junk"); m.ShowInGlobalLog() {
		t.Fatal("global-log off not applied")
	}
	fx.ok("repo", "hooks", "junk", "--enabled", "on", "--timeout", "5m", "--max-output", "4MiB")
	m, _ = fx.b.Repos.Get("junk")
	if m.Hooks.Enabled == nil || !*m.Hooks.Enabled || m.Hooks.Timeout.D() != 5*time.Minute || int64(*m.Hooks.MaxOutput) != 4<<20 {
		t.Fatalf("hooks = %+v", m.Hooks)
	}
	if out := fx.ok("repo", "hooks", "junk"); !strings.Contains(out, "overridden") {
		t.Fatalf("hooks show: %q", out)
	}
	fx.ok("repo", "hooks", "junk", "--reset")
	if m, _ := fx.b.Repos.Get("junk"); m.Hooks != (repo.HookOverrides{}) {
		t.Fatalf("reset left %+v", m.Hooks)
	}

	fx.ok("repo", "lock", "junk")
	if out := fx.ok("repo", "lock", "junk"); !strings.Contains(out, `locked is already "on"`) {
		t.Fatalf("relock said %q", out)
	}
	if ev := fx.lastEvent("junk"); ev.Type != events.TypeRepoLock || len(ev.Data) != 0 {
		t.Fatalf("event = %s %s", ev.Type, ev.Data)
	}
	if out := fx.ok("repo", "list"); !strings.Contains(out, "locked") {
		t.Fatalf("list:\n%s", out)
	}
	fx.ok("repo", "unlock", "junk")

	fx.fail(1, "no branch", "repo", "set-head", "junk", "dev")
	if out := fx.ok("repo", "show", "junk"); !strings.Contains(out, "HEAD") || !strings.Contains(out, "main") {
		t.Fatalf("show:\n%s", out)
	}

	before, _, _ := fx.b.Events.List(events.Query{Repo: "junk", Limit: 1000})
	fx.ok("repo", "rename", "junk", "treasure")
	after, _, _ := fx.b.Events.List(events.Query{Repo: "treasure", Limit: 1000})
	if len(after) != len(before)+1 || after[0].Type != events.TypeRepoRename {
		t.Fatalf("events before %d after %d (latest %s)", len(before), len(after), after[0].Type)
	}
	fx.fail(1, "configured mirror", "repo", "rename", "treasure", "upstream")
	fx.fail(1, "mirror", "repo", "delete", "upstream")

	out := fx.ok("repo", "delete", "treasure")
	if !strings.Contains(out, "trash restore") {
		t.Fatalf("delete said %q", out)
	}
	trash, _ := fx.b.Repos.Trash()
	if len(trash) != 1 {
		t.Fatalf("trash = %+v", trash)
	}
	id := trash[0].ID
	if out := fx.ok("repo", "list", "--all"); !strings.Contains(out, id) {
		t.Fatalf("list --all lacks trash:\n%s", out)
	}
	fx.ok("trash", "restore", id, "Recovered")
	if _, err := fx.b.Repos.Get("recovered"); err != nil {
		t.Fatal(err)
	}
	fx.ok("repo", "delete", "recovered")
	trash, _ = fx.b.Repos.Trash()
	fx.fail(2, "not both", "trash", "purge", trash[0].ID, "--expired")
	fx.ok("trash", "purge", trash[0].ID)
	if out := fx.ok("trash", "list"); !strings.Contains(out, "empty") {
		t.Fatalf("trash list: %q", out)
	}
	if out := fx.ok("trash", "purge", "--expired"); !strings.Contains(out, "nothing") {
		t.Fatalf("purge --expired: %q", out)
	}
}

func TestLogStatusReloadCache(t *testing.T) {
	fx := newFixture(t)
	for _, n := range []string{"a", "b", "c"} {
		fx.ok("repo", "create", n)
	}
	out := fx.ok("log", "-n", "2")
	if !strings.Contains(out, "more: functl log -n 2 --before") || strings.Count(out, "repo.create") != 2 {
		t.Fatalf("log:\n%s", out)
	}
	if out := fx.ok("log", "b", "--type", "repo."); !strings.Contains(out, "created by functl") || !strings.Contains(out, "192.0.2.1") {
		t.Fatalf("log b:\n%s", out)
	}
	if out := fx.ok("log", "--since", "1h", "--type", "push"); !strings.Contains(out, "no events") {
		t.Fatalf("log push: %q", out)
	}
	fx.fail(2, "bad --since", "log", "--since", "soon")

	// -v shows hook output, with control characters defused.
	ev, err := events.New(events.TypeHookRun, "a", events.SystemActor, events.HookRunData{
		Ref: "refs/heads/main", SHA: "0123456789abcdef", Exit: 1, Duration: "5ms",
		Output: "building\n\x1b]0;pwned\x07done\n"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.b.Bus.Publish(ev); err != nil {
		t.Fatal(err)
	}
	out = fx.ok("log", "a", "-v", "--type", "hook.")
	if !strings.Contains(out, "    | building") || !strings.Contains(out, "    | ?]0;pwned?done") || strings.ContainsRune(out, 0x1b) {
		t.Fatalf("log -v:\n%q", out)
	}
	if !strings.Contains(out, "main at 0123456789: exit 1 in 5ms") {
		t.Fatalf("log -v summary:\n%s", out)
	}

	if out := fx.ok("status"); !strings.Contains(out, "3 public, 0 unlisted, 1 mirrors") || !strings.Contains(out, "uptime") {
		t.Fatalf("status:\n%s", out)
	}

	fx.ok("config", "reload")
	fx.reloadErr = errors.New("bad toml")
	fx.fail(1, "running configuration is unchanged", "config", "reload")
	if fx.reloads != 2 {
		t.Fatalf("reloads = %d", fx.reloads)
	}

	if err := fx.b.Store.Put([]byte("cache/c/a/x"), 1, 0); err != nil {
		t.Fatal(err)
	}
	fx.ok("cache", "flush", "a")
	var v int
	if err := fx.b.Store.Get([]byte("cache/c/a/x"), &v); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cache not flushed: %v", err)
	}
	fx.ok("cache", "flush")
}

// A repo whose files are open can't be moved on Windows: functl says so in
// words, naming the repo and not the server paths behind the OS error.
func TestRepoInUseMessage(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("open files only block a directory rename on Windows")
	}
	fx := newFixture(t)
	fx.ok("repo", "create", "busy")
	fx.b.Repos.SetBusyWait(0)
	f, err := os.Open(filepath.Join(fx.b.Repos.Path("busy"), "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, args := range [][]string{{"repo", "delete", "busy"}, {"repo", "rename", "busy", "other"}} {
		_, errs, code := fx.run(args...)
		if code != 1 || !strings.Contains(errs, "busy is in use (a clone, fetch or index build is reading it); try again") {
			t.Fatalf("functl %s: exit %d, stderr %q", strings.Join(args, " "), code, errs)
		}
		if strings.Contains(errs, fx.b.Repos.Root()) {
			t.Errorf("functl %s leaks a server path: %q", strings.Join(args, " "), errs)
		}
	}
}

// inUse rewords ErrInUse however it is wrapped, and leaves other errors be.
func TestInUse(t *testing.T) {
	wrapped := fmt.Errorf("repo: delete x: %w", repo.ErrInUse)
	if got := inUse("x", wrapped).Error(); got != "x is in use (a clone, fetch or index build is reading it); try again" {
		t.Errorf("inUse(ErrInUse) = %q", got)
	}
	other := errors.New("boom")
	if got := inUse("x", other); got != other {
		t.Errorf("inUse(other) = %v", got)
	}
}

// cache flush removes built archives before it says "flushed": the fixture
// has no bus listener, so only a synchronous drop empties the directories.
func TestCacheFlushDropsArchivesNow(t *testing.T) {
	fx := newFixture(t)
	fx.ok("repo", "create", "a")
	dir := t.TempDir()
	cache, err := archive.NewCache(filepath.Join(dir, "archives"), filepath.Join(dir, "tmp"),
		func() int64 { return 1 << 20 }, log.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	fx.b.Archives = cache
	fx.f = New(fx.b)
	put := func(repoName string) string {
		t.Helper()
		p := filepath.Join(cache.Dir(), repoName, "abc.zip")
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("zip"), 0o640); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, b := put("a"), put("b")
	if out := fx.ok("cache", "flush", "a"); strings.Contains(out, "later") || strings.Contains(out, "background") {
		t.Errorf("flush a said %q", out)
	}
	if _, err := os.Stat(a); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a's archive survived the flush: %v", err)
	}
	if _, err := os.Stat(b); err != nil {
		t.Fatalf("flushing a removed b's archive: %v", err)
	}
	fx.ok("cache", "flush")
	if _, err := os.Stat(b); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("b's archive survived the full flush: %v", err)
	}

	// Without a cache handle the message doesn't claim the files are gone.
	fx.b.Archives = nil
	fx.f = New(fx.b)
	if out := fx.ok("cache", "flush"); !strings.Contains(out, "archives are removed in the background") {
		t.Errorf("flush without a cache said %q", out)
	}
}
