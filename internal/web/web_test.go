package web

import (
	"archive/zip"
	"context"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/indrora/superfund/internal/archive"
	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/githost"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/search"
	"github.com/indrora/superfund/internal/store"
)

// tlog sends server logs to the test log, so template and handler errors
// show up in failures.
type tlog struct{ t *testing.T }

func (w tlog) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

type fixture struct {
	srv    *httptest.Server
	repos  *repo.Manager
	root   string
	search *search.Service
	// mirrorInfo, when set, answers the server's MirrorInfo. It is atomic
	// so a test can set it after the server starts without a data race.
	mirrorInfo *atomic.Pointer[func(string) (MirrorInfo, bool)]
}

// newFixture starts a web server with two repos: "demo" (public, with a
// README, Go file, nested dir, HTML file and two commits) and "secret"
// (unlisted, empty). tweaks adjust the config before the server starts.
func newFixture(t *testing.T, tweaks ...func(*config.Config)) *fixture {
	t.Helper()
	logger := log.New(tlog{t})
	root := t.TempDir()
	st, err := store.Open("", logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repos, err := repo.NewManager(root, st, logger)
	if err != nil {
		t.Fatal(err)
	}
	evlog := events.NewLog(st, 0, func(string) bool { return true })
	bus := events.NewBus(evlog, logger)
	t.Cleanup(bus.Close)
	cfg := config.Default()
	cfg.Server.Name = "Test Superfund"
	for _, tweak := range tweaks {
		tweak(cfg)
	}

	if _, err := repos.Create("demo", repo.CreateOptions{Description: "a demo repo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := repos.Create("secret", repo.CreateOptions{Visibility: repo.Unlisted}); err != nil {
		t.Fatal(err)
	}
	populate(t, repos.Path("demo"))
	ev, _ := events.New(events.TypePush, "demo", events.Actor{Name: "alice", RemoteAddr: "192.0.2.7:1234"},
		events.PushData{Commands: []events.RefUpdate{{Ref: "refs/heads/main", Kind: events.KindCreate}}})
	if _, err := bus.Publish(ev); err != nil {
		t.Fatal(err)
	}

	archives, err := archive.NewCache(repos.ArchiveCacheDir(), repos.TmpDir(), func() int64 { return 1 << 30 }, logger)
	if err != nil {
		t.Fatal(err)
	}
	searchSvc, err := search.New(search.Options{Dir: filepath.Join(root, "index"), Repos: repos, Store: st,
		Config: func() *config.Config { return cfg }, Log: logger})
	if err != nil {
		t.Fatal(err)
	}
	searchCtx, stopSearch := context.WithCancel(context.Background())
	searchDone := make(chan struct{})
	go func() { searchSvc.Run(searchCtx); close(searchDone) }()
	t.Cleanup(func() {
		stopSearch()
		<-searchDone
		// zoekt unmaps shards from GC finalizers; Windows can't delete
		// mapped files.
		runtime.GC()
		runtime.GC()
	})
	for _, n := range []string{"demo", "secret"} {
		if err := searchSvc.IndexRepo(context.Background(), n, true); err != nil {
			t.Fatal(err)
		}
	}
	mirrorInfo := new(atomic.Pointer[func(string) (MirrorInfo, bool)])
	s, err := New(Options{
		MirrorInfo: func(name string) (MirrorInfo, bool) {
			if fn := mirrorInfo.Load(); fn != nil {
				return (*fn)(name)
			}
			return MirrorInfo{}, false
		},
		Search:     searchSvc,
		Archives:   archives,
		Repos:      repos,
		Git:        &githost.Service{Repos: repos, Bus: bus, Log: logger},
		Events:     evlog,
		Store:      st,
		Config:     func() *config.Config { return cfg },
		TrustedKey: testTrust,
		Log:        logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(s.Handler())
	t.Cleanup(hs.Close)
	return &fixture{srv: hs, repos: repos, root: root, search: searchSvc, mirrorInfo: mirrorInfo}
}

// populate makes two commits in a scratch worktree and fetches them into
// the bare repo at dst.
func populate(t *testing.T, dst string) {
	t.Helper()
	wtDir := t.TempDir()
	wt, err := git.PlainInit(wtDir, false)
	if err != nil {
		t.Fatal(err)
	}
	w, err := wt.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		p := filepath.Join(wtDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Add(name); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(msg string, when time.Time) {
		sig := &object.Signature{Name: "Alice", Email: "alice@example.com", When: when}
		if _, err := w.Commit(msg, &git.CommitOptions{Author: sig, Committer: sig}); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	write("README.md", "# Demo\n\nSee [the guide](docs/guide.md).\n\n<script>alert(1)</script>\n")
	write("main.go", "package main\n\nfunc main() {}\n")
	write("docs/guide.md", "# Guide\n")
	commit("Initial commit", base)
	write("main.go", "package main\n\nfunc main() { println(\"hi\") }\n")
	write("page.html", "<html><script>alert(1)</script></html>\n")
	commit("Say hi\n\nAnd add a page.", base.Add(time.Hour))

	// HEAD of the scratch repo is master; publish it as main.
	bare, err := git.PlainOpen(dst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bare.CreateRemote(&gitconfig.RemoteConfig{Name: "src", URLs: []string{wtDir}}); err != nil {
		t.Fatal(err)
	}
	err = bare.Fetch(&git.FetchOptions{RemoteName: "src", RefSpecs: []gitconfig.RefSpec{"refs/heads/master:refs/heads/main"}})
	if err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) get(t *testing.T, path string) (*http.Response, string) {
	t.Helper()
	res, err := http.Get(f.srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func expect(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("body lacks %q", w)
		}
	}
}

func reject(t *testing.T, body string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(body, b) {
			t.Errorf("body contains %q", b)
		}
	}
}

// A mirror's page shows its sync status, and why it is out of sync. The
// reason is upstream-supplied text, so it must arrive escaped.
func TestMirrorStatusLine(t *testing.T) {
	f := newFixture(t)
	if _, err := f.repos.Update("demo", func(m *repo.Meta) error { m.Mirror = true; return nil }); err != nil {
		t.Fatal(err)
	}
	// Each change stores a new closure over a copy, so the handler never
	// reads a value the test is writing.
	set := func(info MirrorInfo) {
		fn := func(name string) (MirrorInfo, bool) { return info, name == "demo" }
		f.mirrorInfo.Store(&fn)
	}
	info := MirrorInfo{Upstream: "https://example.com/x.git", Status: "in sync",
		LastSync: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)}
	set(info)

	_, body := f.get(t, "/repo/demo")
	expect(t, body, "Mirror of <code>https://example.com/x.git</code>", "last synced", "· in sync")

	info.Status, info.Reason = "out of sync", `last sync failed: <script>x</script>`
	set(info)
	_, body = f.get(t, "/repo/demo")
	expect(t, body, `<span class="del" title="last sync failed: &lt;script&gt;x&lt;/script&gt;">out of sync</span>`)
	if strings.Contains(body, "<script>x") {
		t.Error("upstream text reached the page unescaped")
	}

	// Search status: when it last indexed, or where a pending run stands.
	if strings.Contains(body, "indexed") || strings.Contains(body, "search:") {
		t.Error("index status shown for a mirror never indexed")
	}
	info.Indexed = time.Date(2026, 12, 7, 9, 5, 0, 0, time.UTC)
	set(info)
	_, body = f.get(t, "/repo/demo")
	expect(t, body, "· indexed")
	info.Indexing = "indexing"
	set(info)
	_, body = f.get(t, "/repo/demo")
	expect(t, body, "· search: indexing")
	if strings.Contains(body, "· indexed") {
		t.Error("shows both a pending run and the last one")
	}
}

func TestPages(t *testing.T) {
	f := newFixture(t)

	t.Run("index", func(t *testing.T) {
		res, body := f.get(t, "/")
		if res.StatusCode != 200 {
			t.Fatalf("status %d", res.StatusCode)
		}
		expect(t, body, "Test Superfund", `href="/repo/demo"`, "a demo repo")
		reject(t, body, "secret") // unlisted
		if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
			t.Errorf("CSP = %q", csp)
		}
		if res.Header.Get("X-Frame-Options") != "DENY" || res.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Error("missing security headers")
		}
	})

	t.Run("summary", func(t *testing.T) {
		res, body := f.get(t, "/repo/demo")
		if res.StatusCode != 200 {
			t.Fatalf("status %d", res.StatusCode)
		}
		expect(t, body,
			`href="/repo/demo/tree/docs"`, `href="/repo/demo/blob/main.go"`,
			"Say hi",                               // latest commit / last change
			`<h1 id="demo">Demo</h1>`,              // README rendered
			`href="/repo/demo/blob/docs/guide.md"`, // relative link rewritten
			f.srv.URL+"/repo/demo.git",             // HTTP clone URL
			"branch:</span> main")
		reject(t, body, "<script>alert")
	})

	t.Run("unlisted repo still reachable", func(t *testing.T) {
		res, body := f.get(t, "/repo/secret")
		if res.StatusCode != 200 {
			t.Fatalf("status %d", res.StatusCode)
		}
		expect(t, body, "This repository is empty", "unlisted")
	})

	t.Run("tree", func(t *testing.T) {
		_, body := f.get(t, "/repo/demo/tree/docs")
		expect(t, body, `href="/repo/demo/blob/docs/guide.md"`, "Initial commit")
	})

	t.Run("blob", func(t *testing.T) {
		_, body := f.get(t, "/repo/demo/blob/main.go")
		expect(t, body, `id="L3"`, "Go", "3 lines")
	})

	t.Run("blob of a directory redirects", func(t *testing.T) {
		res, _ := f.get(t, "/repo/demo/blob/docs")
		if res.Request.URL.Path != "/repo/demo/tree/docs" {
			t.Errorf("ended at %s", res.Request.URL.Path)
		}
	})

	t.Run("old revision", func(t *testing.T) {
		_, body := f.get(t, "/repo/demo/tree?h=main")
		expect(t, body, "page.html")
		// The first commit has no page.html: a tree at that commit shows
		// that commit's files, not main's.
		r, err := f.repos.Open("demo")
		if err != nil {
			t.Fatal(err)
		}
		head, _ := r.Head()
		c, err := r.CommitObject(head.Hash())
		if err != nil || c.NumParents() != 1 {
			t.Fatalf("head commit: %v", err)
		}
		first := c.ParentHashes[0].String()
		_, body = f.get(t, "/repo/demo/tree?h="+first)
		expect(t, body, "main.go")
		reject(t, body, "page.html")
		_, log := f.get(t, "/repo/demo/commits?h="+first)
		expect(t, log, "Initial commit")
		reject(t, log, "Say hi")
	})

	t.Run("graph", func(t *testing.T) {
		_, body := f.get(t, "/repo/demo/commits")
		// Two commits on one line: the tip, then the root it leads to.
		expect(t, body, `<sf-graph data-g="0.0 o0.0">`, `<sf-graph data-g="0.0 i0.0">`, `id="gf-cin"`,
			`class="reflabel head"`, ">main</a>", "All branches")
		reject(t, body, "style=") // the CSP forbids inline styles
		if n := strings.Count(body, "<svg"); n != 1 {
			t.Errorf("%d <svg> elements; want only the shared fragments", n)
		}
		// The first view built the index; the second is served from it and
		// must be the same page.
		if _, again := f.get(t, "/repo/demo/commits"); again != body {
			t.Error("cached graph page differs from the first one")
		}
		_, all := f.get(t, "/repo/demo/commits?all=1")
		expect(t, all, "<sf-graph", "Selected ref only", "Initial commit")
		// History of a path is a plain list.
		_, hist := f.get(t, "/repo/demo/commits/docs")
		reject(t, hist, "<sf-graph", "<svg", "All branches")
	})

	t.Run("commit", func(t *testing.T) {
		_, list := f.get(t, "/repo/demo/commits")
		i := strings.Index(list, `/repo/demo/commit/`)
		sha := list[i+len("/repo/demo/commit/") : i+len("/repo/demo/commit/")+40]
		res, body := f.get(t, "/repo/demo/commit/"+sha)
		if res.StatusCode != 200 {
			t.Fatalf("status %d", res.StatusCode)
		}
		expect(t, body, "Say hi", "And add a page.", "main.go", "page.html",
			`class="add"`, `class="del"`, "&lt;html&gt;")
		reject(t, body, "<script>alert")

		// Abbreviated hashes redirect to the full one.
		res, _ = f.get(t, "/repo/demo/commit/"+sha[:8])
		if !strings.HasSuffix(res.Request.URL.Path, sha) {
			t.Errorf("short hash ended at %s", res.Request.URL.Path)
		}
	})

	t.Run("refs and log", func(t *testing.T) {
		_, body := f.get(t, "/repo/demo/refs")
		expect(t, body, "main", "default")
		_, body = f.get(t, "/repo/demo/log")
		expect(t, body, "push", "alice", "192.0.2.7")
		_, body = f.get(t, "/log")
		expect(t, body, "demo", "alice", "192.0.2.7")
	})

	t.Run("not found", func(t *testing.T) {
		for _, p := range []string{"/repo/nope", "/repo/demo/blob/nope.txt", "/repo/demo/tree?h=nobranch", "/repo/demo/blob/../../etc/passwd", "/nope"} {
			res, _ := f.get(t, p)
			if res.StatusCode != 404 {
				t.Errorf("%s: status %d", p, res.StatusCode)
			}
		}
	})

	t.Run("clone URL in a browser redirects", func(t *testing.T) {
		res, _ := f.get(t, "/repo/demo.git")
		if res.Request.URL.Path != "/repo/demo" {
			t.Errorf("ended at %s", res.Request.URL.Path)
		}
	})
}

func TestRaw(t *testing.T) {
	f := newFixture(t)
	res, body := f.get(t, "/repo/demo/raw/page.html")
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("HTML served as %q", ct)
	}
	if !strings.Contains(res.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Error("raw lacks sandbox CSP")
	}
	if body != "<html><script>alert(1)</script></html>\n" {
		t.Errorf("body = %q", body)
	}
}

// Pages close the repositories they open: OpenRead keeps pack files open,
// and on Windows an open file blocks renaming or deleting the repository.
// (On Unix the rename works either way; there this only checks it runs.)
func TestPagesReleaseRepos(t *testing.T) {
	f := newFixture(t)
	f.repos.SetBusyWait(200 * time.Millisecond)
	for _, p := range []string{"/repo/demo", "/repo/demo/commits", "/repo/demo/tree/docs", "/repo/demo/blob/main.go", "/repo/demo/raw/page.html"} {
		if res, _ := f.get(t, p); res.StatusCode != 200 {
			t.Fatalf("%s: status %d", p, res.StatusCode)
		}
	}
	if _, err := f.repos.Rename("demo", "demo2"); err != nil {
		t.Fatalf("rename after browsing: %v", err)
	}
}

// While a repository is being moved (its readers drain, repo.ErrInUse),
// every way of reading it answers 503 with Retry-After instead of a 500,
// and comes back once the move is over.
func TestBusyRepository(t *testing.T) {
	f := newFixture(t)
	done := f.repos.HoldReaders("demo")
	paths := []string{
		"/repo/demo", "/repo/demo/commits", "/repo/demo/raw/page.html",
		"/repo/demo/snapshot/demo-main.zip", "/repo/demo.bundle",
		"/repo/demo.git/info/refs?service=git-upload-pack",
	}
	check := func(res *http.Response, body, what string) {
		t.Helper()
		if res.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s: status %d, want 503", what, res.StatusCode)
		}
		if res.Header.Get("Retry-After") != "5" {
			t.Errorf("%s: Retry-After %q", what, res.Header.Get("Retry-After"))
		}
		if !strings.Contains(body, "busy") {
			t.Errorf("%s: body %.200q", what, body)
		}
	}
	for _, p := range paths {
		res, body := f.get(t, p)
		check(res, body, p)
	}
	// The fetch itself: the 200 isn't sent before the repository opens.
	res, err := http.Post(f.srv.URL+"/repo/demo.git/git-upload-pack", "application/x-git-upload-pack-request", strings.NewReader("0000"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	check(res, string(b), "upload-pack POST")
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("upload-pack POST: Content-Type %q", ct)
	}

	done()
	for _, p := range paths {
		if res, _ := f.get(t, p); res.StatusCode != http.StatusOK {
			t.Errorf("%s after the move: status %d", p, res.StatusCode)
		}
	}
}

func TestSmartHTTP(t *testing.T) {
	f := newFixture(t)

	res, body := f.get(t, "/repo/demo.git/info/refs?service=git-upload-pack")
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/x-git-upload-pack-advertisement" {
		t.Fatalf("status %d, type %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	if !strings.HasPrefix(body, "001e# service=git-upload-pack\n0000") || !strings.Contains(body, "refs/heads/main") {
		t.Errorf("advertisement = %q", body)
	}

	for _, p := range []string{
		"/repo/demo.git/info/refs?service=git-receive-pack",
		"/repo/demo.git/info/refs", // dumb HTTP
	} {
		res, _ := f.get(t, p)
		if res.StatusCode != 403 {
			t.Errorf("%s: status %d", p, res.StatusCode)
		}
	}
	res, err := http.Post(f.srv.URL+"/repo/demo.git/git-receive-pack", "application/x-git-receive-pack-request", strings.NewReader("0000"))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Errorf("receive-pack POST: status %d", res.StatusCode)
	}

	res, _ = f.get(t, "/repo/nope.git/info/refs?service=git-upload-pack")
	if res.StatusCode != 404 {
		t.Errorf("missing repo: status %d", res.StatusCode)
	}
}

// TestGitCloneOverHTTP clones and pushes with the real git client.
func TestGitCloneOverHTTP(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "clone")
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gitBin, args...)
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "HOME="+t.TempDir())
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := run("clone", f.srv.URL+"/repo/demo.git", dir); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	b, err := os.ReadFile(filepath.Join(dir, "main.go"))
	if err != nil || !strings.Contains(string(b), "println") {
		t.Fatalf("clone content: %q %v", b, err)
	}
	if out, err := run("-C", dir, "fetch", "origin"); err != nil {
		t.Fatalf("fetch: %v\n%s", err, out)
	}

	// Pushing over HTTP is refused with a useful message.
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = run("-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "add", "new.txt")
	_, _ = run("-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-m", "x")
	out, err := run("-C", dir, "push", "origin", "HEAD:main")
	if err == nil {
		t.Fatalf("push over HTTP succeeded:\n%s", out)
	}
	if !strings.Contains(out, "push over SSH") && !strings.Contains(out, "403") {
		t.Errorf("push error didn't explain itself:\n%s", out)
	}
}

