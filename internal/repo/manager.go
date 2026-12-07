// Package repo manages the repositories under repos.root: naming, creation,
// metadata, HEAD, soft deletion and startup reconciliation (DESIGN.md §5).
//
// Every operation that creates, moves or removes a repo directory holds the
// per-name lock, so a push auto-creating "x" can't race a functl delete of
// "x". Callers that need to do more under the same lock (the push path) use
// Lock directly.
package repo

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/indrora/superfund/internal/gitutil"
	"github.com/indrora/superfund/internal/kmutex"
	"github.com/indrora/superfund/internal/names"
	"github.com/indrora/superfund/internal/store"
)

var (
	// ErrNotFound means no live repo has that name.
	ErrNotFound = errors.New("repository not found")
	// ErrExists means a repo with that name already exists.
	ErrExists = errors.New("repository already exists")
)

// Manager owns repos.root.
type Manager struct {
	root     string
	reposDir string
	trashDir string
	tmpDir   string

	st    *store.Store
	log   *log.Logger
	locks kmutex.KMutex
	now   func() time.Time

	// Moving a repo directory (renameDir): rename and busy are os.Rename and
	// renameBusy, swapped in tests; drain marks repos whose readers it waits
	// for, at most busyWait.
	drain    draining
	rename   func(src, dst string) error
	busy     func(error) bool
	busyWait time.Duration
}

// NewManager prepares root (creating repos/, trash/ and an empty tmp/) and
// returns a manager for it.
func NewManager(root string, st *store.Store, logger *log.Logger) (*Manager, error) {
	if root == "" {
		return nil, errors.New("repo: empty root")
	}
	if st == nil {
		return nil, errors.New("repo: nil store")
	}
	if logger == nil {
		logger = log.Default()
	}
	m := &Manager{
		root:     root,
		reposDir: filepath.Join(root, "repos"),
		trashDir: filepath.Join(root, "trash"),
		tmpDir:   filepath.Join(root, "tmp"),
		st:       st,
		log:      logger,
		now:      time.Now,
		rename:   os.Rename,
		busy:     renameBusy,
		busyWait: DefaultBusyWait,
	}
	for _, d := range []string{m.reposDir, m.trashDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("repo: %w", err)
		}
	}
	// tmp/ only ever holds hook checkouts and partial archives from a
	// previous run; none of it is worth keeping (§5).
	if err := os.RemoveAll(m.tmpDir); err != nil {
		return nil, fmt.Errorf("repo: clear tmp: %w", err)
	}
	if err := os.MkdirAll(m.tmpDir, 0o755); err != nil {
		return nil, fmt.Errorf("repo: %w", err)
	}
	return m, nil
}

// Root returns repos.root.
func (m *Manager) Root() string { return m.root }

// TmpDir returns root/tmp.
func (m *Manager) TmpDir() string { return m.tmpDir }

// Path returns the on-disk path of a repo. name must already be canonical.
func (m *Manager) Path(name string) string {
	return filepath.Join(m.reposDir, name+".git")
}

// Lock takes the per-name lock for name and returns its unlock function.
func (m *Manager) Lock(name string) func() { return m.locks.Lock(name) }

// lockPair locks two names in a fixed order so concurrent renames can't
// deadlock.
func (m *Manager) lockPair(a, b string) func() {
	if a == b {
		return m.Lock(a)
	}
	if b < a {
		a, b = b, a
	}
	ua := m.Lock(a)
	ub := m.Lock(b)
	return func() { ub(); ua() }
}

