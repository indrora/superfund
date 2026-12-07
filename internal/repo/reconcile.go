package repo

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/indrora/superfund/internal/names"
	"github.com/indrora/superfund/internal/store"
)

// ReconcileReport says what Reconcile changed or noticed.
type ReconcileReport struct {
	Adopted        []string // dirs on disk with no metadata, now registered
	CreatedMirrors []string // configured mirrors that had no repo yet
	DroppedMeta    []string // metadata whose directory was gone
	Skipped        []string // dirs whose names aren't valid repo names
	OrphanMirrors  []string // repos marked mirror that config no longer lists
}

// Reconcile makes the database agree with repos/ on disk and with the
// configured mirror names. It runs once at startup, before any server
// listens.
//
// It fails (and the server should not start) if a configured mirror name is
// already used by a normal repo: silently making a pushable repo read-only, or
// pulling an upstream over someone's pushes, would both be surprises
// (DESIGN.md §4 validation).
func (m *Manager) Reconcile(mirrors []string) (ReconcileReport, error) {
	var rep ReconcileReport
	isMirror := make(map[string]bool, len(mirrors))
	for _, n := range mirrors {
		isMirror[n] = true
	}

	// 1. Directories without metadata are adopted, e.g. a bare repo copied
	//    into repos/ by hand.
	ents, err := os.ReadDir(m.reposDir)
	if err != nil {
		return rep, fmt.Errorf("repo: reconcile: %w", err)
	}
	onDisk := map[string]bool{}
	for _, e := range ents {
		if !e.IsDir() || !strings.HasSuffix(e.Name(), ".git") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".git")
		if err := names.Validate(name); err != nil {
			m.log.Warn("ignoring directory with an invalid repo name", "dir", e.Name(), "err", err)
			rep.Skipped = append(rep.Skipped, e.Name())
			continue
		}
		onDisk[name] = true
		if m.Exists(name) {
			continue
		}
		meta := Meta{Name: name, Visibility: Public, Mirror: isMirror[name], Created: m.now().UTC(), Instance: newInstance()}
		if err := m.st.Put(store.KeyRepoMeta(name), meta, 0); err != nil {
			return rep, err
		}
		m.log.Info("adopted repository found on disk", "repo", name, "mirror", meta.Mirror)
		rep.Adopted = append(rep.Adopted, name)
	}

	// 2. Metadata without a directory is dropped.
	all, err := m.List()
	if err != nil {
		return rep, err
	}
	for _, meta := range all {
		if onDisk[meta.Name] {
			continue
		}
		m.log.Warn("repository directory is missing; forgetting it", "repo", meta.Name, "path", m.Path(meta.Name))
		if err := m.st.Delete(store.KeyRepoMeta(meta.Name)); err != nil {
			return rep, err
		}
		rep.DroppedMeta = append(rep.DroppedMeta, meta.Name)
	}

	// 3. Configured mirrors: create missing ones, refuse name clashes.
	var clashes []error
	for _, name := range mirrors {
		meta, err := m.Get(name)
		switch {
		case errors.Is(err, ErrNotFound):
			if _, err := m.Create(name, CreateOptions{Mirror: true}); err != nil {
				return rep, err
			}
			rep.CreatedMirrors = append(rep.CreatedMirrors, name)
		case err != nil:
			return rep, err
		case !meta.Mirror:
			clashes = append(clashes, fmt.Errorf("mirror %q: a normal repository already has that name (rename one of them)", name))
		}
	}
	if len(clashes) > 0 {
		return rep, errors.Join(clashes...)
	}

	// 4. Mirrors no longer in config stay read-only until an admin runs
	//    `functl mirror convert`; quietly making them pushable would be a
	//    surprise.
	all, err = m.List()
	if err != nil {
		return rep, err
	}
	for _, meta := range all {
		if meta.Mirror && !isMirror[meta.Name] {
			m.log.Warn("repository is marked as a mirror but no longer configured; it stays read-only until `functl mirror convert`", "repo", meta.Name)
			rep.OrphanMirrors = append(rep.OrphanMirrors, meta.Name)
		}
	}
	return rep, nil
}
