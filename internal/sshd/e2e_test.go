package sshd

// End-to-end tests: a real Superfund SSH server on a loopback port, driven by
// the real git and ssh binaries. They are skipped if either isn't installed.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/githost"
	"github.com/indrora/superfund/internal/keys"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
	gossh "golang.org/x/crypto/ssh"
)

type testKey struct {
	path   string // private key file
	line   string // authorized_keys line
	signer gossh.Signer
	key    keys.Key
}

type env struct {
	t      *testing.T
	dir    string
	port   int
	repos  *repo.Manager
	events *events.Log
	srv    *Server
	gitCfg string
	users  *atomic.Pointer[keys.Set] // the keyfile's keys; tests may swap it

	admin, alice, bob, outsider testKey
}

func newTestKey(t *testing.T, dir, name string) testKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := gossh.MarshalPrivateKey(priv, name)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	sp, _ := gossh.NewPublicKey(pub)
	signer, _ := gossh.NewSignerFromKey(priv)
	line := strings.TrimSpace(string(gossh.MarshalAuthorizedKey(sp))) + " " + name
	k, err := keys.ParseLine(line)
	if err != nil {
		t.Fatal(err)
	}
	return testKey{path: path, line: line, signer: signer, key: k}
}

func setup(t *testing.T) *env {
	t.Helper()
	for _, bin := range []string{"git", "ssh"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	dir := t.TempDir()
	e := &env{t: t, dir: dir}
	e.admin = newTestKey(t, dir, "admin")
	e.alice = newTestKey(t, dir, "alice")
	e.bob = newTestKey(t, dir, "bob")
	e.outsider = newTestKey(t, dir, "outsider")

	logger := log.New(io.Discard)
	if testing.Verbose() {
		logger = log.NewWithOptions(os.Stderr, log.Options{Level: log.DebugLevel})
	}
	st, err := store.Open("", logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e.repos, err = repo.NewManager(filepath.Join(dir, "data"), st, logger)
	if err != nil {
		t.Fatal(err)
	}
	e.events = events.NewLog(st, 0, func(string) bool { return true })
	bus := events.NewBus(e.events, logger)

	admins := keys.NewSet([]keys.Key{e.admin.key})
	e.users = &atomic.Pointer[keys.Set]{}
	e.users.Store(keys.NewSet([]keys.Key{e.alice.key, e.bob.key}))
	cfg := config.Default()
	cfg.Server.SSH.HostKey = filepath.Join(dir, "data", "host_ed25519")

	srv, err := New(Options{
		Git:    &githost.Service{Repos: e.repos, Bus: bus, Log: logger},
		Keys:   func() *keys.Set { return e.users.Load() },
		Admins: func() *keys.Set { return admins },
		Config: func() *config.Config { return cfg },
		Log:    logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e.port = l.Addr().(*net.TCPAddr).Port
	e.srv = srv
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	// An isolated git config so the user's own settings can't interfere.
	e.gitCfg = filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(e.gitCfg, []byte(
		"[user]\n\tname = Test\n\temail = test@example.invalid\n"+
			"[init]\n\tdefaultBranch = main\n"+
			"[advice]\n\tdetachedHead = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return e
}

// with returns a copy of e whose helpers report failures to t (a subtest).
func (e *env) with(t *testing.T) *env {
	c := *e
	c.t = t
	return &c
}

func (e *env) url(name string) string {
	return fmt.Sprintf("ssh://git@127.0.0.1:%d/repo/%s.git", e.port, name)
}

// git runs git as key in dir and returns combined output.
func (e *env) git(k testKey, dir string, args ...string) (string, error) {
	e.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	sshCmd := fmt.Sprintf("ssh -i %q -o IdentitiesOnly=yes -o StrictHostKeyChecking=no "+
		"-o UserKnownHostsFile=/dev/null -o BatchMode=yes -o LogLevel=ERROR",
		filepath.ToSlash(k.path))
	cmd.Env = append(os.Environ(),
		"GIT_SSH_COMMAND="+sshCmd,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+e.gitCfg,
		"GIT_TERMINAL_PROMPT=0",
		"HOME="+e.dir,
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (e *env) mustGit(k testKey, dir string, args ...string) string {
	e.t.Helper()
	out, err := e.git(k, dir, args...)
	if err != nil {
		e.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (e *env) failGit(k testKey, dir, want string, args ...string) {
	e.t.Helper()
	out, err := e.git(k, dir, args...)
	if err == nil {
		e.t.Fatalf("git %s succeeded, want failure\n%s", strings.Join(args, " "), out)
	}
	if !strings.Contains(out, want) {
		e.t.Fatalf("git %s output lacks %q:\n%s", strings.Join(args, " "), want, out)
	}
}

// workdir makes a fresh repo with one commit.
func (e *env) workdir(k testKey, name string) string {
	e.t.Helper()
	d := filepath.Join(e.dir, "work-"+name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		e.t.Fatal(err)
	}
	e.mustGit(k, d, "init", "-q")
	e.commit(k, d, "README", "hello\n")
	return d
}

func (e *env) commit(k testKey, dir, file, content string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
	e.mustGit(k, dir, "add", file)
	e.mustGit(k, dir, "commit", "-q", "-m", "edit "+file)
}

func (e *env) pushEvents(name string) []events.PushData {
	e.t.Helper()
	evs, _, err := e.events.List(events.Query{Repo: name, Type: events.TypePush})
	if err != nil {
		e.t.Fatal(err)
	}
	out := make([]events.PushData, len(evs))
	for i, ev := range evs {
		if err := ev.Decode(&out[i]); err != nil {
			e.t.Fatal(err)
		}
	}
	return out
}

func TestE2E(t *testing.T) {
	e := setup(t)
	work := e.workdir(e.alice, "alice")

	t.Run("push creates repo", func(t *testing.T) {
		e := e.with(t)
		e.mustGit(e.alice, work, "branch", "dev")
		out := e.mustGit(e.alice, work, "push", e.url("proj"), "main", "dev")
		if !strings.Contains(out, "Created repository proj") {
			t.Errorf("no creation message:\n%s", out)
		}
		head, err := e.repos.HEAD("proj")
		if err != nil || head != plumbing.NewBranchReferenceName("main") {
			t.Fatalf("HEAD = %s, %v", head, err)
		}
		pe := e.pushEvents("proj")
		if len(pe) != 1 || !pe[0].Created || len(pe[0].Commands) != 2 || pe[0].Commands[0].Kind != events.KindCreate {
			t.Fatalf("push events = %+v", pe)
		}
	})

	clone := filepath.Join(e.dir, "bob-clone")
	t.Run("clone and incremental fetch", func(t *testing.T) {
		e := e.with(t)
		e.mustGit(e.bob, e.dir, "clone", "-q", e.url("proj"), clone)
		if b, err := os.ReadFile(filepath.Join(clone, "README")); err != nil || string(b) != "hello\n" {
			t.Fatalf("clone content = %q, %v", b, err)
		}
		// New history on the server; bob already has the old commits, so
		// this exercises have/ACK negotiation.
		e.commit(e.alice, work, "second", "2\n")
		e.commit(e.alice, work, "third", "3\n")
		e.mustGit(e.alice, work, "push", "-q", e.url("proj"), "main")
		e.mustGit(e.bob, clone, "pull", "-q", "--ff-only")
		if _, err := os.Stat(filepath.Join(clone, "third")); err != nil {
			t.Fatal("pull did not bring the new commits")
		}
		if pe := e.pushEvents("proj"); pe[0].Commands[0].Kind != events.KindFastForward {
			t.Fatalf("kind = %s, want ff", pe[0].Commands[0].Kind)
		}
	})

	t.Run("force push is logged", func(t *testing.T) {
		e := e.with(t)
		e.mustGit(e.alice, work, "commit", "-q", "--amend", "-m", "rewritten")
		e.mustGit(e.alice, work, "push", "-q", "--force", e.url("proj"), "main")
		if pe := e.pushEvents("proj"); pe[0].Commands[0].Kind != events.KindForce {
			t.Fatalf("kind = %s, want force", pe[0].Commands[0].Kind)
		}
		e.mustGit(e.bob, clone, "fetch", "-q")
	})

	t.Run("ref rules", func(t *testing.T) {
		e := e.with(t)
		// dev still exists, so main can't go yet; the client is told how to
		// delete the repository instead.
		e.failGit(e.alice, work, "refusing to delete the default branch", "push", e.url("proj"), ":main")
		e.failGit(e.alice, work, "remote:     git push --force origin :main", "push", e.url("proj"), ":main")
		e.failGit(e.alice, work, "only refs/heads/* and refs/tags/*", "push", e.url("proj"), "HEAD:refs/notes/x")
		e.mustGit(e.alice, work, "push", "-q", e.url("proj"), ":dev")
		if pe := e.pushEvents("proj"); pe[0].Commands[0].Kind != events.KindDelete {
			t.Fatalf("kind = %s, want delete", pe[0].Commands[0].Kind)
		}
	})

	t.Run("annotated tags", func(t *testing.T) {
		e := e.with(t)
		e.mustGit(e.alice, work, "tag", "-a", "v1", "-m", "v1")
		e.mustGit(e.alice, work, "push", "-q", e.url("proj"), "v1")
		out := e.mustGit(e.bob, clone, "ls-remote", e.url("proj"))
		if !strings.Contains(out, "refs/tags/v1^{}") || !strings.Contains(out, "HEAD") {
			t.Fatalf("ls-remote:\n%s", out)
		}
		e.mustGit(e.bob, clone, "fetch", "-q", "--tags")
	})

	t.Run("locked repo", func(t *testing.T) {
		e := e.with(t)
		if _, err := e.repos.Update("proj", func(m *repo.Meta) error { m.Locked = true; return nil }); err != nil {
			t.Fatal(err)
		}
		e.commit(e.alice, work, "locked", "x\n")
		e.failGit(e.alice, work, "proj is locked", "push", e.url("proj"), "main")
		e.mustGit(e.admin, work, "push", "-q", e.url("proj"), "main") // admins bypass
		if _, err := e.repos.Update("proj", func(m *repo.Meta) error { m.Locked = false; return nil }); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("push-keys", func(t *testing.T) {
		e := e.with(t)
		// Landing .push-keys is allowed (no file yet); afterwards it binds.
		e.commit(e.alice, work, ".push-keys", e.alice.line+"\n")
		e.mustGit(e.alice, work, "push", "-q", e.url("proj"), "main")
		e.commit(e.bob, clone, "bob", "b\n")
		e.mustGit(e.bob, clone, "pull", "-q", "--rebase")
		e.failGit(e.bob, clone, "not listed in proj's .push-keys", "push", e.url("proj"), "main")
		e.mustGit(e.admin, clone, "push", "-q", e.url("proj"), "main")

		// A .push-keys that doesn't parse locks out everyone but admins.
		e.mustGit(e.alice, work, "pull", "-q", "--rebase", e.url("proj"), "main")
		e.commit(e.alice, work, ".push-keys", "garbage\n")
		e.mustGit(e.alice, work, "push", "-q", e.url("proj"), "main")
		e.commit(e.alice, work, "after", "x\n")
		e.failGit(e.alice, work, "can't be read", "push", e.url("proj"), "main")
	})

	t.Run("mirror is read-only", func(t *testing.T) {
		e := e.with(t)
		if _, err := e.repos.Create("mir", repo.CreateOptions{Mirror: true}); err != nil {
			t.Fatal(err)
		}
		e.failGit(e.admin, work, "mirror repositories are read-only", "push", e.url("mir"), "main")
	})

	t.Run("empty and missing repos", func(t *testing.T) {
		e := e.with(t)
		if _, err := e.repos.Create("empty", repo.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		out := e.mustGit(e.bob, e.dir, "clone", e.url("empty"), filepath.Join(e.dir, "empty-clone"))
		if !strings.Contains(out, "empty repository") {
			t.Errorf("clone of empty repo said:\n%s", out)
		}
		e.failGit(e.bob, e.dir, `repository "nope" not found`, "clone", e.url("nope"), filepath.Join(e.dir, "nope"))
		e.failGit(e.alice, work, "invalid repository name", "push", fmt.Sprintf("ssh://git@127.0.0.1:%d/repo/a/b.git", e.port), "main")
	})

	t.Run("shallow clone refused", func(t *testing.T) {
		e := e.with(t)
		e.failGit(e.bob, e.dir, "shallow", "clone", "--depth", "1", e.url("proj"), filepath.Join(e.dir, "shallow"))
	})

	t.Run("unknown key refused", func(t *testing.T) {
		e := e.with(t)
		e.failGit(e.outsider, e.dir, "Permission denied", "ls-remote", e.url("proj"))
	})

	t.Run("nothing to push", func(t *testing.T) {
		e := e.with(t)
		e.mustGit(e.alice, work, "pull", "-q", "--rebase", e.url("proj"), "main")
		// The shared worktree may hold commits from earlier subtests: push
		// them, so the second push really has nothing to send.
		e.mustGit(e.admin, work, "push", "-q", e.url("proj"), "main")
		out := e.mustGit(e.admin, work, "push", e.url("proj"), "main")
		if !strings.Contains(out, "up-to-date") {
			t.Errorf("second push said:\n%s", out)
		}
	})
}

// session runs one SSH command with the Go client and returns stdout, stderr
// and the exit status.
func (e *env) session(k testKey, cmd string) (string, string, int) {
	e.t.Helper()
	c, err := gossh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", e.port), &gossh.ClientConfig{
		User:            "git",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(k.signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	defer c.Close()
	s, err := c.NewSession()
	if err != nil {
		e.t.Fatal(err)
	}
	defer s.Close()
	var stdout, stderr strings.Builder
	s.Stdout, s.Stderr = &stdout, &stderr
	code := 0
	if cmd == "" {
		err = s.Shell()
		if err == nil {
			err = s.Wait()
		}
	} else {
		err = s.Run(cmd)
	}
	if ee, ok := err.(*gossh.ExitError); ok {
		code = ee.ExitStatus()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return stdout.String(), stderr.String(), code
}

func TestSessions(t *testing.T) {
	e := setup(t)

	out, _, code := e.session(e.alice, "")
	if code != 0 || !strings.Contains(out, "Hi alice") || strings.Contains(out, "admin") {
		t.Errorf("alice help (exit %d):\n%s", code, out)
	}
	out, _, _ = e.session(e.admin, "")
	if !strings.Contains(out, "You are an admin") {
		t.Errorf("admin help:\n%s", out)
	}

	cases := []struct {
		k    testKey
		cmd  string
		code int
		want string
	}{
		{e.alice, "functl key list", 1, "functl is for admins"},
		{e.admin, "functl key list", 1, "not available yet"},
		{e.alice, "bash", 127, "unknown command"},
		{e.alice, "git-upload-pack x; rm -rf /", 1, "shell syntax"},
		{e.alice, "git-upload-archive 'x'", 1, "not supported"},
		{e.alice, "git-upload-pack", 1, "usage"},
	}
	for _, c := range cases {
		_, stderr, code := e.session(c.k, c.cmd)
		if code != c.code || !strings.Contains(stderr, c.want) {
			t.Errorf("%q: exit %d stderr %q; want exit %d containing %q", c.cmd, code, stderr, c.code, c.want)
		}
	}
}

// A key removed from the keyfile after its connection authenticated can't
// start a session on that connection.
func TestRemovedKeyLosesSessions(t *testing.T) {
	e := setup(t)
	c, err := gossh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", e.port), &gossh.ClientConfig{
		User:            "git",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(e.bob.signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	e.users.Store(keys.NewSet([]keys.Key{e.alice.key})) // bob removed

	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var stderr strings.Builder
	s.Stderr = &stderr
	err = s.Run("git-upload-pack proj")
	if ee, ok := err.(*gossh.ExitError); !ok || ee.ExitStatus() == 0 || !strings.Contains(stderr.String(), "no longer authorized") {
		t.Errorf("err %v, stderr %q", err, stderr.String())
	}
}
