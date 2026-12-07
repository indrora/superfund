package repo

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// Quarantine is a scratch object store for one incoming push (§7.2). The
// pack is written and checked there and moved into the repository only if
// every check passed, so a rejected push never adds objects: the server's
// repositories only ever hold objects whose links are complete
// (gitutil.CheckIncoming relies on that).
//
// It lives under the data root's tmp/, on the same filesystem as the repos
// so the final move is a rename, and tmp/ is wiped at startup, so a crash
// can't leave one behind for long.
type Quarantine struct {
	dir string
	// Storer receives the pack. Read-through to the repository isn't needed:
	// clients are asked for self-contained packs (no-thin).
	Storer *filesystem.Storage
}

// NewQuarantine makes an empty quarantine. Close it when done.
func (m *Manager) NewQuarantine() (*Quarantine, error) {
	dir, err := os.MkdirTemp(m.tmpDir, "push-")
	if err != nil {
		return nil, fmt.Errorf("repo: quarantine: %w", err)
	}
	return &Quarantine{dir: dir, Storer: filesystem.NewStorage(osfs.New(dir), cache.NewObjectLRUDefault())}, nil
}

// MoveInto moves the quarantined objects into repo name's object store.
// Index files go before their packs, since readers find packs by their
// .pack file and then open the index. Object files are named by their
// content, so a concurrent push moving the same pack in finds it already
// there.
//
// The caller must hold Lock(name), and should have checked (Meta.SameRepo)
// that the repository it checked the objects against is still the one under
// that name. MoveInto itself refuses with ErrNotFound if the repository is
// gone: creating its directory here would leave a repo without metadata
// holding objects whose history went to the trash with the old one.
func (q *Quarantine) MoveInto(m *Manager, name string) error {
	if q == nil || q.Storer == nil {
		return errors.New("repo: quarantine closed")
	}
	if m == nil {
		return errors.New("repo: quarantine: nil manager")
	}
	dst := filepath.Join(m.Path(name), "objects")
	if !m.Exists(name) {
		return fmt.Errorf("repo: quarantine: %w: %s", ErrNotFound, name)
	}
	if fi, err := os.Stat(dst); err != nil || !fi.IsDir() {
		return fmt.Errorf("repo: quarantine: %w: %s (no object store)", ErrNotFound, name)
	}
	// Windows can't rename files that are still open.
	if err := q.Storer.Close(); err != nil {
		return fmt.Errorf("repo: quarantine: %w", err)
	}
	q.Storer = nil
	src := filepath.Join(q.dir, "objects")
	var moves [][2]string
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if strings.HasSuffix(p, ".tmp") || strings.Contains(filepath.Base(p), "tmp_") {
			return nil // a writer's leftovers, not objects
		}
		moves = append(moves, [2]string{p, filepath.Join(dst, rel)})
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil // nothing was written
	}
	if err != nil {
		return fmt.Errorf("repo: quarantine: %w", err)
	}
	rank := func(p string) int {
		switch filepath.Ext(p) {
		case ".pack":
			return 2
		case ".idx":
			return 0
		}
		return 1
	}
	sort.SliceStable(moves, func(i, j int) bool { return rank(moves[i][0]) < rank(moves[j][0]) })
	for _, mv := range moves {
		// Only subdirectories of the existing objects/ (pack/, the loose
		// objects' fan-out) are made here; objects/ itself was checked above.
		if err := os.MkdirAll(filepath.Dir(mv[1]), 0o755); err != nil {
			return fmt.Errorf("repo: quarantine: %w", err)
		}
		if _, err := os.Stat(mv[1]); err == nil {
			continue // already there: object files are named by content
		}
		if err := os.Rename(mv[0], mv[1]); err != nil {
			return fmt.Errorf("repo: quarantine: %w", err)
		}
	}
	return nil
}

// Close removes the quarantine and whatever is left in it.
func (q *Quarantine) Close() error {
	if q == nil {
		return nil
	}
	if q.Storer != nil {
		_ = q.Storer.Close()
		q.Storer = nil
	}
	return os.RemoveAll(q.dir)
}
