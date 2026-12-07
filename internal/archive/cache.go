package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"charm.land/log/v2"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/names"
	"golang.org/x/sync/singleflight"
)

// Cache keeps built archives on disk under dir/<repo>/<file>, up to a total
// size budget, evicting the least recently used (by mtime, which is bumped on
// every hit; atime is too often disabled to rely on).
//
// The first request for an archive streams it to its client while teeing it
// to a temp file, which is renamed into place only if the whole thing was
// written. Concurrent requests for the same archive wait for that one build
// (singleflight) and then serve the cached file; if the build failed (say
// the first client hung up), they build it themselves without caching.
type Cache struct {
	dir string
	tmp string
	max func() int64
	log *log.Logger

	sf      singleflight.Group
	evictMu sync.Mutex
}

// NewCache makes a cache rooted at dir, using tmp for partial files (which
// must be on the same filesystem so rename works). max is called on every
// eviction so config reloads apply; max <= 0 disables caching.
func NewCache(dir, tmp string, max func() int64, logger *log.Logger) (*Cache, error) {
	if dir == "" || tmp == "" || max == nil {
		return nil, errors.New("archive: cache needs dir, tmp and max")
	}
	if logger == nil {
		logger = log.Default()
	}
	for _, d := range []string{dir, tmp} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, fmt.Errorf("archive: %w", err)
		}
	}
	return &Cache{dir: dir, tmp: tmp, max: max, log: logger}, nil
}

// Dir is the cache's root.
func (c *Cache) Dir() string { return c.dir }

// path maps a key to its file. Repos are canonical repo names, and files
// are "<lowercase hex>.<ext>", which fit the same rules: no separators, no
// "..", no device names, so neither can step outside the cache.
func (c *Cache) path(repo, file string) (string, error) {
	if names.Validate(repo) != nil || names.Validate(file) != nil {
		return "", fmt.Errorf("archive: bad cache key %q/%q", repo, file)
	}
	return filepath.Join(c.dir, repo, file), nil
}

// DropRepo removes everything cached for a repo.
func (c *Cache) DropRepo(repo string) error {
	if err := names.Validate(repo); err != nil {
		return fmt.Errorf("archive: %w", err)
	}
	return os.RemoveAll(filepath.Join(c.dir, repo))
}

// Flush removes every cached archive, keeping the root itself.
func (c *Cache) Flush() error {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		errs = append(errs, os.RemoveAll(filepath.Join(c.dir, e.Name())))
	}
	return errors.Join(errs...)
}

// Listen drops a repo's archives when it is deleted (by functl or by a push
// removing its last branch) or renamed, and on `functl cache flush`, until
// the subscription closes or ctx ends. Keys are content-addressed (commit or
// ref-state hash), so a stale file is never wrong for a new repo of the same
// name; without this, though, it is only reclaimed by eviction, and flush
// did nothing.
func (c *Cache) Listen(ctx context.Context, sub *events.Subscription) {
	if sub == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.Missed:
			c.handleMissed(sub.TakeMissed())
		case ev, ok := <-sub.C:
			if !ok {
				return
			}
			c.handle(ev)
		}
	}
}

// handleMissed makes up for events the bus dropped while Listen was behind.
// Missed events carry no payload, so a rename's old name is unknown: then,
// as for a missed flush, everything goes. It is only a cache.
func (c *Cache) handleMissed(missed []events.Event) {
	for _, ev := range missed {
		switch ev.Type {
		case events.TypeRepoRename, events.TypeAdminCacheFlush:
			c.handle(events.Event{Type: events.TypeAdminCacheFlush})
			return
		}
	}
	for _, ev := range missed {
		c.handle(ev) // deletes: Repo is all they need
	}
}

