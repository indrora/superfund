package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/indrora/superfund/internal/events"
)

// testRepo makes a bare repo on disk with one commit: a file, an executable
// in a subdirectory, a symlink, and an annotated tag.
func testRepo(t *testing.T) (*git.Repository, *object.Commit) {
	t.Helper()
	r, err := git.PlainInit(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	st := r.Storer
	blob := func(s string) plumbing.Hash {
		o := st.NewEncodedObject()
		o.SetType(plumbing.BlobObject)
		w, _ := o.Writer()
		_, _ = io.WriteString(w, s)
		_ = w.Close()
		h, err := st.SetEncodedObject(o)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	tree := func(entries ...object.TreeEntry) plumbing.Hash {
		o := st.NewEncodedObject()
		if err := (&object.Tree{Entries: entries}).Encode(o); err != nil {
			t.Fatal(err)
		}
		h, err := st.SetEncodedObject(o)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	sub := tree(object.TreeEntry{Name: "run.sh", Mode: filemode.Executable, Hash: blob("#!/bin/sh\necho hi\n")})
	root := tree(
		object.TreeEntry{Name: "README", Mode: filemode.Regular, Hash: blob("hello\n")},
		object.TreeEntry{Name: "bin", Mode: filemode.Dir, Hash: sub},
		object.TreeEntry{Name: "link", Mode: filemode.Symlink, Hash: blob("README")},
	)
	sig := object.Signature{Name: "T", Email: "t@example.com", When: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	c := &object.Commit{Author: sig, Committer: sig, Message: "init\n", TreeHash: root}
	o := st.NewEncodedObject()
	if err := c.Encode(o); err != nil {
		t.Fatal(err)
	}
	ch, err := st.SetEncodedObject(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetReference(plumbing.NewHashReference("refs/heads/main", ch)); err != nil {
		t.Fatal(err)
	}
	if err := st.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateTag("v1", ch, &git.CreateTagOptions{Tagger: &sig, Message: "v1"}); err != nil {
		t.Fatal(err)
	}
	commit, err := r.CommitObject(ch)
	if err != nil {
		t.Fatal(err)
	}
	return r, commit
}

func TestZip(t *testing.T) {
	_, c := testRepo(t)
	var b bytes.Buffer
	if err := WriteZip(context.Background(), &b, c, "demo-abc"); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(b.Bytes()), int64(b.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if zr.Comment != c.Hash.String() {
		t.Errorf("comment = %q", zr.Comment)
	}
	got := map[string]*zip.File{}
	for _, f := range zr.File {
		got[f.Name] = f
	}
	for _, want := range []string{"demo-abc/README", "demo-abc/bin/", "demo-abc/bin/run.sh", "demo-abc/link"} {
		if got[want] == nil {
			t.Errorf("missing %s (have %v)", want, keys(got))
		}
	}
	if f := got["demo-abc/bin/run.sh"]; f != nil && f.Mode().Perm() != 0o755 {
		t.Errorf("run.sh mode %v", f.Mode())
	}
	if f := got["demo-abc/link"]; f != nil && f.Mode()&os.ModeSymlink == 0 {
		t.Errorf("link mode %v", f.Mode())
	}
	if f := got["demo-abc/README"]; f != nil {
		rc, _ := f.Open()
		data, _ := io.ReadAll(rc)
		rc.Close()
		if string(data) != "hello\n" {
			t.Errorf("README = %q", data)
		}
	}
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestTarGz(t *testing.T) {
	_, c := testRepo(t)
	var b bytes.Buffer
	if err := WriteTarGz(context.Background(), &b, c, "demo-abc"); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(&b)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	got := map[string]*tar.Header{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got[h.Name] = h
		if h.Name == "demo-abc/README" {
			data, _ := io.ReadAll(tr)
			if string(data) != "hello\n" {
				t.Errorf("README = %q", data)
			}
		}
	}
	if h := got["demo-abc/link"]; h == nil || h.Typeflag != tar.TypeSymlink || h.Linkname != "README" {
		t.Errorf("link = %+v", h)
	}
	if h := got["demo-abc/bin/run.sh"]; h == nil || h.Mode != 0o755 {
		t.Errorf("run.sh = %+v", h)
	}
}

func TestBundle(t *testing.T) {
	r, c := testRepo(t)
	refs, err := BundleRefs(r.Storer, "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, ref := range refs {
		names = append(names, ref.Name.String())
	}
	if strings.Join(names, ",") != "HEAD,refs/heads/main,refs/tags/v1" {
		t.Fatalf("refs = %v", names)
	}
	if BundleKey(refs) == BundleKey(refs[1:]) {
		t.Error("bundle key ignores refs")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "demo.bundle")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteBundle(context.Background(), f, r.Storer, refs); err != nil {
		t.Fatal(err)
	}
	f.Close()

	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(gitBin, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	// verify needs a repository to run in.
	run("init", "-q", "scratch")
	cmd := exec.Command(gitBin, "bundle", "verify", path)
	cmd.Dir = filepath.Join(dir, "scratch")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bundle verify: %v\n%s", err, out)
	}
	run("clone", "-q", path, "clone")
	if got := strings.TrimSpace(run("-C", "clone", "rev-parse", "HEAD")); got != c.Hash.String() {
		t.Errorf("cloned HEAD = %s, want %s", got, c.Hash)
	}
	if !strings.Contains(run("-C", "clone", "tag"), "v1") {
		t.Error("tag missing from clone")
	}
}

func newCache(t *testing.T, max int64) *Cache {
	t.Helper()
	var budget atomic.Int64
	budget.Store(max)
	return newCacheBudget(t, &budget)
}

func newCacheBudget(t *testing.T, budget *atomic.Int64) *Cache {
	t.Helper()
	root := t.TempDir()
	c, err := NewCache(filepath.Join(root, "cache"), filepath.Join(root, "tmp"), budget.Load, log.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCacheHitAndDedup(t *testing.T) {
	c := newCache(t, 1<<20)
	var builds atomic.Int32
	release := make(chan struct{})
	build := func(w io.Writer) error {
		builds.Add(1)
		<-release
		_, err := io.WriteString(w, "archive bytes")
		return err
	}
	var wg sync.WaitGroup
	outs := make([]bytes.Buffer, 5)
	for i := range outs {
		wg.Go(func() {
			if err := c.Serve(context.Background(), "demo", "x.zip", &outs[i], nil, build); err != nil {
				t.Error(err)
			}
		})
	}
	time.Sleep(100 * time.Millisecond) // let them pile up on the singleflight
	close(release)
	wg.Wait()
	for i := range outs {
		if outs[i].String() != "archive bytes" {
			t.Errorf("client %d got %q", i, outs[i].String())
		}
	}
	if n := builds.Load(); n != 1 {
		t.Errorf("built %d times, want 1", n)
	}
	var size int64
	var b bytes.Buffer
	if err := c.Serve(context.Background(), "demo", "x.zip", &b, func(n int64) { size = n }, build); err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 1 || size != int64(len("archive bytes")) {
		t.Errorf("cache miss on a hit: builds=%d size=%d", builds.Load(), size)
	}
}

type failWriter struct{ n int }

func (f *failWriter) Write(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, errors.New("client went away")
	}
	f.n--
	return len(p), nil
}

func TestCacheDiscardsPartial(t *testing.T) {
	c := newCache(t, 1<<20)
	build := func(w io.Writer) error {
		for range 3 {
			if _, err := io.WriteString(w, "chunk"); err != nil {
				return err
			}
		}
		return nil
	}
	if err := c.Serve(context.Background(), "demo", "x.zip", &failWriter{n: 1}, nil, build); err == nil {
		t.Fatal("expected the client error")
	}
	if _, err := os.Stat(filepath.Join(c.Dir(), "demo", "x.zip")); err == nil {
		t.Error("partial archive was cached")
	}
	if _, n := c.Size(); n != 0 {
		t.Errorf("%d files cached", n)
	}
}

func TestCacheEvicts(t *testing.T) {
	var budget atomic.Int64
	budget.Store(1 << 20) // roomy while filling, so background eviction does nothing
	c := newCacheBudget(t, &budget)
	for i, name := range []string{"a.zip", "b.zip", "c.zip"} {
		err := c.Serve(context.Background(), "demo", name, io.Discard, nil, func(w io.Writer) error {
			_, err := w.Write(bytes.Repeat([]byte{'x'}, 10))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		// Distinct mtimes so LRU order is well defined.
		old := time.Now().Add(time.Duration(i-10) * time.Minute)
		_ = os.Chtimes(filepath.Join(c.Dir(), "demo", name), old, old)
	}
	budget.Store(25)
	c.evict(true)
	total, n := c.Size()
	if total > 25 || n != 2 {
		t.Errorf("after eviction: %d bytes in %d files", total, n)
	}
	if _, err := os.Stat(filepath.Join(c.Dir(), "demo", "a.zip")); err == nil {
		t.Error("oldest file survived")
	}
	if err := c.DropRepo("demo"); err != nil {
		t.Fatal(err)
	}
	if _, n := c.Size(); n != 0 {
		t.Error("DropRepo left files")
	}
	if _, err := c.path("..", "x"); err == nil {
		t.Error("path accepted ..")
	}
}

// Archives go away with their repo: deleted (functl or a push removing the
// last branch both publish repo.delete), renamed away, or flushed. Other
// repos' archives stay, except on a flush of everything.
func TestCacheListenDrops(t *testing.T) {
	cases := []struct {
		name  string
		typ   string
		repo  string
		data  any
		gone  []string
		stays []string
	}{
		{"delete", events.TypeRepoDelete, "a", events.ChangeData{Note: "trash x"}, []string{"a"}, []string{"b"}},
		{"rename", events.TypeRepoRename, "c", events.ChangeData{Before: "a", After: "c"}, []string{"a"}, []string{"b"}},
		{"flush one", events.TypeAdminCacheFlush, "a", nil, []string{"a"}, []string{"b"}},
		{"flush all", events.TypeAdminCacheFlush, "", events.ChangeData{Note: "all repositories"}, []string{"a", "b"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCache(t, 1<<20)
			for _, repo := range []string{"a", "b"} {
				if err := os.MkdirAll(filepath.Join(c.Dir(), repo), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(c.Dir(), repo, "x.zip"), []byte("zip"), 0o640); err != nil {
					t.Fatal(err)
				}
			}
			bus := events.NewBus(nil, log.New(io.Discard))
			ch := bus.Subscribe("archive", 4)
			done := make(chan struct{})
			go func() { c.Listen(context.Background(), ch); close(done) }()
			ev, err := events.New(tc.typ, tc.repo, events.SystemActor, tc.data)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := bus.Publish(ev); err != nil {
				t.Fatal(err)
			}
			bus.Close() // Listen returns once it has handled the event
			<-done
			for _, repo := range tc.gone {
				if _, err := os.Stat(filepath.Join(c.Dir(), repo)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s's archives survived: %v", repo, err)
				}
			}
			for _, repo := range tc.stays {
				if _, err := os.Stat(filepath.Join(c.Dir(), repo, "x.zip")); err != nil {
					t.Errorf("%s's archives were dropped: %v", repo, err)
				}
			}
			if _, err := os.Stat(c.Dir()); err != nil {
				t.Errorf("cache root removed: %v", err)
			}
		})
	}
}

// Events the bus dropped while Listen was behind are made up: missed deletes
// drop those repos, and a missed rename (whose old name is lost with the
// payload) drops everything.
func TestCacheListenMissed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		evs   []events.Event
		gone  []string
		stays []string
	}{
		{"deletes", []events.Event{{Type: events.TypeRepoDelete, Repo: "x"}, {Type: events.TypeRepoDelete, Repo: "a"}}, []string{"a"}, []string{"b"}},
		{"rename", []events.Event{{Type: events.TypeRepoDelete, Repo: "x"}, {Type: events.TypeRepoRename, Repo: "c"}}, []string{"a", "b"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCache(t, 1<<20)
			for _, repo := range []string{"a", "b"} {
				if err := os.MkdirAll(filepath.Join(c.Dir(), repo), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(c.Dir(), repo, "x.zip"), []byte("zip"), 0o640); err != nil {
					t.Fatal(err)
				}
			}
			bus := events.NewBus(nil, log.New(io.Discard))
			sub := bus.Subscribe("archive", 1) // nobody reads yet: the 2nd event is dropped
			for _, ev := range tc.evs {
				if _, err := bus.Publish(ev); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan struct{})
			go func() { c.Listen(context.Background(), sub); close(done) }()
			// Listen handles the buffered event and the missed signal; give it
			// until the expected directories are gone.
			deadline := time.Now().Add(5 * time.Second)
			for _, repo := range tc.gone {
				for {
					if _, err := os.Stat(filepath.Join(c.Dir(), repo)); errors.Is(err, os.ErrNotExist) {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s's archives survived a missed event", repo)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			bus.Close()
			<-done
			for _, repo := range tc.stays {
				if _, err := os.Stat(filepath.Join(c.Dir(), repo, "x.zip")); err != nil {
					t.Errorf("%s's archives were dropped: %v", repo, err)
				}
			}
		})
	}
}
