package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/indrora/superfund/internal/store"
)

// lastChanges doesn't cache a walk that stopped because a parent couldn't
// be read: the answer is incomplete, and caching it would keep it so for
// that commit and directory forever.
func TestLastChangesNotCachedOnReadError(t *testing.T) {
	st, err := store.Open("", log.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := &Server{opts: Options{Store: st}, log: log.New(io.Discard)}

	r, err := git.Init(memory.NewStorage(), nil)
	if err != nil {
		t.Fatal(err)
	}
	encode := func(o interface {
		Encode(plumbing.EncodedObject) error
	}) plumbing.Hash {
		eo := r.Storer.NewEncodedObject()
		if err := o.Encode(eo); err != nil {
			t.Fatal(err)
		}
		h, err := r.Storer.SetEncodedObject(eo)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	blob := r.Storer.NewEncodedObject()
	blob.SetType(plumbing.BlobObject)
	blobHash, err := r.Storer.SetEncodedObject(blob)
	if err != nil {
		t.Fatal(err)
	}
	tree := encode(&object.Tree{Entries: []object.TreeEntry{{Name: "a", Mode: filemode.Regular, Hash: blobHash}}})
	sig := object.Signature{Name: "a", Email: "a@example.com", When: time.Unix(1, 0)}
	// The parent named here doesn't exist: reading it fails.
	missing := plumbing.NewHash("1111111111111111111111111111111111111111")
	h := encode(&object.Commit{Author: sig, Committer: sig, Message: "m", TreeHash: tree, ParentHashes: []plumbing.Hash{missing}})
	c, err := r.CommitObject(h)
	if err != nil {
		t.Fatal(err)
	}

	if _, pending := s.lastChanges(context.Background(), r, "demo", c, "", []string{"a"}); pending {
		t.Error("a walk that can't go on was reported as pending")
	}
	var cached lastChangeSet
	if err := st.Get(store.KeyLastChange("demo", h.String(), ""), &cached); err == nil {
		t.Errorf("incomplete walk was cached: %v", cached)
	}
}

// Path history for a client that has gone away isn't a server error.
func TestPathHistoryClientGone(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/repo/demo/commits/main.go", nil)
	rec := httptest.NewRecorder()
	f.srv.Config.Handler.ServeHTTP(rec, req)
	if rec.Code == http.StatusInternalServerError {
		t.Errorf("cancelled request answered 500: %.200q", rec.Body.String())
	}
}