// Get returns a repo's metadata, or ErrNotFound.
func (m *Manager) Get(name string) (Meta, error) {
	var meta Meta
	err := m.st.Get(store.KeyRepoMeta(name), &meta)
	if errors.Is(err, store.ErrNotFound) {
		return Meta{}, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	return meta, err
}

// Exists reports whether a live repo named name exists.
func (m *Manager) Exists(name string) bool {
	_, err := m.Get(name)
	return err == nil
}

// List returns every live repo's metadata, sorted by name.
func (m *Manager) List() ([]Meta, error) {
	var out []Meta
	err := m.st.Scan(store.PrefixRepoMeta, store.ScanOptions{}, func(_, val []byte) error {
		var meta Meta
		if err := json.Unmarshal(val, &meta); err != nil {
			return err
		}
		out = append(out, meta)
		return nil
	})
	return out, err
}

// Open opens a live repo with go-git.
func (m *Manager) Open(name string) (*git.Repository, error) {
	if !m.Exists(name) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	r, err := git.PlainOpen(m.Path(name))
	if err != nil {
		return nil, fmt.Errorf("repo %s: %w", name, err)
	}
	return r, nil
}

// OpenRead opens a live repo for one read-only job (a web request, an index
// build) with gitutil.OpenSnapshot: much faster for walking history, but it
// doesn't see objects written after the open, and close must be called.
// Writers (pushes, mirror syncs) use Open.
//
// While a delete, rename or removal of the repo waits for its readers to
// close (Windows, see renameDir), OpenRead fails with ErrInUse instead of
// opening more files that would keep it waiting.
func (m *Manager) OpenRead(name string) (r *git.Repository, close func() error, err error) {
	if !m.Exists(name) {
		return nil, nil, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	if m.drain.active(name) {
		return nil, nil, fmt.Errorf("%w: %s", ErrInUse, name)
	}
	r, close, err = gitutil.OpenSnapshot(m.Path(name))
	if err != nil {
		return nil, nil, fmt.Errorf("repo %s: %w", name, err)
	}
	return r, close, nil
}

// CreateOptions are the initial settings for a new repo.
type CreateOptions struct {
	Description string
	Visibility  Visibility // default Public
	Mirror      bool
}

// Create makes a new bare repo with HEAD pointing at refs/heads/main (the
// push path moves HEAD to the first pushed branch, §7.2 step 6).
func (m *Manager) Create(name string, opts CreateOptions) (Meta, error) {
	unlock := m.Lock(name)
	defer unlock()
	return m.CreateLocked(name, opts)
}

// CreateLocked is Create for callers already holding Lock(name).
func (m *Manager) CreateLocked(name string, opts CreateOptions) (Meta, error) {
	if err := names.Validate(name); err != nil {
		return Meta{}, err
	}
	if m.Exists(name) {
		return Meta{}, fmt.Errorf("%w: %s", ErrExists, name)
	}
	vis := opts.Visibility
	if vis == "" {
		vis = Public
	}
	if _, err := ParseVisibility(string(vis)); err != nil {
		return Meta{}, err
	}
	if err := ValidateDescription(opts.Description); err != nil {
		return Meta{}, err
	}
	path := m.Path(name)
	if _, err := os.Stat(path); err == nil {
		// A directory without metadata: Reconcile adopts these at startup,
		// so seeing one here means something odd happened. Don't clobber it.
		return Meta{}, fmt.Errorf("%w: %s (directory exists without metadata)", ErrExists, name)
	}
	_, err := git.PlainInitWithOptions(path, &git.PlainInitOptions{
		Bare:        true,
		InitOptions: git.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName("main")},
	})
	if err != nil {
		_ = os.RemoveAll(path)
		return Meta{}, fmt.Errorf("repo %s: init: %w", name, err)
	}
	meta := Meta{
		Name:        name,
		Description: opts.Description,
		Visibility:  vis,
		Mirror:      opts.Mirror,
		Created:     m.now().UTC(),
		Instance:    newInstance(),
	}
	if err := m.st.Put(store.KeyRepoMeta(name), meta, 0); err != nil {
		_ = os.RemoveAll(path)
		return Meta{}, fmt.Errorf("repo %s: save meta: %w", name, err)
	}
	return meta, nil
}

// Update applies fn to a repo's metadata in one transaction and returns the
// result. fn must not change Name.
func (m *Manager) Update(name string, fn func(*Meta) error) (Meta, error) {
	var meta Meta
	err := m.st.Update(func(t *store.Txn) error {
		meta = Meta{}
		if err := t.Get(store.KeyRepoMeta(name), &meta); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("%w: %s", ErrNotFound, name)
			}
			return err
		}
		oldDesc := meta.Description
		if err := fn(&meta); err != nil {
			return err
		}
		if meta.Name != name {
			return errors.New("repo: Update must not change Name (use Rename)")
		}
		if _, err := ParseVisibility(string(meta.Visibility)); err != nil {
			return err
		}
		// Only a changed description is checked, so a bad one stored before
		// validation existed doesn't block unrelated updates (lock, hooks).
		if meta.Description != oldDesc {
			if err := ValidateDescription(meta.Description); err != nil {
				return err
			}
		}
		return t.Put(store.KeyRepoMeta(name), meta, 0)
	})
	return meta, err
}

