// Package mirror keeps mirror repositories in step with their upstreams
// without ever losing history (DESIGN.md §11): rewritten, moved and deleted
// refs are preserved under new names instead of being overwritten.
package mirror

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/plumbing/transport"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/gitproto"
	"github.com/indrora/superfund/internal/gitutil"
)

// Staging namespace for fetched refs (§11.2 step 3). Visible refs are never
// touched by the fetch itself.
const (
	incoming      = "refs/superfund/incoming/"
	incomingHeads = incoming + "heads/"
	incomingTags  = incoming + "tags/"
	// stampLayout is the UTC timestamp format in preservation and
	// timestamp ref names.
	stampLayout = "2006-01-02-15-04"
)

// State is a mirror's persistent state, at mirror/<name>/state.
type State struct {
	LastAttempt time.Time `json:"last_attempt,omitzero"`
	LastSuccess time.Time `json:"last_success,omitzero"`
	NextSync    time.Time `json:"next_sync,omitzero"`
	LastError   string    `json:"last_error,omitempty"`
	// Preserved holds the full names of refs sync created to keep history
	// (…-rewritten-…, …-deleted-…, …-moved-…, …-local-…) and timestamp
	// refs. They are not upstream refs: they never count as "deleted
	// upstream", and an upstream ref with the same name takes the name over.
	Preserved map[string]bool `json:"preserved,omitempty"`
}

// syncer runs one sync against an open repository.
type syncer struct {
	r     *git.Repository
	st    storer.Storer
	m     config.MirrorConfig
	state *State
	save  func(*State) error // may be nil
	now   time.Time
	res   events.MirrorSyncData
}

// Sync fetches the upstream into staging and applies it to the visible refs
// following §11.2. The caller holds the repo's lock and owns state, which
// Sync updates (Preserved). Sync calls save, if not nil, whenever Preserved
// changes, before the ref itself changes, so that a crash mid-sync can't
// leave a preserved ref that the saved state doesn't know about. auth may
// be nil.
func Sync(ctx context.Context, r *git.Repository, m config.MirrorConfig, auth transport.AuthMethod, state *State, save func(*State) error, now time.Time) (events.MirrorSyncData, error) {
	if r == nil || state == nil {
		return events.MirrorSyncData{}, errors.New("mirror: nil repository or state")
	}
	if state.Preserved == nil {
		state.Preserved = map[string]bool{}
	}
	s := &syncer{r: r, st: r.Storer, m: m, state: state, save: save, now: now.UTC()}
	url, err := config.UpstreamURL(m.Upstream)
	if err != nil {
		return s.res, err
	}
	s.res.Upstream = url

	// A crash mid-sync may have left staging refs behind.
	if err := s.clearStaging(); err != nil {
		return s.res, err
	}
	defer func() { _ = s.clearStaging() }()

	remote := git.NewRemote(r.Storer, &gitconfig.RemoteConfig{Name: "superfund-mirror", URLs: []string{url}})
	advertised, err := remote.ListContext(ctx, &git.ListOptions{Auth: auth})
	if err != nil {
		return s.res, fmt.Errorf("list upstream refs: %w", err)
	}
	err = remote.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "superfund-mirror",
		RefSpecs: []gitconfig.RefSpec{
			gitconfig.RefSpec("+refs/heads/*:" + incomingHeads + "*"),
			gitconfig.RefSpec("+refs/tags/*:" + incomingTags + "*"),
		},
		Auth:  auth,
		Tags:  git.NoTags, // tags come through the refspec above
		Force: true,
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		if errors.Is(err, transport.ErrEmptyRemoteRepository) {
			// An empty upstream is far more likely a mistake (wrong URL,
			// lost permissions) than a real deletion of everything. Change
			// nothing.
			return s.res, errors.New("upstream is empty; leaving the mirror as it is")
		}
		return s.res, fmt.Errorf("fetch: %w", err)
	}

	upHeads, err := s.refsUnder(incomingHeads)
	if err != nil {
		return s.res, err
	}
	upTags, err := s.refsUnder(incomingTags)
	if err != nil {
		return s.res, err
	}
	if len(upHeads) == 0 && len(upTags) == 0 {
		return s.res, errors.New("upstream has no branches or tags; leaving the mirror as it is")
	}

	changedBranches, err := s.applyBranches(ctx, upHeads)
	if err != nil {
		return s.res, err
	}
	if err := s.applyTags(upTags); err != nil {
		return s.res, err
	}
	if m.Timestamp {
		if err := s.timestamps(changedBranches, advertised); err != nil {
			return s.res, err
		}
	}
	if err := s.syncHEAD(advertised, upHeads); err != nil {
		return s.res, err
	}
	return s.res, nil
}

