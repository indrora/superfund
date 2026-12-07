// Package gittest builds synthetic repositories for tests: hundreds of
// commits on nested branches that end in merges, rebases and dead ends, so
// history code (path logs, the commit graph, last-change dates) is checked
// against shapes real projects have, not just a straight line.
package gittest

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"path"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage"
)

// Options shape a generated history.
type Options struct {
	Seed      uint64 // same seed, same repository
	MainLen   int    // commits on main (before branches are added)
	MaxDepth  int    // how deeply branches nest (branches off branches), 2-6
	BranchPct int    // chance (%) that a commit spawns a branch
	SameTime  bool   // give runs of commits identical timestamps (clock skew)
}

// DAG is a generated repository.
type DAG struct {
	Repo    *git.Repository
	Main    plumbing.Hash   // tip of refs/heads/main
	Tips    []plumbing.Hash // every ref's commit (main, dead ends, pre-rebase refs)
	Paths   []string        // every file path ever written
	Dirs    []string        // every directory ever written
	Commits int             // commits created (including ones only reachable from dead-end refs)
	Merges  int
	Rebases int
	Dead    int
	Depth   int // deepest branch nesting reached
}

// Paths files are drawn from: a few levels deep, so path-history code has
// directory trees to compare at every depth.
var pool = []string{
	"README", "LICENSE", "go.mod",
	"cmd/tool/main.go", "cmd/tool/flags.go",
	"internal/a/a.go", "internal/a/a_test.go", "internal/a/b/b.go",
	"internal/a/b/c/c.go", "internal/a/b/c/d/deep.go", "internal/z/z.go",
	"docs/guide.md", "docs/img/logo.txt",
}

// line is one branch being built.
type line struct {
	name    string
	tip     plumbing.Hash
	files   map[string]string // path -> content at tip
	changed map[string]bool   // paths changed since the branch forked
	depth   int
}

type builder struct {
	t     testing.TB
	st    storage.Storer
	rng   *rand.Rand
	opts  Options
	clock time.Time
	n     int
	dag   *DAG
	paths map[string]bool
	dead  int
}