func (c *Cache) handle(ev events.Event) {
	var err error
	switch ev.Type {
	case events.TypeRepoDelete:
		err = c.DropRepo(ev.Repo)
	case events.TypeRepoRename:
		var d events.ChangeData
		if err = ev.Decode(&d); err == nil {
			err = c.DropRepo(d.Before)
		}
	case events.TypeAdminCacheFlush:
		if ev.Repo == "" {
			err = c.Flush()
		} else {
			err = c.DropRepo(ev.Repo)
		}
	default:
		return
	}
	// On Windows a file being served can't be removed; eviction gets it later.
	if err != nil {
		c.log.Warn("archive cache: drop", "event", ev.Type, "repo", ev.Repo, "err", err)
	}
}

// cachedFile is one file in the cache.
type cachedFile struct {
	path string
	size int64
	used time.Time // mtime, bumped on every hit
}

// files lists the cached files and their total size. Unreadable entries
// (say, removed mid-walk) are skipped so eviction still sees the rest.
func (c *Cache) files() (files []cachedFile, total int64) {
	_ = filepath.WalkDir(c.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			files = append(files, cachedFile{p, info.Size(), info.ModTime()})
			total += info.Size()
		}
		return nil
	})
	return files, total
}

// Size is the total size and number of cached files.
func (c *Cache) Size() (int64, int) {
	files, total := c.files()
	return total, len(files)
}

// Serve writes the archive identified by repo/file to w, from the cache if
// present, otherwise by calling build (and caching the result). size, when
// non-nil, is called with the length before any bytes are written if it is
// known (cache hits), so HTTP can send Content-Length.
func (c *Cache) Serve(ctx context.Context, repo, file string, w io.Writer, size func(int64), build func(io.Writer) error) error {
	p, err := c.path(repo, file)
	if err != nil {
		return err
	}
	if c.max() <= 0 {
		return build(w)
	}
	if ok, err := c.serveFile(p, w, size); ok || err != nil {
		return err
	}

	leader := false
	_, err, _ = c.sf.Do(p, func() (any, error) {
		leader = true
		return nil, c.buildTee(ctx, p, w, build)
	})
	if leader {
		return err
	}
	if err == nil {
		if ok, err := c.serveFile(p, w, size); ok || err != nil {
			return err
		}
	}
	// The shared build failed or its file is already gone: build our own.
	return build(w)
}

// serveFile copies a cached file to w. ok is false on a miss.
func (c *Cache) serveFile(p string, w io.Writer, size func(int64)) (ok bool, err error) {
	f, err := os.Open(p)
	if err != nil {
		return false, nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, nil
	}
	now := time.Now()
	_ = os.Chtimes(p, now, now) // LRU marker
	if size != nil {
		size(info.Size())
	}
	_, err = io.Copy(w, f)
	return true, err
}

// buildTee builds into w and a temp file at once, keeping the file only if
// the build finished.
func (c *Cache) buildTee(ctx context.Context, p string, w io.Writer, build func(io.Writer) error) error {
	tmp, err := os.CreateTemp(c.tmp, "archive-*")
	if err != nil {
		c.log.Warn("archive cache: temp file", "err", err)
		return build(w)
	}
	tmpName := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	// File first: a failed client write then stops the build, and the
	// partial file is discarded.
	if err := build(io.MultiWriter(tmp, w)); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return nil // the client got everything; just don't cache
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return nil
	}
	if err := os.Rename(tmpName, p); err != nil {
		c.log.Warn("archive cache: rename", "err", err)
		return nil
	}
	keep = true
	go c.evict(false)
	return nil
}

// evict deletes least recently used files until the cache is under budget.
// Builds don't wait: if an eviction is already running, it will do.
func (c *Cache) evict(wait bool) {
	if wait {
		c.evictMu.Lock()
	} else if !c.evictMu.TryLock() {
		return
	}
	defer c.evictMu.Unlock()
	files, total := c.files()
	budget := c.max()
	if total <= budget {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].used.Before(files[j].used) })
	for _, f := range files {
		if total <= budget {
			break
		}
		// On Windows a file being served can't be removed; skip it.
		if err := os.Remove(f.path); err == nil {
			total -= f.size
			c.log.Debug("archive cache: evicted", "file", f.path)
		}
	}
}