// refsUnder maps short names to hashes for the refs under prefix.
func (s *syncer) refsUnder(prefix string) (map[string]plumbing.Hash, error) {
	out := map[string]plumbing.Hash{}
	iter, err := s.st.IterReferences()
	if err != nil {
		return nil, err
	}
	err = iter.ForEach(func(r *plumbing.Reference) error {
		n := r.Name().String()
		if r.Type() == plumbing.HashReference && strings.HasPrefix(n, prefix) {
			out[strings.TrimPrefix(n, prefix)] = r.Hash()
		}
		return nil
	})
	return out, err
}

func (s *syncer) clearStaging() error {
	staged, err := s.refsUnder(incoming)
	if err != nil {
		return err
	}
	for n := range staged {
		if err := s.st.RemoveReference(plumbing.ReferenceName(incoming + n)); err != nil {
			return err
		}
	}
	return nil
}

func (s *syncer) set(name string, h plumbing.Hash) error {
	return s.st.SetReference(plumbing.NewHashReference(plumbing.ReferenceName(name), h))
}

func (s *syncer) get(name string) (plumbing.Hash, bool) {
	r, err := s.st.Reference(plumbing.ReferenceName(name))
	if err != nil || r.Type() != plumbing.HashReference {
		return plumbing.ZeroHash, false
	}
	return r.Hash(), true
}

// freeName returns base, or base-<sha7>, or base-<sha7>-2, ... whichever
// doesn't exist yet (or already points at h).
func (s *syncer) freeName(base string, h plumbing.Hash) string {
	try := base
	for i := 1; ; i++ {
		got, ok := s.get(try)
		if !ok || got == h {
			return try
		}
		switch i {
		case 1:
			try = base + "-" + h.String()[:7]
		default:
			try = fmt.Sprintf("%s-%s-%d", base, h.String()[:7], i)
		}
	}
}

// record marks name as one of our preserved refs, or not, and saves the
// state. Callers record before they touch the ref: if we crash in between,
// the state names a ref that doesn't exist (harmless), never the reverse,
// which would make our ref look like an upstream one deleted upstream.
func (s *syncer) record(name string, preserved bool) error {
	if preserved {
		s.state.Preserved[name] = true
	} else {
		delete(s.state.Preserved, name)
	}
	if s.save == nil {
		return nil
	}
	if err := s.save(s.state); err != nil {
		return fmt.Errorf("save mirror state: %w", err)
	}
	return nil
}

// preserve keeps h under a new name built from base and records it.
func (s *syncer) preserve(base string, h plumbing.Hash) (string, error) {
	name := s.freeName(base, h)
	if err := s.record(name, true); err != nil {
		return "", err
	}
	if err := s.set(name, h); err != nil {
		return "", err
	}
	return name, nil
}

// visible returns the current refs under prefix that mirror upstream refs:
// everything except what sync itself created to preserve history.
func (s *syncer) visible(prefix string) (map[string]plumbing.Hash, error) {
	all, err := s.refsUnder(prefix)
	if err != nil {
		return nil, err
	}
	for n := range all {
		if s.state.Preserved[prefix+n] {
			delete(all, n)
		}
	}
	return all, nil
}

// takeOver frees name for an upstream ref when a preserved ref of ours has
// it: the local one is copied to <name>-local-<sha7> (§11.2 "Collisions")
// and the name stops being ours. The caller then overwrites the ref.
func (s *syncer) takeOver(name string) error {
	if !s.state.Preserved[name] {
		return nil
	}
	if h, ok := s.get(name); ok {
		if _, err := s.preserve(name+"-local-"+h.String()[:7], h); err != nil {
			return err
		}
	}
	return s.record(name, false)
}

// applyBranches applies upstream branches and returns the names whose tip
// changed.
func (s *syncer) applyBranches(ctx context.Context, up map[string]plumbing.Hash) ([]string, error) {
	local, err := s.visible("refs/heads/")
	if err != nil {
		return nil, err
	}
	stamp := s.now.Format(stampLayout)
	var changed []string
	for _, b := range sortedKeys(up) {
		newH := up[b]
		full := "refs/heads/" + b
		oldH, exists := local[b]
		switch {
		case exists && oldH == newH:
			continue
		case exists:
			ff, known := gitproto.IsAncestor(ctx, s.st, oldH, newH)
			if !ff || !known {
				kept, err := s.preserve(full+"-rewritten-"+stamp, oldH)
				if err != nil {
					return nil, err
				}
				s.res.Rewritten = append(s.res.Rewritten, b+" → "+short(kept))
			} else {
				s.res.Updated = append(s.res.Updated, b)
			}
		default:
			if err := s.takeOver(full); err != nil {
				return nil, err
			}
			s.res.Added = append(s.res.Added, b)
		}
		if err := s.set(full, newH); err != nil {
			return nil, err
		}
		changed = append(changed, b)
	}
	for _, b := range sortedKeys(local) {
		if _, ok := up[b]; ok {
			continue
		}
		full := "refs/heads/" + b
		kept, err := s.preserve(full+"-deleted-"+stamp, local[b])
		if err != nil {
			return nil, err
		}
		if err := s.st.RemoveReference(plumbing.ReferenceName(full)); err != nil {
			return nil, err
		}
		s.res.Deleted = append(s.res.Deleted, b+" → "+short(kept))
	}
	return changed, nil
}