// SetHEAD points HEAD at refs/heads/<branch>. The branch doesn't have to
// exist yet (an unborn HEAD is valid git).
func (m *Manager) SetHEAD(name, branch string) error {
	ref := plumbing.NewBranchReferenceName(strings.TrimPrefix(branch, "refs/heads/"))
	if err := ref.Validate(); err != nil {
		return fmt.Errorf("repo %s: bad branch %q: %w", name, branch, err)
	}
	r, err := m.Open(name)
	if err != nil {
		return err
	}
	return r.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, ref))
}

// HEAD returns the ref HEAD points at (it may be unborn).
func (m *Manager) HEAD(name string) (plumbing.ReferenceName, error) {
	r, err := m.Open(name)
	if err != nil {
		return "", err
	}
	target := gitutil.HeadTarget(r.Storer)
	if target == "" {
		return "", fmt.Errorf("repo %s: HEAD is missing or detached", name)
	}
	return target, nil
}

// BumpRefGen increments the repo's ref generation, invalidating every
// ref-dependent cache entry (§5.2). Call it after any ref change.
func (m *Manager) BumpRefGen(name string) (uint64, error) {
	return m.st.Incr(store.KeyRefGen(name))
}

// RefGen returns the repo's current ref generation.
func (m *Manager) RefGen(name string) (uint64, error) {
	return m.st.Counter(store.KeyRefGen(name))
}

// Rename moves a repo to a new name. Its event log stays under the old name
// for now; functl records the rename as an event in both logs.
func (m *Manager) Rename(oldName, newName string) (Meta, error) {
	if err := names.Validate(newName); err != nil {
		return Meta{}, err
	}
	unlock := m.lockPair(oldName, newName)
	defer unlock()

	meta, err := m.Get(oldName)
	if err != nil {
		return Meta{}, err
	}
	if m.Exists(newName) {
		return Meta{}, fmt.Errorf("%w: %s", ErrExists, newName)
	}
	if _, err := os.Stat(m.Path(newName)); err == nil {
		return Meta{}, fmt.Errorf("%w: %s (directory exists without metadata)", ErrExists, newName)
	}
	meta.Name = newName
	err = m.move("rename "+oldName+" → "+newName, oldName, m.Path(oldName), m.Path(newName),
		store.KeyRepoMeta(newName), meta, store.KeyRepoMeta(oldName))
	if err != nil {
		return Meta{}, err
	}
	m.dropCache(oldName)
	_, _ = m.BumpRefGen(newName)
	return meta, nil
}

// Delete soft-deletes a repo into trash/ (§15). The name is free again
// immediately.
func (m *Manager) Delete(name, by string) (TrashEntry, error) {
	unlock := m.Lock(name)
	defer unlock()
	return m.DeleteLocked(name, by)
}

