package functl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/mirror"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
)

// fakeMirrors records what functl asks of the mirror service.
type fakeMirrors struct {
	mu     sync.Mutex
	synced []string
	forgot []string
	cfg    func() *config.Config
	syncCh chan string
	// lastError and syncErr stand in for what a hostile upstream can say.
	lastError string
	syncErr   error
	// waited lists SyncNow calls only; busy makes every mirror look like
	// it is syncing already.
	waited []string
	busy   bool
}

func (f *fakeMirrors) record(name string) {
	f.mu.Lock()
	f.synced = append(f.synced, name)
	f.mu.Unlock()
	select {
	case f.syncCh <- name:
	default:
	}
}

func (f *fakeMirrors) Start(name string, _ events.Actor) (bool, error) {
	f.record(name)
	return !f.busy, nil
}

func (f *fakeMirrors) SyncNow(_ context.Context, name string, _ events.Actor) (events.MirrorSyncData, bool, error) {
	f.record(name)
	f.mu.Lock()
	f.waited = append(f.waited, name)
	f.mu.Unlock()
	if f.syncErr != nil {
		return events.MirrorSyncData{}, f.busy, f.syncErr
	}
	return events.MirrorSyncData{Added: []string{"main"}, Duration: "1s"}, f.busy, nil
}

func (f *fakeMirrors) List() []mirror.Status {
	var out []mirror.Status
	for _, m := range f.cfg().Repos.Mirror {
		st := mirror.Status{Config: m}
		if f.lastError != "" {
			st.State.LastAttempt, st.State.LastError = time.Now(), f.lastError
		}
		st.Sync, st.Reason = st.State.Status(time.Now(), false)
		out = append(out, st)
	}
	return out
}

func (f *fakeMirrors) Forget(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forgot = append(f.forgot, name)
	return nil
}

