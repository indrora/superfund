package gitutil

import (
	"fmt"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5"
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
// Refs are still read live, but objects written after the open by anybody
// else are not seen, so use it for one request or job, never for something
// long-lived, and never to write. close releases the pack files and must be
// called.
func OpenSnapshot(dir string) (r *git.Repository, close func() error, err error) {
	st := filesystem.NewStorageWithOptions(osfs.New(dir), cache.NewObjectLRUDefault(),
		filesystem.Options{ExclusiveAccess: true, KeepDescriptors: true})
	r, err = git.Open(st, nil)
	if err != nil {
		_ = st.Close()
		return nil, nil, fmt.Errorf("open %s: %w", dir, err)
	}
	return r, st.Close, nil
}