// DeleteLocked is Delete for a caller that already holds Lock(name) (a push
// deleting the last branch).
func (m *Manager) DeleteLocked(name, by string) (TrashEntry, error) {
	meta, err := m.Get(name)
	if err != nil {
		return TrashEntry{}, err
	}
	now := m.now().UTC()
	id := m.trashID(name, now)
	entry := TrashEntry{ID: id, Name: name, DeletedAt: now, By: by, Meta: meta}

	err = m.move("move "+name+" to trash", name, m.Path(name), m.trashPath(id),
		store.KeyTrash(id), entry, store.KeyRepoMeta(name))
	if err != nil {
		return TrashEntry{}, err
	}
	m.dropCache(name)
	// Bump rather than reset refgen, so a new repo with this name can never
	// hit cache entries written for the old one.
	_, _ = m.BumpRefGen(name)
	return entry, nil
}

// move renames a repo directory from src to dst, then records that in one
// transaction: val is stored at newKey and oldKey is deleted. If the
// transaction fails, the directory is moved back so disk and DB agree; if
// even that fails, the next start's reconciliation sorts it out. op names the
// move in errors and logs; readers of repo name ("" for none) may hold src
// open (renameDir). The caller holds the locks for both names.
func (m *Manager) move(op, name, src, dst string, newKey []byte, val any, oldKey []byte) error {
	if err := m.renameDir(name, src, dst); err != nil {
		return fmt.Errorf("repo: %s: %w", op, err)
	}
	err := m.st.Update(func(t *store.Txn) error {
		if err := t.Put(newKey, val, 0); err != nil {
			return err
		}
		return t.Delete(oldKey)
	})
	if err != nil {
		if rerr := m.rename(dst, src); rerr != nil {
			m.log.Error("repo move rollback failed; restart to reconcile", "op", op, "err", rerr)
		}
		return err
	}
	return nil
}

func (m *Manager) trashPath(id string) string { return filepath.Join(m.trashDir, id+".git") }

// trashID picks "<name>-<unix>" and adds "-N" if that is already taken
// (two deletes of the same name within one second).
func (m *Manager) trashID(name string, t time.Time) string {
	base := name + "-" + strconv.FormatInt(t.Unix(), 10)
	id := base
	for i := 2; ; i++ {
		if _, err := os.Stat(m.trashPath(id)); errors.Is(err, os.ErrNotExist) {
			return id
		}
		id = base + "-" + strconv.Itoa(i)
	}
}

// Trash lists soft-deleted repos, oldest first.
func (m *Manager) Trash() ([]TrashEntry, error) {
	var out []TrashEntry
	err := m.st.Scan(store.PrefixTrash, store.ScanOptions{}, func(_, val []byte) error {
		var e TrashEntry
		if err := json.Unmarshal(val, &e); err != nil {
			return err
		}
		out = append(out, e)
		return nil
	})
	slices.SortFunc(out, func(a, b TrashEntry) int { return a.DeletedAt.Compare(b.DeletedAt) })
	return out, err
}

func (m *Manager) getTrash(id string) (TrashEntry, error) {
	var e TrashEntry
	err := m.st.Get(store.KeyTrash(id), &e)
	if errors.Is(err, store.ErrNotFound) {
		return e, fmt.Errorf("%w: trash entry %s", ErrNotFound, id)
	}
	return e, err
}

// Restore brings a trashed repo back, under newName if given (the original
// name may have been reused since).
func (m *Manager) Restore(id, newName string) (Meta, error) {
	e, err := m.getTrash(id)
	if err != nil {
		return Meta{}, err
	}
	name := e.Name
	if newName != "" {
		if name, err = names.Normalize(newName); err != nil {
			return Meta{}, err
		}
	}
	unlock := m.Lock(name)
	defer unlock()

	if m.Exists(name) {
		return Meta{}, fmt.Errorf("%w: %s (restore under another name)", ErrExists, name)
	}
	meta := e.Meta
	meta.Name = name
	err = m.move("restore "+id, "", m.trashPath(id), m.Path(name),
		store.KeyRepoMeta(name), meta, store.KeyTrash(id))
	if err != nil {
		return Meta{}, err
	}
	_, _ = m.BumpRefGen(name)
	return meta, nil
}

