package hooks

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/names"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
)

// file is one tree entry for writeTree.
type file struct {
	mode    filemode.FileMode
	content string
}

func reg(s string) file  { return file{filemode.Regular, s} }
func exe(s string) file  { return file{filemode.Executable, s} }
func link(s string) file { return file{filemode.Symlink, s} }

// writeTree stores files (slash paths) as nested trees and returns the root.
// Trees are built by hand so modes (100755) don't depend on the host OS.
func writeTree(t *testing.T, st storer.EncodedObjectStorer, files map[string]file) plumbing.Hash {
	t.Helper()
	entries := map[string]file{}
	dirs := map[string]map[string]file{}
	for p, f := range files {
		if i := strings.IndexByte(p, '/'); i >= 0 {
			d := p[:i]
			if dirs[d] == nil {
				dirs[d] = map[string]file{}
			}
			dirs[d][p[i+1:]] = f
		} else {
			entries[p] = f
		}
	}
	var tree object.Tree
	for name, f := range entries {
		obj := st.NewEncodedObject()
		obj.SetType(plumbing.BlobObject)
		w, _ := obj.Writer()
		_, _ = io.WriteString(w, f.content)
		_ = w.Close()
		h, err := st.SetEncodedObject(obj)
		if err != nil {
			t.Fatal(err)
		}
		tree.Entries = append(tree.Entries, object.TreeEntry{Name: name, Mode: f.mode, Hash: h})
	}
	for name, sub := range dirs {
		tree.Entries = append(tree.Entries, object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: writeTree(t, st, sub)})
	}
	// git orders directories as if their names ended in "/".
	key := func(e object.TreeEntry) string {
		if e.Mode == filemode.Dir {
			return e.Name + "/"
		}
		return e.Name
	}
	sort.Slice(tree.Entries, func(i, j int) bool { return key(tree.Entries[i]) < key(tree.Entries[j]) })
	obj := st.NewEncodedObject()
	if err := tree.Encode(obj); err != nil {
		t.Fatal(err)
	}
	h, err := st.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func memTree(t *testing.T, files map[string]file) *object.Tree {
	t.Helper()
	st := memory.NewStorage()
	tr, err := object.GetTree(st, writeTree(t, st, files))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// Trees that are fine for git but unsafe or unportable on disk are refused
// on every OS alike (names.CheckPortablePath), and nothing is written.
func TestCheckoutRefusesUnsafeTrees(t *testing.T) {
	for _, p := range []string{
		".git/config", ".GIT/hooks/post-checkout", "x/.Git/config", "GIT~1/config",
		"src/aux.c", "con.txt", "trailing.", "sp ace /x", "a:b",
	} {
		tree := memTree(t, map[string]file{p: reg("x"), "ok.txt": reg("y")})
		dir := t.TempDir()
		err := checkout(context.Background(), tree, dir)
		if err == nil {
			t.Errorf("%q: checked out", p)
			continue
		}
		if !errors.Is(err, names.ErrUnsafePath) {
			t.Errorf("%q: error %v doesn't wrap ErrUnsafePath", p, err)
		}
	}
}

func TestCappedBuffer(t *testing.T) {
	c := newCappedBuffer(5)
	for _, s := range []string{"abc", "defg", "hij"} {
		if n, err := c.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	out, dropped := c.Result()
	if !strings.HasPrefix(out, "abcde") || dropped != 5 || !strings.Contains(out, "5 more bytes truncated") {
		t.Errorf("Result = %q, %d", out, dropped)
	}
	if out, dropped := newCappedBuffer(10).Result(); out != "" || dropped != 0 {
		t.Errorf("empty = %q, %d", out, dropped)
	}
}

func TestFindScript(t *testing.T) {
	noSh := func(string) (string, error) { return "", errors.New("not found") }
	withSh := func(n string) (string, error) {
		if n == "sh.exe" {
			return `C:\Git\usr\bin\sh.exe`, nil
		}
		return `C:\Windows\System32\` + n, nil
	}
	skipped := func(err error) string {
		var s *errSkip
		if errors.As(err, &s) {
			return s.reason
		}
		return ""
	}

	// Unix: mode decides.
	sc, err := findScript(memTree(t, map[string]file{".superfund/post-push": exe("#!/bin/sh")}), "linux", noSh)
	if err != nil || sc == nil || sc.Path != hookPath {
		t.Fatalf("exec hook: %+v %v", sc, err)
	}
	if _, err := findScript(memTree(t, map[string]file{".superfund/post-push": reg("x")}), "linux", noSh); !strings.Contains(skipped(err), "not executable") {
		t.Errorf("non-exec hook: %v", err)
	}
	if _, err := findScript(memTree(t, map[string]file{".superfund/post-push": link("/bin/sh")}), "linux", noSh); skipped(err) == "" {
		t.Errorf("symlink hook: %v", err)
	}
	if sc, err := findScript(memTree(t, map[string]file{"README": reg("x")}), "linux", noSh); sc != nil || err != nil {
		t.Errorf("no hook: %+v %v", sc, err)
	}
	// .ps1/.cmd mean nothing on Unix.
	if sc, err := findScript(memTree(t, map[string]file{".superfund/post-push.cmd": reg("x")}), "linux", noSh); sc != nil || err != nil {
		t.Errorf("cmd on unix: %+v %v", sc, err)
	}

	// Windows: .ps1, then .cmd, then sh.exe.
	all := map[string]file{".superfund/post-push.ps1": reg("x"), ".superfund/post-push.cmd": reg("x"), ".superfund/post-push": reg("x")}
	if sc, _ := findScript(memTree(t, all), "windows", withSh); sc == nil || sc.Path != hookPathPS1 || !strings.Contains(strings.Join(sc.Argv, " "), "-File") {
		t.Errorf("ps1: %+v", sc)
	}
	delete(all, ".superfund/post-push.ps1")
	if sc, _ := findScript(memTree(t, all), "windows", withSh); sc == nil || sc.Path != hookPathCmd {
		t.Errorf("cmd: %+v", sc)
	}
	delete(all, ".superfund/post-push.cmd")
	sc, _ = findScript(memTree(t, all), "windows", withSh)
	if sc == nil || sc.Path != hookPath || sc.ExtraPath == "" {
		t.Fatalf("sh: %+v", sc)
	}
	if a := sc.argv(`C:\tmp\hook-x`); a[len(a)-1] != "C:/tmp/hook-x/.superfund/post-push" && runtime.GOOS == "windows" {
		t.Errorf("sh argv = %q", a)
	}
	if _, err := findScript(memTree(t, all), "windows", noSh); !strings.Contains(skipped(err), "sh.exe") {
		t.Errorf("no sh: %v", err)
	}
}

func TestCheckout(t *testing.T) {
	tree := memTree(t, map[string]file{
		"README":          reg("hi"),
		"bin/run":         exe("#!/bin/sh"),
		"a/b/c.txt":       reg("deep"),
		"ln":              link("README"),
		"escape":          link("../../etc"),
		".superfund/hook": reg("x"),
	})
	dir := t.TempDir()
	if err := checkout(context.Background(), tree, dir); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "a", "b", "c.txt")); err != nil || string(b) != "deep" {
		t.Errorf("c.txt = %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
		t.Error("checkout has .git")
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(filepath.Join(dir, "bin", "run")); err != nil || fi.Mode().Perm()&0o100 == 0 {
			t.Errorf("bin/run mode: %v %v", fi.Mode(), err)
		}
		if target, err := os.Readlink(filepath.Join(dir, "ln")); err != nil || target != "README" {
			t.Errorf("ln = %q %v", target, err)
		}
	}

	// A tree with a ".." entry (only a hostile client makes one) is refused.
	st := memory.NewStorage()
	inner := writeTree(t, st, map[string]file{"x": reg("pwned")})
	evil := object.Tree{Entries: []object.TreeEntry{{Name: "..", Mode: filemode.Dir, Hash: inner}}}
	obj := st.NewEncodedObject()
	_ = evil.Encode(obj)
	h, _ := st.SetEncodedObject(obj)
	et, _ := object.GetTree(st, h)
	// (go-git's walker may refuse it before CheckTreePath does; either is fine.)
	evilDir := t.TempDir()
	if err := checkout(context.Background(), et, evilDir); err == nil {
		t.Error("evil tree checked out")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(evilDir), "x")); err == nil {
		t.Error("evil tree wrote outside the checkout")
	}
}

// --- end to end ---

type fixture struct {
	t     *testing.T
	repos *repo.Manager
	bus   *events.Bus
	evs   <-chan events.Event
	cfg   *config.Config
	stop  func() // cancels Run's context and waits for it to return
}

// newFixture starts the service. setup edits the config before New and Run
// see it: the service reads some settings (workers, hooks user) only at
// start, and editing them afterwards would race with Run.
func newFixture(t *testing.T, setup ...func(*config.Config)) *fixture {
	t.Helper()
	logger := log.New(io.Discard)
	st, err := store.Open("", logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repos, err := repo.NewManager(t.TempDir(), st, logger)
	if err != nil {
		t.Fatal(err)
	}
	bus := events.NewBus(nil, logger)
	t.Cleanup(bus.Close)
	cfg := config.Default()
	cfg.Server.Hooks.RunHooks = true
	cfg.Server.Hooks.User, cfg.Server.Hooks.Group = "", "" // run as ourselves
	cfg.Server.Hooks.Timeout = config.Duration(20 * time.Second)
	cfg.Server.Hooks.MaxOutput = 4096
	for _, fn := range setup {
		fn(cfg)
	}
	f := &fixture{t: t, repos: repos, bus: bus, evs: bus.Subscribe("test", 64).C, cfg: cfg}

	svc, err := New(Options{Repos: repos, Bus: bus, Config: func() *config.Config { return cfg }, Log: logger})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { svc.Run(ctx); close(done) }()
	f.stop = sync.OnceFunc(func() { cancel(); <-done })
	t.Cleanup(f.stop)
	return f
}

// commit stores files as a commit on branch of repo name and returns its sha.
func (f *fixture) commit(name, branch string, files map[string]file) string {
	t := f.t
	t.Helper()
	if !f.repos.Exists(name) {
		if _, err := f.repos.Create(name, repo.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	r, err := f.repos.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	sig := object.Signature{Name: "T", Email: "t@example.com", When: time.Now()}
	c := object.Commit{Author: sig, Committer: sig, Message: "hook test", TreeHash: writeTree(t, r.Storer, files)}
	obj := r.Storer.NewEncodedObject()
	if err := c.Encode(obj); err != nil {
		t.Fatal(err)
	}
	h, err := r.Storer.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), h)); err != nil {
		t.Fatal(err)
	}
	return h.String()
}

func (f *fixture) push(name, branch, sha string) {
	f.t.Helper()
	ev, err := events.New(events.TypePush, name, events.Actor{Name: "alice", Fingerprint: "SHA256:abc"}, events.PushData{
		Commands: []events.RefUpdate{
			{Ref: "refs/heads/" + branch, New: sha, Kind: events.KindCreate},
			{Ref: "refs/heads/gone", Old: sha, Kind: events.KindDelete}, // never runs
		},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.bus.Publish(ev); err != nil {
		f.t.Fatal(err)
	}
}

// wait returns the next hook event.
func (f *fixture) wait(timeout time.Duration) events.Event {
	f.t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-f.evs:
			if strings.HasPrefix(ev.Type, "hook.") {
				return ev
			}
		case <-deadline:
			f.t.Fatal("no hook event")
		}
	}
}

// hookFiles is a hook for this OS that reports what it sees, then exits 3.
func hookFiles(body string) map[string]file {
	if runtime.GOOS == "windows" {
		return map[string]file{".superfund/post-push.cmd": reg(body), "README": reg("readme")}
	}
	return map[string]file{".superfund/post-push": exe(body), "README": reg("readme")}
}

const (
	reportCmd = "@echo off\r\n" +
		"echo REF=%SUPERFUND_REF% PUSHER=%SUPERFUND_PUSHER% REPO=%SUPERFUND_REPO%\r\n" +
		"set /p LINE=\r\n" +
		"echo STDIN=%LINE%\r\n" +
		"if exist README echo HAVE_README\r\n" +
		"if defined SUPERFUND_SECRET_TEST echo LEAKED\r\n" +
		"exit /b 3\r\n"
	reportSh = "#!/bin/sh\n" +
		"echo \"REF=$SUPERFUND_REF PUSHER=$SUPERFUND_PUSHER REPO=$SUPERFUND_REPO\"\n" +
		"read LINE; echo \"STDIN=$LINE\"\n" +
		"[ -f README ] && echo HAVE_README\n" +
		"[ -n \"$SUPERFUND_SECRET_TEST\" ] && echo LEAKED\n" +
		"exit 3\n"
	sleepCmd = "@echo off\r\necho started\r\nping -n 60 127.0.0.1 >nul\r\n"
	sleepSh  = "#!/bin/sh\necho started\nsleep 60\n"
)

func pick(win, unix string) string {
	if runtime.GOOS == "windows" {
		return win
	}
	return unix
}

func TestRunHook(t *testing.T) {
	t.Setenv("SUPERFUND_SECRET_TEST", "token") // must not reach the hook
	f := newFixture(t)
	sha := f.commit("demo", "main", hookFiles(pick(reportCmd, reportSh)))
	f.push("demo", "main", sha)

	ev := f.wait(30 * time.Second)
	if ev.Type != events.TypeHookRun {
		t.Fatalf("event %s: %s", ev.Type, ev.Data)
	}
	var d events.HookRunData
	if err := ev.Decode(&d); err != nil {
		t.Fatal(err)
	}
	if d.Exit != 3 || d.Error != "" || d.TimedOut || d.SHA != sha || d.Pusher != "alice" {
		t.Errorf("hook.run = %+v", d)
	}
	for _, want := range []string{"REF=refs/heads/main PUSHER=alice REPO=demo",
		"STDIN=" + plumbing.ZeroHash.String() + " " + sha + " refs/heads/main", "HAVE_README"} {
		if !strings.Contains(d.Output, want) {
			t.Errorf("output lacks %q:\n%s", want, d.Output)
		}
	}
	if strings.Contains(d.Output, "LEAKED") {
		t.Error("server environment leaked into the hook")
	}
	if ev.Summary() == "" || !strings.Contains(ev.Summary(), "exit 3") {
		t.Errorf("summary = %q", ev.Summary())
	}

	// The checkout is gone.
	left, _ := filepath.Glob(filepath.Join(f.repos.TmpDir(), "hook-*"))
	if len(left) > 0 {
		t.Errorf("checkouts left behind: %v", left)
	}
}

func TestHookTimeout(t *testing.T) {
	f := newFixture(t)
	sha := f.commit("slow", "main", hookFiles(pick(sleepCmd, sleepSh)))
	one := config.Duration(time.Second)
	if _, err := f.repos.Update("slow", func(m *repo.Meta) error { m.Hooks.Timeout = &one; return nil }); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	f.push("slow", "main", sha)
	ev := f.wait(30 * time.Second)
	var d events.HookRunData
	if err := ev.Decode(&d); err != nil {
		t.Fatal(err)
	}
	if !d.TimedOut || d.Exit != -1 {
		t.Errorf("hook.run = %+v", d)
	}
	if !strings.Contains(d.Output, "started") {
		t.Errorf("output before the kill was lost: %q", d.Output)
	}
	// The whole tree (ping/sleep included) died, so Wait didn't hang on
	// its output pipe. Had only the leader died, Wait would have waited
	// waitDelay for the pipe before giving up, so stay well under it.
	if took := time.Since(start); took > time.Second+waitDelay/2 {
		t.Errorf("timeout took %s", took)
	}
}

func TestHookDisabledAndSkipped(t *testing.T) {
	f := newFixture(t)
	// Disabled for this repo: nothing runs.
	off := false
	sha := f.commit("quiet", "main", hookFiles(pick(reportCmd, reportSh)))
	if _, err := f.repos.Update("quiet", func(m *repo.Meta) error { m.Hooks.Enabled = &off; return nil }); err != nil {
		t.Fatal(err)
	}
	f.push("quiet", "main", sha)

	// Then a repo whose hook can't run: on Unix a non-executable file; on
	// Windows a symlink is never a valid hook.
	var files map[string]file
	if runtime.GOOS == "windows" {
		files = map[string]file{".superfund/post-push.cmd": link("elsewhere")}
	} else {
		files = map[string]file{".superfund/post-push": reg("#!/bin/sh\n")}
	}
	sha2 := f.commit("bad", "main", files)
	f.push("bad", "main", sha2)

	ev := f.wait(30 * time.Second)
	if ev.Repo != "bad" || ev.Type != events.TypeHookSkipped {
		t.Fatalf("first hook event: %s %s %s", ev.Repo, ev.Type, ev.Data)
	}
	var d events.HookSkipData
	if err := ev.Decode(&d); err != nil || d.Reason == "" {
		t.Errorf("hook.skipped = %+v %v", d, err)
	}
}

// TestHookShutdown: when the server stops, the running hook is killed and
// recorded, nothing else starts, and queued jobs are recorded as skipped
// instead of vanishing. Which jobs were running when it stopped also shows
// the queue's limits: one hook at a time per repo, and at most
// hooks.workers at once overall.
func TestHookShutdown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		workers int
		pushes  []string // repo per push
	}{
		{"queued behind a running hook", 1, []string{"demo", "demo", "demo"}},
		{"one at a time per repo", 4, []string{"demo", "demo", "demo"}},
		{"worker limit across repos", 1, []string{"one", "two"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ran, skipped := runThenStop(t, tc.workers, tc.pushes)
			if ran != 1 || skipped != len(tc.pushes)-1 {
				t.Errorf("ran %d, skipped %d; want 1 and %d", ran, skipped, len(tc.pushes)-1)
			}
		})
	}
}

// runThenStop pushes a slow hook to each repo in pushes, stops the server
// once a hook is running, and counts the hook events recorded.
func runThenStop(t *testing.T, workers int, pushes []string) (ran, skipped int) {
	t.Helper()
	f := newFixture(t, func(c *config.Config) { c.Server.Hooks.Workers = workers })
	shas := map[string]string{}
	for _, name := range pushes {
		if shas[name] == "" {
			shas[name] = f.commit(name, "main", hookFiles(pick(sleepCmd, sleepSh)))
		}
	}
	for _, name := range pushes {
		f.push(name, "main", shas[name])
	}
	// Wait until the first hook's checkout exists, i.e. it is running.
	deadline := time.Now().Add(20 * time.Second)
	for {
		m, _ := filepath.Glob(filepath.Join(f.repos.TmpDir(), "hook-*"))
		if len(m) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("hook never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // let the process start
	start := time.Now()
	f.stop()
	// As in TestHookTimeout: under waitDelay, or the tree wasn't killed.
	if took := time.Since(start); took > waitDelay/2 {
		t.Errorf("shutdown took %v; the hook wasn't killed", took)
	}

	for range pushes {
		ev := f.wait(5 * time.Second)
		switch ev.Type {
		case events.TypeHookRun:
			ran++
			var d events.HookRunData
			_ = ev.Decode(&d)
			if d.Error != "server shutting down" {
				t.Errorf("killed hook: %+v", d)
			}
		case events.TypeHookSkipped:
			skipped++
			var d events.HookSkipData
			_ = ev.Decode(&d)
			if d.Reason != "server shutting down" {
				t.Errorf("queued hook: %+v", d)
			}
		}
	}
	if m, _ := filepath.Glob(filepath.Join(f.repos.TmpDir(), "hook-*")); len(m) != 0 {
		t.Errorf("checkouts left behind: %v", m)
	}
	return ran, skipped
}

// TestDroppedPushIsRecorded: a push the bus drops because the hook runner is
// behind is recorded as skipped, not lost without a trace.
func TestDroppedPushIsRecorded(t *testing.T) {
	f := newFixture(t)
	f.commit("demo", "main", hookFiles(pick(reportCmd, reportSh)))
	f.commit("quiet", "main", hookFiles(pick(reportCmd, reportSh)))
	off := false
	if _, err := f.repos.Update("quiet", func(m *repo.Meta) error { m.Hooks.Enabled = &off; return nil }); err != nil {
		t.Fatal(err)
	}

	// A second service whose subscription (room for one event) nobody
	// reads: the first push fits, the rest are dropped. The pushes update
	// no refs, so the fixture's own service runs nothing for them.
	slow, err := New(Options{Repos: f.repos, Bus: f.bus, Config: func() *config.Config { return f.cfg }, Log: log.New(io.Discard)})
	if err != nil {
		t.Fatal(err)
	}
	sub := f.bus.Subscribe("slow", 1)
	for _, name := range []string{"demo", "demo", "quiet"} {
		ev, err := events.New(events.TypePush, name, events.Actor{Name: "alice"}, events.PushData{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.bus.Publish(ev); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-sub.Missed:
	default:
		t.Fatal("no drop signalled")
	}
	slow.missed(sub.TakeMissed())

	ev := f.wait(5 * time.Second)
	var d events.HookSkipData
	if err := ev.Decode(&d); err != nil || ev.Type != events.TypeHookSkipped || ev.Repo != "demo" || d.Reason != droppedEvents {
		t.Fatalf("got %s %s %+v (%v), want hook.skipped for demo", ev.Type, ev.Repo, d, err)
	}
	// Hooks are off in quiet: nothing to record there.
	select {
	case ev := <-f.evs:
		if strings.HasPrefix(ev.Type, "hook.") {
			t.Errorf("unexpected %s for %s", ev.Type, ev.Repo)
		}
	case <-time.After(200 * time.Millisecond):
	}
}