// Build generates a repository in memory-backed or on-disk storage st (use a
// filesystem storage to compare against the git command).
func Build(t testing.TB, st storage.Storer, opts Options) *DAG {
	t.Helper()
	if opts.MainLen <= 0 {
		opts.MainLen = 60
	}
	opts.MaxDepth = min(max(opts.MaxDepth, 2), 6)
	if opts.BranchPct <= 0 {
		opts.BranchPct = 30
	}
	r, err := git.Init(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &builder{t: t, st: st, rng: rand.New(rand.NewPCG(opts.Seed, opts.Seed^0x9e3779b97f4a7c15)), opts: opts,
		clock: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), dag: &DAG{Repo: r}, paths: map[string]bool{}}

	main := &line{name: "main", files: map[string]string{}, changed: map[string]bool{}}
	b.commit(main, "initial commit", []string{"README", "go.mod"})
	for i := 0; i < opts.MainLen; i++ {
		b.work(main, 1)
	}
	b.setRef("refs/heads/main", main.tip)
	if err := st.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	b.dag.Main = main.tip

	refs, _ := st.IterReferences()
	_ = refs.ForEach(func(ref *plumbing.Reference) error {
		if ref.Type() == plumbing.HashReference {
			b.dag.Tips = append(b.dag.Tips, ref.Hash())
		}
		return nil
	})
	for p := range b.paths {
		b.dag.Paths = append(b.dag.Paths, p)
	}
	sort.Strings(b.dag.Paths)
	dirs := map[string]bool{}
	for _, p := range b.dag.Paths {
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	for d := range dirs {
		b.dag.Dirs = append(b.dag.Dirs, d)
	}
	sort.Strings(b.dag.Dirs)
	return b.dag
}

// work adds one commit to l and maybe grows a branch off it, which ends by
// merging back, being rebased onto l, or being abandoned.
func (b *builder) work(l *line, depth int) {
	b.commit(l, fmt.Sprintf("%s: change %d", l.name, b.n), b.pick(1+b.rng.IntN(3)))
	if depth > b.opts.MaxDepth || b.rng.IntN(100) >= b.opts.BranchPct {
		return
	}
	b.dag.Depth = max(b.dag.Depth, depth)
	child := &line{name: fmt.Sprintf("%s/f%d", l.name, b.n), tip: l.tip, files: clone(l.files), changed: map[string]bool{}, depth: depth}
	for i, n := 0, 2+b.rng.IntN(6); i < n; i++ {
		b.work(child, depth+1)
	}
	// Meanwhile the parent moves on, so merges are real merges.
	for i, n := 0, b.rng.IntN(3); i < n; i++ {
		b.commit(l, fmt.Sprintf("%s: meanwhile %d", l.name, b.n), b.pick(1))
	}
	switch b.rng.IntN(10) {
	case 0, 1, 2, 3, 4: // merge
		b.merge(l, child)
	case 5, 6, 7: // rebase onto the parent, then fast-forward it
		b.rebase(l, child)
	default: // dead end: left on a branch nobody merges
		b.dead++
		b.dag.Dead++
		b.setRef(plumbing.ReferenceName("refs/heads/dead/"+fmt.Sprint(b.dead)), child.tip)
	}
}

// pick chooses n distinct paths to write.
func (b *builder) pick(n int) []string {
	out := map[string]bool{}
	for len(out) < n {
		out[pool[b.rng.IntN(len(pool))]] = true
	}
	ps := make([]string, 0, n)
	for p := range out {
		ps = append(ps, p)
	}
	sort.Strings(ps)
	return ps
}

// tick advances the clock; with SameTime, runs of commits share a second.
func (b *builder) tick() time.Time {
	if !b.opts.SameTime || b.rng.IntN(3) == 0 {
		b.clock = b.clock.Add(time.Minute)
	}
	return b.clock
}

// commit writes paths (new content, or deletes ~1 in 8 existing files) on l.
func (b *builder) commit(l *line, msg string, paths []string) {
	b.n++
	for _, p := range paths {
		if _, ok := l.files[p]; ok && len(l.files) > 2 && b.rng.IntN(8) == 0 {
			delete(l.files, p)
		} else {
			l.files[p] = fmt.Sprintf("%s\nversion %d\n", p, b.n)
			b.paths[p] = true
		}
		l.changed[p] = true
	}
	var parents []plumbing.Hash
	if !l.tip.IsZero() {
		parents = []plumbing.Hash{l.tip}
	}
	l.tip = b.writeCommit(msg, l.files, parents)
}

// merge makes a merge commit on l with child as second parent. Files the
// child changed take the child's version.
func (b *builder) merge(l, child *line) {
	b.dag.Merges++
	for p := range child.changed {
		if c, ok := child.files[p]; ok {
			l.files[p] = c
		} else {
			delete(l.files, p)
		}
		l.changed[p] = true
	}
	b.n++
	l.tip = b.writeCommit(fmt.Sprintf("Merge %s into %s", child.name, l.name), l.files, []plumbing.Hash{l.tip, child.tip})
}

// rebase replays the child's changes onto l as one new commit per original
// file change set, moves l there, and keeps the pre-rebase tip on a ref
// (sometimes) or leaves it unreachable: both happen in real repositories.
func (b *builder) rebase(l, child *line) {
	b.dag.Rebases++
	if b.rng.IntN(2) == 0 {
		b.setRef(plumbing.ReferenceName(fmt.Sprintf("refs/heads/pre-rebase/%d", b.n)), child.tip)
	}
	changed := make([]string, 0, len(child.changed))
	for p := range child.changed {
		changed = append(changed, p)
	}
	sort.Strings(changed)
	// Replay in two or three steps, as a rebase of several commits would.
	for len(changed) > 0 {
		k := min(len(changed), 1+b.rng.IntN(3))
		for _, p := range changed[:k] {
			if c, ok := child.files[p]; ok {
				l.files[p] = c
			} else {
				delete(l.files, p)
			}
			l.changed[p] = true
		}
		b.n++
		l.tip = b.writeCommit(fmt.Sprintf("%s (rebased): %s", child.name, strings.Join(changed[:k], ", ")), l.files, []plumbing.Hash{l.tip})
		changed = changed[k:]
	}
}

func (b *builder) writeCommit(msg string, files map[string]string, parents []plumbing.Hash) plumbing.Hash {
	b.dag.Commits++
	sig := object.Signature{Name: "Gen", Email: "gen@example.com", When: b.tick()}
	c := &object.Commit{Author: sig, Committer: sig, Message: msg + "\n", TreeHash: b.writeTree(files, ""), ParentHashes: parents}
	return b.store(c)
}

// writeTree writes the directory dir ("" for the root) of files.
func (b *builder) writeTree(files map[string]string, dir string) plumbing.Hash {
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	blobs := map[string]string{}
	subdirs := map[string]bool{}
	for p, content := range files {
		rest, ok := strings.CutPrefix(p, prefix)
		if !ok {
			continue
		}
		if name, _, nested := strings.Cut(rest, "/"); nested {
			subdirs[name] = true
		} else {
			blobs[rest] = content
		}
	}
	var entries []object.TreeEntry
	for name, content := range blobs {
		entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Regular, Hash: b.writeBlob(content)})
	}
	for name := range subdirs {
		entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: b.writeTree(files, prefix+name)})
	}
	// Git's order: by name, with directories compared as "name/".
	key := func(e object.TreeEntry) string {
		if e.Mode == filemode.Dir {
			return e.Name + "/"
		}
		return e.Name
	}
	sort.Slice(entries, func(i, j int) bool { return key(entries[i]) < key(entries[j]) })
	return b.store(&object.Tree{Entries: entries})
}

func (b *builder) writeBlob(content string) plumbing.Hash {
	obj := b.st.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	w, err := obj.Writer()
	if err != nil {
		b.t.Fatal(err)
	}
	_, _ = w.Write([]byte(content))
	_ = w.Close()
	h, err := b.st.SetEncodedObject(obj)
	if err != nil {
		b.t.Fatal(err)
	}
	return h
}

func (b *builder) store(o interface{ Encode(plumbing.EncodedObject) error }) plumbing.Hash {
	obj := b.st.NewEncodedObject()
	if err := o.Encode(obj); err != nil {
		b.t.Fatal(err)
	}
	h, err := b.st.SetEncodedObject(obj)
	if err != nil {
		b.t.Fatal(err)
	}
	return h
}

func (b *builder) setRef(name plumbing.ReferenceName, h plumbing.Hash) {
	if err := b.st.SetReference(plumbing.NewHashReference(name, h)); err != nil {
		b.t.Fatal(err)
	}
}

func clone(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	maps.Copy(out, m)
	return out
}