// Purge permanently deletes a trash entry. The repo's event log is left to
// expire by TTL: a new repo may already be using the same name.
func (m *Manager) Purge(id string) error {
	if _, err := m.getTrash(id); err != nil {
		return err
	}
	if err := os.RemoveAll(m.trashPath(id)); err != nil {
		return fmt.Errorf("repo: purge %s: %w", id, err)
	}
	return m.st.Delete(store.KeyTrash(id))
}

// PurgeExpired purges every trash entry older than retention and returns
// what it purged. A retention of 0 disables automatic purging.
func (m *Manager) PurgeExpired(retention time.Duration) ([]TrashEntry, error) {
	if retention <= 0 {
		return nil, nil
	}
	all, err := m.Trash()
	if err != nil {
		return nil, err
	}
	cutoff := m.now().Add(-retention)
	var purged []TrashEntry
	var errs []error
	for _, e := range all {
		if e.DeletedAt.After(cutoff) {
			continue
		}
		if err := m.Purge(e.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		purged = append(purged, e)
	}
	return purged, errors.Join(errs...)
}

// RemoveIfEmptyLocked permanently removes a repo that has no refs, for
// rolling back an auto-create whose first push failed. It does nothing (and
// returns false) if the repo has any ref, or if its refs can't be read: a
// read error must never pass for "empty". The caller must hold Lock(name).
func (m *Manager) RemoveIfEmptyLocked(name string) (bool, error) {
	r, err := m.Open(name)
	if err != nil {
		return false, err
	}
	iter, err := r.Storer.IterReferences()
	if err != nil {
		return false, err
	}
	hasRefs := false
	err = iter.ForEach(func(ref *plumbing.Reference) error {
		if ref.Name() != plumbing.HEAD {
			hasRefs = true
			return storer.ErrStop
		}
		return nil
	})
	if err != nil && !errors.Is(err, storer.ErrStop) {
		return false, fmt.Errorf("repo %s: list refs: %w", name, err)
	}
	if hasRefs {
		return false, nil
	}
	// Move the directory out of the way first: if that fails (on Windows a
	// reader still has files open past renameDir's wait), the repo is left
	// whole, metadata and all, rather than as a directory without metadata
	// that blocks the name.
	doomed := filepath.Join(m.tmpDir, "removed-"+name+"-"+strconv.FormatInt(m.now().UnixNano(), 36))
	if err := m.renameDir(name, m.Path(name), doomed); err != nil {
		return false, fmt.Errorf("repo %s: remove: %w", name, err)
	}
	if err := m.st.Delete(store.KeyRepoMeta(name)); err != nil {
		if rerr := m.rename(doomed, m.Path(name)); rerr != nil {
			m.log.Error("remove rollback failed", "repo", name, "err", rerr)
		}
		return false, err
	}
	if err := os.RemoveAll(doomed); err != nil {
		// Harmless: tmp/ is emptied at startup.
		m.log.Warn("could not delete removed repo; it goes at next startup", "repo", name, "err", err)
	}
	if _, err := m.BumpRefGen(name); err != nil {
		m.log.Warn("could not bump refgen", "repo", name, "err", err)
	}
	return true, nil
}

func (m *Manager) dropCache(name string) {
	if err := m.st.DropPrefix(store.PrefixRepoCache(name)...); err != nil {
		m.log.Warn("could not drop repo cache", "repo", name, "err", err)
	}
	// Built archives (§5: cache/archives/<name>/) are keyed by content, but
	// a deleted or renamed repo's shouldn't linger on disk.
	if err := os.RemoveAll(m.ArchiveDir(name)); err != nil {
		m.log.Warn("could not drop archive cache", "repo", name, "err", err)
	}
}

// ArchiveCacheDir is where built snapshots and bundles are kept.
func (m *Manager) ArchiveCacheDir() string { return filepath.Join(m.root, "cache", "archives") }

// ArchiveDir is one repo's directory in the archive cache.
func (m *Manager) ArchiveDir(name string) string { return filepath.Join(m.ArchiveCacheDir(), name) }