// newMirrorFixture is newFixture with a real config.toml whose reload
// reconciles repos, as the app does.
func newMirrorFixture(t *testing.T) (*fixture, *fakeMirrors, string) {
	t.Helper()
	fx := newFixture(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	base := "[server]\nname = \"t\"\n\n[repos]\nkeyfile = \"keys\"\nroot = \"data\"\n\n" +
		"[[repos.mirror]]\nname = \"upstream\"\nupstream = \"https://example.com/x.git\"\n"
	if err := os.WriteFile(path, []byte(base), 0o600); err != nil {
		t.Fatal(err)
	}
	var cur atomic.Pointer[config.Config]
	load := func() error {
		cfg, err := config.Load(path)
		if err != nil {
			return err
		}
		var names []string
		for _, m := range cfg.Repos.Mirror {
			names = append(names, m.Name)
		}
		if _, err := fx.b.Repos.Reconcile(names); err != nil {
			return err
		}
		cur.Store(cfg)
		return nil
	}
	if err := load(); err != nil {
		t.Fatal(err)
	}
	fm := &fakeMirrors{cfg: cur.Load, syncCh: make(chan string, 4)}
	fx.b.Config = cur.Load
	fx.b.Reload = load
	fx.b.Mirrors = fm
	fx.f = New(fx.b)
	return fx, fm, path
}

func TestMirrorCommands(t *testing.T) {
	fx, fm, path := newMirrorFixture(t)

	out := fx.ok("mirror", "add", "newone", "https://example.com/new.git", "--cadence", "6h", "--timestamp-branch", "main,dev")
	if !strings.Contains(out, "added mirror newone") {
		t.Errorf("add output: %s", out)
	}
	data, _ := os.ReadFile(path)
	for _, want := range []string{`name = "newone"`, `cadence = "6h"`, `timestamp_branch = ["main", "dev"]`, "timestamp = true"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("config lacks %q:\n%s", want, data)
		}
	}
	meta, err := fx.b.Repos.Get("newone")
	if err != nil || !meta.Mirror {
		t.Fatalf("mirror repo not created: %+v %v", meta, err)
	}
	if ev := fx.lastEvent("newone"); ev.Type != events.TypeMirrorAdd {
		t.Errorf("event = %s", ev.Type)
	}
	select {
	case <-fm.syncCh:
	case <-time.After(5 * time.Second):
		t.Error("first sync wasn't started")
	}

	// Names already taken by an ordinary repo are refused before config.toml
	// is touched.
	if _, err := fx.b.Repos.Create("taken", repo.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	fx.fail(1, "already exists", "mirror", "add", "taken", "https://example.com/t.git")
	fx.fail(2, "scheme", "mirror", "add", "local", "/etc/passwd")
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Error("refused add changed config.toml")
	}

	if out := fx.ok("mirror", "list"); !strings.Contains(out, "newone") || !strings.Contains(out, "never synced") {
		t.Errorf("list:\n%s", out)
	}
	// mirror add's first sync was started, not waited for.
	if len(fm.waited) != 0 {
		t.Errorf("mirror add waited for its sync: %v", fm.waited)
	}
	// Without --wait, sync starts the sync and returns.
	if out := fx.ok("mirror", "sync", "newone"); !strings.Contains(out, "sync of newone started") || strings.Contains(out, "added main") {
		t.Errorf("sync output: %s", out)
	}
	if len(fm.waited) != 0 {
		t.Errorf("sync without --wait waited: %v", fm.waited)
	}
	// --wait stays for the result, before or after the name.
	if out := fx.ok("mirror", "sync", "--wait", "newone"); !strings.Contains(out, "added main") {
		t.Errorf("sync --wait output: %s", out)
	}
	if out := fx.ok("mirror", "sync", "newone", "--wait"); !strings.Contains(out, "added main") {
		t.Errorf("sync NAME --wait output: %s", out)
	}
	if len(fm.waited) != 2 {
		t.Errorf("waited = %v, want two", fm.waited)
	}
	// A mirror already syncing is said so, and --wait joins it.
	fm.busy = true
	if out := fx.ok("mirror", "sync", "newone"); !strings.Contains(out, "newone is already syncing") {
		t.Errorf("busy sync output: %s", out)
	}
	if out := fx.ok("mirror", "sync", "newone", "--wait"); !strings.Contains(out, "joined the sync already in progress") || !strings.Contains(out, "added main") {
		t.Errorf("busy sync --wait output: %s", out)
	}
	fm.busy = false

	fx.ok("mirror", "del", "newone")
	data, _ = os.ReadFile(path)
	if strings.Contains(string(data), "newone") {
		t.Errorf("del left the block:\n%s", data)
	}
	if meta, _ := fx.b.Repos.Get("newone"); !meta.Mirror {
		t.Error("del should keep the repo read-only (still a mirror)")
	}

	// convert: works for the orphan we just made, and for a configured one.
	if out := fx.ok("mirror", "convert", "newone"); !strings.Contains(out, "newone is now an ordinary repository; pushes are accepted") {
		t.Errorf("convert output = %q", out)
	}
	if meta, _ := fx.b.Repos.Get("newone"); meta.Mirror {
		t.Error("convert left the mirror flag")
	}
	fx.ok("mirror", "convert", "upstream")
	if fx.b.Config().IsMirror("upstream") {
		t.Error("convert left upstream in the config")
	}
	if meta, _ := fx.b.Repos.Get("upstream"); meta.Mirror {
		t.Error("upstream still flagged")
	}
	var cd events.ChangeData
	if ev := fx.lastEvent("upstream"); ev.Type != events.TypeMirrorConvert || ev.Decode(&cd) != nil ||
		cd != (events.ChangeData{Before: "https://example.com/x.git", Note: "now an ordinary repository"}) {
		t.Errorf("event = %s %s", ev.Type, ev.Data)
	}
	fx.fail(1, "not a mirror", "mirror", "convert", "taken")

	if out := fx.ok("status"); !strings.Contains(out, "0 configured") {
		t.Errorf("status:\n%s", out)
	}
}

