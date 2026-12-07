package gitutil

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// OpenSnapshot opens the bare repository at dir for reading, tuned for
// walking a lot of history: the list of packs and loose objects is read once
// and pack files stay open (go-git's ExclusiveAccess and KeepDescriptors).
// Without that, go-git stats for a loose object and reopens the pack for
// every single object it reads, which on Windows makes a 70,000-commit walk
// take minutes instead of seconds.
//
// Refs are still read live, so a push landing mid-request can show a ref
// whose objects arrived after the pack list was read. Reading such an object
// (EncodedObject, which every commit, tree and blob read goes through) falls
// back to a fresh look at the object store, but only when it has actually
// changed since: a plain miss costs a directory listing, not a reload of
// every pack index. Use it for one request or job, never for something
// long-lived, and never to write. close releases the pack files and must be
// called.
func OpenSnapshot(dir string) (r *git.Repository, close func() error, err error) {
	fs := osfs.New(dir)
	st := &snapshot{
		Storage: filesystem.NewStorageWithOptions(fs, cache.NewObjectLRUDefault(),
			filesystem.Options{ExclusiveAccess: true, KeepDescriptors: true}),
		fs:    fs,
		packs: packNames(fs),
	}
	r, err = git.Open(st, nil)
	if err != nil {
		_ = st.Close()
		return nil, nil, fmt.Errorf("open %s: %w", dir, err)
	}
	return r, st.Close, nil
}

// snapshot is OpenSnapshot's storage: the frozen, fast view, plus a plain
// one (opened only once objects have landed since) for what the frozen view
// can't see.
type snapshot struct {
	*filesystem.Storage
	fs billy.Filesystem

	mu    sync.Mutex
	packs map[string]bool       // pack files known when fresh (or the snapshot) was made
	fresh *filesystem.Storage   // nil until needed
	old   []*filesystem.Storage // earlier fresh views; objects read through them may still be in use
}

// EncodedObject reads h from the snapshot or, if it isn't there and the
// object store has changed since, from a fresh view.
func (s *snapshot) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	obj, err := s.Storage.EncodedObject(t, h)
	if !errors.Is(err, plumbing.ErrObjectNotFound) {
		return obj, err
	}
	if f := s.refresh(h); f != nil {
		return f.EncodedObject(t, h)
	}
	return nil, err
}

// DeltaObject is EncodedObject for pack writers (storer.DeltaObjectStorer),
// with the same fallback.
func (s *snapshot) DeltaObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	obj, err := s.Storage.DeltaObject(t, h)
	if !errors.Is(err, plumbing.ErrObjectNotFound) {
		return obj, err
	}
	if f := s.refresh(h); f != nil {
		return f.DeltaObject(t, h)
	}
	return nil, err
}

// refresh returns a view that sees the object store as it is now, or nil if
// nothing that could hold h has appeared since the last view was made.
func (s *snapshot) refresh(h plumbing.Hash) *filesystem.Storage {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := packNames(s.fs)
	changed := false
	for p := range now {
		if !s.packs[p] {
			changed = true
			break
		}
	}
	if changed {
		// go-git reads the pack indexes of a storage once, so a new pack
		// needs a new storage. No ExclusiveAccess: loose objects are then
		// looked up live.
		if s.fresh != nil {
			s.old = append(s.old, s.fresh)
		}
		s.fresh = filesystem.NewStorage(s.fs, cache.NewObjectLRU(cache.MiByte))
		s.packs = now
		return s.fresh
	}
	if s.fresh != nil {
		// Already made: it holds the packs that landed earlier (the rest of
		// a new commit's objects are there too) and sees loose objects live.
		// Its indexes are loaded, so asking it is cheap.
		return s.fresh
	}
	hex := h.String()
	if _, err := s.fs.Stat(path.Join("objects", hex[:2], hex[2:])); err != nil {
		return nil // not loose either: a real miss
	}
	s.fresh = filesystem.NewStorage(s.fs, cache.NewObjectLRU(cache.MiByte))
	return s.fresh
}

// Close releases every view's files.
func (s *snapshot) Close() error {
	s.mu.Lock()
	views := append(s.old, s.fresh)
	s.old, s.fresh = nil, nil
	s.mu.Unlock()
	var errs []error
	for _, v := range views {
		if v != nil {
			errs = append(errs, v.Close())
		}
	}
	errs = append(errs, s.Storage.Close())
	return errors.Join(errs...)
}

// packNames lists the pack files in fs's object store (empty if it can't).
func packNames(fs billy.Filesystem) map[string]bool {
	out := map[string]bool{}
	ents, err := fs.ReadDir(path.Join("objects", "pack"))
	if err != nil {
		return out
	}
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".pack") {
			out[e.Name()] = true
		}
	}
	return out
}