// applyTags applies upstream tags: new ones are created, moved ones keep
// their old target as <t>-moved-<ts>, deleted ones become <t>-deleted-<ts>.
func (s *syncer) applyTags(up map[string]plumbing.Hash) error {
	local, err := s.visible("refs/tags/")
	if err != nil {
		return err
	}
	stamp := s.now.Format(stampLayout)
	for _, t := range sortedKeys(up) {
		newH := up[t]
		full := "refs/tags/" + t
		oldH, exists := local[t]
		switch {
		case exists && oldH == newH:
			continue
		case exists:
			kept, err := s.preserve(full+"-moved-"+stamp, oldH)
			if err != nil {
				return err
			}
			s.res.Rewritten = append(s.res.Rewritten, "tag "+t+" → "+short(kept))
		default:
			if err := s.takeOver(full); err != nil {
				return err
			}
			s.res.Added = append(s.res.Added, "tag "+t)
		}
		if err := s.set(full, newH); err != nil {
			return err
		}
	}
	for _, t := range sortedKeys(local) {
		if _, ok := up[t]; ok {
			continue
		}
		full := "refs/tags/" + t
		kept, err := s.preserve(full+"-deleted-"+stamp, local[t])
		if err != nil {
			return err
		}
		if err := s.st.RemoveReference(plumbing.ReferenceName(full)); err != nil {
			return err
		}
		s.res.Deleted = append(s.res.Deleted, "tag "+t+" → "+short(kept))
	}
	return nil
}

// timestamps creates refs/heads/<b>-<tip committer date> for each
// configured branch whose tip changed (§11.2 step 5). With no
// timestamp_branch configured, the upstream's default branch is used.
func (s *syncer) timestamps(changed []string, advertised []*plumbing.Reference) error {
	want := s.m.TimestampBranch
	if len(want) == 0 {
		if b := upstreamHead(advertised); b != "" {
			want = []string{b}
		}
	}
	wanted := map[string]bool{}
	for _, b := range want {
		wanted[b] = true
	}
	for _, b := range changed {
		if !wanted[b] {
			continue
		}
		h, ok := s.get("refs/heads/" + b)
		if !ok {
			continue
		}
		c, err := object.GetCommit(s.st, h)
		if err != nil {
			continue // not a commit; nothing to date it by
		}
		base := "refs/heads/" + b + "-" + c.Committer.When.UTC().Format(stampLayout)
		if got, ok := s.get(base); ok && got == h {
			continue
		}
		name, err := s.preserve(base, h)
		if err != nil {
			return err
		}
		s.res.Timestamps = append(s.res.Timestamps, short(name))
	}
	return nil
}

// upstreamHead is the branch the upstream's HEAD points at, if advertised.
func upstreamHead(advertised []*plumbing.Reference) string {
	for _, r := range advertised {
		if r.Name() == plumbing.HEAD && r.Type() == plumbing.SymbolicReference && r.Target().IsBranch() {
			return r.Target().Short()
		}
	}
	return ""
}

// syncHEAD points HEAD where the upstream's does, if it says and the branch
// exists here (§11.2 step 6). Otherwise HEAD is left alone, unless it
// dangles and there is an obvious replacement.
func (s *syncer) syncHEAD(advertised []*plumbing.Reference, up map[string]plumbing.Hash) error {
	curTarget := gitutil.HeadTarget(s.st)
	target := upstreamHead(advertised)
	if target == "" {
		if _, ok := s.get(curTarget.String()); ok {
			return nil
		}
		for _, b := range []string{"main", "master"} {
			if _, ok := up[b]; ok {
				target = b
				break
			}
		}
	}
	if _, ok := up[target]; target == "" || !ok {
		return nil
	}
	ref := plumbing.NewBranchReferenceName(target)
	if ref == curTarget {
		return nil
	}
	if err := s.st.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, ref)); err != nil {
		return err
	}
	s.res.Head = target
	return nil
}

func sortedKeys(m map[string]plumbing.Hash) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// short turns a full ref name into its short form for messages.
func short(full string) string { return plumbing.ReferenceName(full).Short() }