// Outside text (ref names, upstream errors, stored descriptions) must never
// reach the admin's terminal with its control characters intact, whichever
// command prints it and whether it lands on stdout or stderr.
func TestOutputIsTerminalSafe(t *testing.T) {
	fx, fm, _ := newMirrorFixture(t)
	const esc = string(rune(0x1b))
	evil := esc + "]0;pwned" + string(rune(7)) + esc + "[2J"

	ev, err := events.New(events.TypePush, "upstream", events.SystemActor, events.PushData{
		Commands: []events.RefUpdate{{Ref: "refs/heads/" + evil, Old: "0", New: "1", Kind: "create"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.b.Bus.Publish(ev); err != nil {
		t.Fatal(err)
	}
	// A description stored before validation existed, written past it.
	meta, err := fx.b.Repos.Get("upstream")
	if err != nil {
		t.Fatal(err)
	}
	meta.Description = evil
	if err := fx.b.Store.Put(store.KeyRepoMeta("upstream"), meta, 0); err != nil {
		t.Fatal(err)
	}
	fm.lastError = "upstream said " + evil
	fm.syncErr = errors.New("upstream said " + evil)

	check := func(what, out string) {
		t.Helper()
		if strings.ContainsRune(out, 0x1b) || strings.ContainsRune(out, 7) {
			t.Errorf("%s printed a raw control character:\n%q", what, out)
		}
		if !strings.Contains(out, "?]0;pwned??[2J") {
			t.Errorf("%s doesn't show the defused text:\n%q", what, out)
		}
	}
	check("log", fx.ok("log", "upstream"))
	check("mirror list", fx.ok("mirror", "list"))
	check("repo list", fx.ok("repo", "list"))
	check("repo show", fx.ok("repo", "show", "upstream"))
	_, errs, _ := fx.run("mirror", "sync", "--wait", "upstream")
	check("mirror sync error", errs)
}

// Line breaks and tabs in outside text can't forge table rows or shift
// columns; multi-line hook output still prints as lines.
func TestOutputCellsStayOneLine(t *testing.T) {
	fx, fm, _ := newMirrorFixture(t)
	fm.lastError = "boom\nfake-repo\tok\r\nmore"
	out := fx.ok("mirror", "list")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 2 || !strings.Contains(out, "out of sync: last sync failed: boom⏎fake-repo ok⏎more") {
		t.Fatalf("mirror list has a forged row or lost the error:\n%s", out)
	}

	ev, err := events.New(events.TypeHookRun, "upstream", events.SystemActor, events.HookRunData{
		Ref: "refs/heads/main", SHA: "0123456789abcdef", Exit: 1, Duration: "5ms",
		Error: "died\nfake\trow", Output: "line one\nline two\n"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.b.Bus.Publish(ev); err != nil {
		t.Fatal(err)
	}
	out = fx.ok("log", "upstream", "-v", "--type", "hook.")
	if !strings.Contains(out, "    error: died⏎fake row\n") || !strings.Contains(out, "    | line one\n    | line two\n") {
		t.Fatalf("log -v:\n%s", out)
	}
}

func TestOneLine(t *testing.T) {
	if got, want := oneLine("a\r\nb\nc\rd\te"), "a⏎b⏎c⏎d e"; got != want {
		t.Errorf("oneLine = %q, want %q", got, want)
	}
}

func TestTerminalSafe(t *testing.T) {
	for in, want := range map[string]string{
		"plain\ttab\nnewline": "plain\ttab\nnewline",
		"cr\rover":            "cr?over",
		"c1 \u009b2J":         "c1 ?2J",
		"raw \x9b byte":       "raw \ufffd byte",
		"bidi \u202eevil":     "bidi ?evil",
		"del \x7f":            "del ?",
	} {
		if got := terminalSafe(in); got != want {
			t.Errorf("terminalSafe(%q) = %q, want %q", in, got, want)
		}
	}
}