func TestDownloads(t *testing.T) {
	f := newFixture(t)

	// The summary's clone menu links the downloads.
	_, body := f.get(t, "/repo/demo")
	expect(t, body, `/repo/demo/snapshot/demo-main.zip`, `/repo/demo/snapshot/demo-main.tar.gz`, `/repo/demo.bundle`)

	for i := range 2 { // second time round comes from the cache
		res, body := f.get(t, "/repo/demo/snapshot/demo-main.zip")
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/zip" {
			t.Fatalf("zip #%d: %d %q", i, res.StatusCode, res.Header.Get("Content-Type"))
		}
		if !strings.Contains(res.Header.Get("Content-Disposition"), "demo-main.zip") {
			t.Errorf("disposition %q", res.Header.Get("Content-Disposition"))
		}
		zr, err := zip.NewReader(strings.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatalf("zip #%d: %v", i, err)
		}
		var names []string
		for _, zf := range zr.File {
			names = append(names, zf.Name)
		}
		if !slices.ContainsFunc(names, func(n string) bool { return strings.HasSuffix(n, "/docs/guide.md") }) {
			t.Errorf("zip #%d files: %v", i, names)
		}
		if i == 1 && res.ContentLength != int64(len(body)) {
			t.Errorf("cached zip has Content-Length %d, body %d", res.ContentLength, len(body))
		}
	}

	res, body := f.get(t, "/repo/demo/snapshot/whatever.tar.gz?h=main")
	if res.StatusCode != 200 || len(body) < 2 || body[0] != 0x1f || body[1] != 0x8b {
		t.Errorf("tar.gz: %d, %d bytes", res.StatusCode, len(body))
	}
	for _, p := range []string{"/repo/demo/snapshot/demo-main.rar", "/repo/demo/snapshot/demo-nobranch.zip", "/repo/nope/snapshot/nope-main.zip", "/repo/secret.bundle"} {
		if res, _ := f.get(t, p); res.StatusCode != 404 {
			t.Errorf("%s: status %d", p, res.StatusCode)
		}
	}

	res, body = f.get(t, "/repo/demo.bundle")
	if res.StatusCode != 200 || !strings.HasPrefix(body, "# v2 git bundle\n") || !strings.Contains(body, " refs/heads/main\n") {
		t.Fatalf("bundle: %d %.80q", res.StatusCode, body)
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "demo.bundle"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(gitBin, "clone", "-q", filepath.Join(dir, "demo.bundle"), filepath.Join(dir, "c")).CombinedOutput()
	if err != nil {
		t.Fatalf("clone from bundle: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "c", "page.html")); err != nil {
		t.Error("bundle clone lacks page.html")
	}
}

func TestSearchPages(t *testing.T) {
	f := newFixture(t)
	// The secret repo gets the same files, indexed, so the global search
	// below would find them if it didn't leave unlisted repos out.
	populate(t, f.repos.Path("secret"))
	if err := f.search.IndexRepo(context.Background(), "secret", true); err != nil {
		t.Fatal(err)
	}
	waitFor := func(url, want string) string {
		t.Helper()
		var body string
		for range 100 { // the searcher loads new shards asynchronously
			if _, body = f.get(t, url); strings.Contains(body, want) {
				return body
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s never showed %q:\n%s", url, want, body)
		return ""
	}
	// Searching the unlisted repo itself works: it is indexed...
	waitFor("/repo/secret/search?q=println", `href="/repo/secret/blob/main.go`)
	// ...but a global search leaves it out.
	body := waitFor("/search?q=println", "main.go")
	expect(t, body, `href="/repo/demo/blob/main.go?h=main#L3"`, "<mark>println</mark>", "1 file")
	reject(t, body, "/repo/secret/")

	_, body = f.get(t, "/repo/demo/search?q=println")
	expect(t, body, "<mark>println</mark>", `aria-current="page">Search`)

	res, body := f.get(t, "/search?q=foo(")
	if res.StatusCode != 400 {
		t.Errorf("bad query: status %d", res.StatusCode)
	}
	expect(t, body, "bad query")

	_, body = f.get(t, "/search")
	expect(t, body, "query syntax")
}

// commitFile stores a commit whose tree holds just one file, straight into
// r's object store, and returns its hash. parent may be nil.
func commitFile(t *testing.T, r *git.Repository, parent *plumbing.Hash, name, content, msg string) plumbing.Hash {
	t.Helper()
	store := func(o interface {
		Encode(plumbing.EncodedObject) error
	}) plumbing.Hash {
		obj := r.Storer.NewEncodedObject()
		if err := o.Encode(obj); err != nil {
			t.Fatal(err)
		}
		h, err := r.Storer.SetEncodedObject(obj)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	blob := r.Storer.NewEncodedObject()
	blob.SetType(plumbing.BlobObject)
	if w, err := blob.Writer(); err != nil {
		t.Fatal(err)
	} else {
		_, _ = io.WriteString(w, content)
		_ = w.Close()
	}
	blobHash, err := r.Storer.SetEncodedObject(blob)
	if err != nil {
		t.Fatal(err)
	}
	tree := store(&object.Tree{Entries: []object.TreeEntry{{Name: name, Mode: filemode.Regular, Hash: blobHash}}})
	sig := object.Signature{Name: "Alice", Email: "alice@example.com", When: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)}
	c := &object.Commit{Author: sig, Committer: sig, Message: msg, TreeHash: tree}
	if parent != nil {
		c.ParentHashes = []plumbing.Hash{*parent}
	}
	return store(c)
}

// TestBlobLineLimit: a file small in bytes but of very many lines would
// make one table row per line; it gets the "view raw" note instead.
func TestBlobLineLimit(t *testing.T) {
	f := newFixture(t)
	if _, err := f.repos.Create("long", repo.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	r, err := f.repos.Open("long")
	if err != nil {
		t.Fatal(err)
	}
	// 1 MB of newlines: under every byte limit, a million lines.
	head := commitFile(t, r, nil, "empty.txt", strings.Repeat("\n", 1<<20), "lines")
	if err := r.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", head)); err != nil {
		t.Fatal(err)
	}
	res, body := f.get(t, "/repo/long/blob/empty.txt")
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	if len(body) > 64<<10 {
		t.Errorf("page is %d bytes", len(body))
	}
	expect(t, body, "too long to show", `href="/repo/long/raw/empty.txt"`)
}

// TestTagLinksAreUnambiguous: with a branch and a tag both named v1, every
// link to the tag must show the tag, not the branch that wins on a bare
// "?h=v1".
func TestTagLinksAreUnambiguous(t *testing.T) {
	f := newFixture(t)
	if _, err := f.repos.Create("twins", repo.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	r, err := f.repos.Open("twins")
	if err != nil {
		t.Fatal(err)
	}
	onBranch := commitFile(t, r, nil, "branch.txt", "b\n", "On the branch")
	onTag := commitFile(t, r, nil, "tag.txt", "t\n", "On the tag")
	for name, h := range map[plumbing.ReferenceName]plumbing.Hash{
		"refs/heads/main": onBranch, "refs/heads/v1": onBranch, "refs/tags/v1": onTag,
	} {
		if err := r.Storer.SetReference(plumbing.NewHashReference(name, h)); err != nil {
			t.Fatal(err)
		}
	}
	// hrefAfter is the first link after marker, as a browser would follow it.
	hrefAfter := func(body, marker, prefix string) string {
		t.Helper()
		i := strings.Index(body, marker)
		if i < 0 {
			t.Fatalf("no %q in page", marker)
		}
		j := strings.Index(body[i:], `href="`+prefix)
		if j < 0 {
			t.Fatalf("no link to %s after %q", prefix, marker)
		}
		rest := body[i+j+len(`href="`):]
		return html.UnescapeString(rest[:strings.IndexByte(rest, '"')])
	}

	_, refs := f.get(t, "/repo/twins/refs")
	_, summary := f.get(t, "/repo/twins")
	_, graph := f.get(t, "/repo/twins/commits?all=1")
	for where, link := range map[string]string{
		"refs page":   hrefAfter(refs, `<h2 class="section">Tags`, "/repo/twins/tree"),
		"ref picker":  hrefAfter(summary, "<h4>Tags</h4>", "/repo/twins/tree"),
		"graph label": hrefAfter(graph, `class="reflabel tag"`, "/repo/twins/commits"),
	} {
		_, body := f.get(t, link)
		if !strings.Contains(body, "On the tag") || strings.Contains(body, "On the branch") {
			t.Errorf("%s: %s shows the branch, not the tag", where, link)
		}
	}
}

// TestLogHidesRemoteAddr: with web_show_remote_addr off, the logs still
// show who pushed but not from where.
func TestLogHidesRemoteAddr(t *testing.T) {
	f := newFixture(t, func(c *config.Config) { c.Log.WebShowRemoteAddr = false })
	for _, p := range []string{"/repo/demo/log", "/log"} {
		_, body := f.get(t, p)
		expect(t, body, "alice")
		reject(t, body, "192.0.2.7")
	}
}

// TestIndexBusyRepository: the index page doesn't open a repository that a
// delete or rename is waiting on (it would help keep it from moving), shows
// it as busy instead, and closes what it does open, so on Windows the
// repository can be renamed right after.
func TestIndexBusyRepository(t *testing.T) {
	f := newFixture(t)
	f.repos.SetBusyWait(200 * time.Millisecond)
	done := f.repos.HoldReaders("demo")
	res, body := f.get(t, "/")
	if res.StatusCode != http.StatusOK || !strings.Contains(body, "/repo/demo") || !strings.Contains(body, ">busy<") {
		t.Errorf("index while demo is busy: status %d, body %.400q", res.StatusCode, body)
	}
	done()
	res, body = f.get(t, "/")
	if res.StatusCode != http.StatusOK || strings.Contains(body, ">busy<") {
		t.Errorf("index after: status %d, body %.400q", res.StatusCode, body)
	}
	if _, err := f.repos.Rename("demo", "demo2"); err != nil {
		t.Fatalf("rename after the index page: %v", err)
	}
}
