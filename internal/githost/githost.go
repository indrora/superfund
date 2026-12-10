// Package githost applies Superfund's rules to git fetches and pushes
// (DESIGN.md §7, §8): who may push where, auto-creating repos, picking HEAD,
// classifying ref updates, and publishing push events. The wire protocol
// itself lives in gitproto; transports (SSH now, HTTP for fetches later) call
// into this package.
package githost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/gitproto"
	"github.com/indrora/superfund/internal/gitutil"
	"github.com/indrora/superfund/internal/keys"
	"github.com/indrora/superfund/internal/names"
	"github.com/indrora/superfund/internal/repo"
)

// PushKeysFile is the in-repo file that restricts who may push (§8).
const PushKeysFile = ".push-keys"

// ErrDenied is returned (wrapped, with the reason) when a push or fetch is
// refused as a whole. The reason has already been shown to the client.
var ErrDenied = errors.New("denied")

// Identity is who is on the other end of a session.
type Identity struct {
	Key        keys.Key
	Admin      bool
	RemoteAddr string
}

// Actor is the identity as an event actor.
func (id Identity) Actor() events.Actor {
	return events.Actor{Name: id.Key.Name(), Fingerprint: id.Key.Fingerprint, RemoteAddr: id.RemoteAddr}
}

// Service handles fetches and pushes.
type Service struct {
	Repos *repo.Manager
	Bus   *events.Bus
	Log   *log.Logger

	// beforeRefs, if set, runs in ReceivePack just before it takes the repo
	// lock for step 6: tests use it to delete or replace the repo at exactly
	// the moment a push is most exposed.
	beforeRefs func()
}

// denied tells the client why (on stderr, which git prints as-is) and
// returns a wrapped ErrDenied.
func denied(stderr io.Writer, format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if stderr != nil {
		_, _ = fmt.Fprintf(stderr, "ERROR: %s\n", msg)
	}
	return fmt.Errorf("%w: %s", ErrDenied, msg)
}

// UploadPack serves a fetch or clone of the named repo.
//
// id is nil for anonymous (HTTP) fetches. opts says how the transport frames
// the exchange (gitproto.SSHUpload or gitproto.HTTPUpload).
func (s *Service) UploadPack(ctx context.Context, name string, id *Identity, opts gitproto.UploadOptions, r io.Reader, w, stderr io.Writer) error {
	if _, err := s.Repos.Get(name); err != nil {
		return denied(stderr, "repository %q not found", name)
	}
	// A fetch only reads, and walks a lot of objects: OpenRead is many
	// times faster for that (gitutil.OpenSnapshot).
	gr, closeRepo, err := s.Repos.OpenRead(name)
	if err != nil {
		return err
	}
	defer closeRepo()
	stats, err := gitproto.UploadPack(ctx, gr.Storer, r, w, stderr, opts)
	who := "anonymous"
	if id != nil {
		who = id.Key.Name()
	}
	// Fetches go to the process log only; they aren't accounting events (§7.1).
	s.Log.Info("fetch", "repo", name, "who", who, "wants", stats.Wants, "commons", stats.Commons, "objects", stats.Objects, "err", err)
	return err
}

// ReceivePack serves a push to the named repo, creating it if it doesn't
// exist (§7.2).
func (s *Service) ReceivePack(ctx context.Context, name string, id Identity, r io.Reader, w, stderr io.Writer) error {
	meta, err := s.Repos.Get(name)
	exists := err == nil
	if err != nil && !errors.Is(err, repo.ErrNotFound) {
		return err
	}

	// 1. Repo-level authorization happens before refs are even advertised,
	//    so a refused pusher never uploads a pack.
	if exists {
		if err := s.authorizeRepo(meta, id, stderr); err != nil {
			s.Log.Info("push denied", "repo", name, "who", id.Key.Name(), "err", err)
			return err
		}
	}

	// 2. Advertise. A repo that doesn't exist yet looks empty.
	var st storer.Storer = memory.NewStorage()
	if exists {
		gr, err := s.Repos.Open(name)
		if err != nil {
			return err
		}
		st = gr.Storer
	}
	sess := gitproto.NewReceiveSession(r, w, stderr)
	if err := sess.Advertise(st); err != nil {
		return err
	}
	cmds, err := sess.ReadCommands()
	if err != nil || len(cmds) == 0 {
		return err // nil when there was nothing to push
	}

	// 3. Per-ref rules.
	rejected := make([]string, len(cmds))
	for i, c := range cmds {
		rejected[i] = checkRef(c)
	}
	// The default branch goes last: deleting it while any other branch or
	// tag would remain is refused, and deleting it as the last ref deletes
	// the repository (into the trash, so an admin can restore it).
	head := gitutil.HeadTarget(st)
	deleteRepo := false
	if i := allowedDelete(cmds, rejected, head); i >= 0 {
		left, err := refsAfter(st, cmds, rejected)
		if err != nil {
			return err
		}
		delete(left, head)
		if len(left) > 0 {
			rejected[i] = "refusing to delete the default branch while other branches or tags remain"
			sess.Message(deleteHelp(head, len(left)))
		} else {
			deleteRepo = true
		}
	}
	anyAllowed := false
	for _, r := range rejected {
		if r == "" {
			anyAllowed = true
		}
	}
	if !anyAllowed {
		if sess.PackExpected() {
			if err := sess.DiscardPack(ctx); err != nil {
				return err
			}
		}
		return sess.Report(sess.UpdateRefs(st, rejected), nil)
	}

	// 4. Auto-create (§7.2 step 4). Two first pushes can race here; the loser
	//    just uses the repo the winner made.
	//    meta is the repo this push checks its objects against; step 6
	//    makes sure it is still the one there.
	created := false
	if !exists {
		unlock := s.Repos.Lock(name)
		m, err := s.Repos.CreateLocked(name, repo.CreateOptions{})
		switch {
		case err == nil:
			created = true
		case errors.Is(err, repo.ErrExists):
			m, err = s.Repos.Get(name)
		}
		unlock()
		if err != nil {
			return err
		}
		meta = m
		gr, err := s.Repos.Open(name)
		if err != nil {
			return err
		}
		st = gr.Storer
	}

	// 5. Objects, into a quarantine: kept (in step 6) only if complete and
	//    sound.
	var unpackErr error
	var q *repo.Quarantine
	if sess.PackExpected() {
		var badPush error
		q, unpackErr, badPush = s.receiveObjects(ctx, sess, name, st, cmds)
		defer s.closeQuarantine(q, name)
		if badPush != nil {
			// The pack as a whole can't be trusted: refuse every ref.
			s.Log.Info("push refused: bad objects", "repo", name, "who", id.Key.Name(), "err", badPush)
			sess.Message("Push refused, nothing was stored: " + badPush.Error())
			for i := range rejected {
				if rejected[i] == "" {
					rejected[i] = rejectReason(badPush)
				}
			}
		}
	}

	// 6. Objects and refs, under the repo lock so concurrent pushes
	//    serialize here, and so the repo can't be deleted, renamed or
	//    replaced while they land.
	if s.beforeRefs != nil {
		s.beforeRefs()
	}
	unlock := s.Repos.Lock(name)
	// The lock was let go while the pack uploaded (and while CheckIncoming
	// checked it against the repo as it was then). If the repo was deleted
	// or renamed meanwhile, st still points at its old directory, and
	// writing through it would make that directory again without metadata;
	// if another repo took the name, the objects were checked against the
	// wrong history. Either way nothing may land.
	gone := false
	if now, err := s.Repos.Get(name); err != nil || !now.SameRepo(meta) {
		gone = true
		sess.Message(fmt.Sprintf("Push refused, nothing was stored: repository %s was deleted, renamed or replaced while the push was running.", name))
		for i := range rejected {
			if rejected[i] == "" {
				rejected[i] = "repository was deleted or replaced during the push"
			}
		}
	} else if q != nil {
		// receiveObjects only returns a quarantine that passed its checks.
		if err := q.MoveInto(s.Repos, name); err != nil {
			unpackErr = err
		} else {
			// go-git loads pack indexes once per storer; reopen so the
			// pack that just moved in is visible.
			gr, err := s.Repos.Open(name)
			if err != nil {
				unlock()
				return err
			}
			st = gr.Storer
		}
	}
	if unpackErr != nil {
		for i := range rejected {
			if rejected[i] == "" {
				rejected[i] = "unpacker error"
			}
		}
	} else {
		for i, c := range cmds {
			if rejected[i] == "" && !c.IsDelete() {
				rejected[i] = checkObject(st, c)
			}
		}
	}
	results := sess.UpdateRefs(st, rejected)
	var updates []events.RefUpdate
	for _, res := range results {
		if res.OK() {
			updates = append(updates, events.RefUpdate{
				Ref:  res.Name.String(),
				Old:  res.Old.String(),
				New:  res.New.String(),
				Kind: kindOf(ctx, st, res.Command),
			})
		}
	}
	var trashed *repo.TrashEntry
	var keptErr error // why an emptied repository could not be trashed
	if deleteRepo && len(updates) > 0 {
		trashed, keptErr = s.deleteIfEmptyLocked(name, st, id)
	}
	if trashed != nil {
		// The repository is gone: no HEAD to fix, and DeleteLocked bumped refgen.
	} else if len(updates) > 0 {
		if err := s.fixHEAD(name, st, results); err != nil {
			s.Log.Warn("could not set HEAD", "repo", name, "err", err)
		}
		if _, err := s.Repos.BumpRefGen(name); err != nil {
			s.Log.Warn("could not bump refgen", "repo", name, "err", err)
		}
	} else if created && !gone {
		// Nothing landed: don't leave an empty repo behind. (If the repo is
		// gone, whatever holds the name now isn't ours to remove.)
		if removed, err := s.Repos.RemoveIfEmptyLocked(name); err != nil {
			s.Log.Warn("could not roll back auto-created repo", "repo", name, "err", err)
		} else if removed {
			created = false
		}
	}
	unlock()

	if created {
		sess.Message(fmt.Sprintf("Created repository %s", name))
	}
	if trashed != nil {
		sess.Message(fmt.Sprintf("Deleted repository %s: its last branch is gone. It is in the trash as %s; an admin can restore it.", name, trashed.ID))
	}
	if keptErr != nil {
		sess.Message(keptMessage(name, keptErr))
	}
	for _, res := range results {
		if !res.OK() {
			s.Log.Info("ref rejected", "repo", name, "who", id.Key.Name(), "ref", res.Name, "reason", res.Err)
		}
	}
	reportErr := sess.Report(results, unpackErr)

	// 7. Events, after the client has its answer.
	if created {
		s.publish(events.TypeRepoCreate, name, id, events.ChangeData{Note: "created by push"})
	}
	if len(updates) > 0 {
		s.publish(events.TypePush, name, id, events.PushData{Created: created, Commands: updates})
		s.Log.Info("push", "repo", name, "who", id.Key.Name(), "refs", len(updates), "created", created)
	}
	if trashed != nil {
		s.publish(events.TypeRepoDelete, name, id, events.ChangeData{Note: "trash " + trashed.ID + ", last branch deleted by push"})
		s.Log.Info("repo deleted by push", "repo", name, "who", id.Key.Name(), "trash", trashed.ID)
	}
	return reportErr
}

// receiveObjects reads the push's pack into a quarantine and checks it with
// gitutil.CheckIncoming against the repository st (§7.2). It returns the
// quarantine only if that passed; the caller moves it in under the repo lock
// (step 6) and closes it. unpackErr means the pack couldn't be read or
// stored; badPush means it was read but must not be kept (incomplete, or a
// tree with an unsafe path). Either way, a failed push adds no objects.
func (s *Service) receiveObjects(ctx context.Context, sess *gitproto.ReceiveSession, name string,
	st storer.EncodedObjectStorer, cmds []gitproto.Command) (q *repo.Quarantine, unpackErr, badPush error) {
	q, err := s.Repos.NewQuarantine()
	if err != nil {
		return nil, err, nil
	}
	fail := func(unpackErr, badPush error) (*repo.Quarantine, error, error) {
		s.closeQuarantine(q, name)
		return nil, unpackErr, badPush
	}
	if err := sess.ReadPack(ctx, q.Storer); err != nil {
		return fail(err, nil)
	}
	var tips []plumbing.Hash
	for _, c := range cmds {
		if !c.IsDelete() {
			tips = append(tips, c.New)
		}
	}
	if err := gitutil.CheckIncoming(ctx, st, q.Storer, tips); err != nil {
		return fail(nil, err)
	}
	return q, nil, nil
}

// closeQuarantine removes a push's quarantine (nil is fine), logging rather
// than failing the push: tmp/ is emptied at startup anyway.
func (s *Service) closeQuarantine(q *repo.Quarantine, name string) {
	if err := q.Close(); err != nil {
		s.Log.Warn("could not remove push quarantine", "repo", name, "err", err)
	}
}

// rejectReason is the short per-ref status for a refused pack.
func rejectReason(err error) string {
	switch {
	case errors.Is(err, gitutil.ErrIncomplete):
		return "missing necessary objects"
	case errors.Is(err, names.ErrUnsafePath):
		return "tree contains an unsafe path"
	}
	return "invalid objects"
}

func (s *Service) publish(typ, name string, id Identity, data any) {
	ev, err := events.New(typ, name, id.Actor(), data)
	if err != nil {
		s.Log.Error("build event", "type", typ, "err", err)
		return
	}
	if _, err := s.Bus.Publish(ev); err != nil {
		s.Log.Error("publish event", "type", typ, "repo", name, "err", err)
	}
}

// CanPush reports whether id may push to the existing repo meta: nil if so,
// else an error wrapping ErrDenied that says why not. functl uses it to
// decide whether someone who is not an admin may change a repository: the
// rule is the same as for a push, so a lock or a .push-keys file protects a
// repository's settings as well as its refs.
func (s *Service) CanPush(meta repo.Meta, id Identity) error {
	return s.authorizeRepo(meta, id, nil)
}

// authorizeRepo applies the repo-level rules of §8 to an existing repo.
func (s *Service) authorizeRepo(meta repo.Meta, id Identity, stderr io.Writer) error {
	if meta.Mirror {
		return denied(stderr, "%s is a mirror; mirror repositories are read-only", meta.Name)
	}
	if id.Admin {
		return nil
	}
	if meta.Locked {
		return denied(stderr, "%s is locked; pushes are disabled", meta.Name)
	}
	pk, err := s.pushKeys(meta.Name)
	if err != nil {
		// Fail closed: a broken .push-keys must not open the repo to everyone.
		s.Log.Warn("unreadable .push-keys; only admins can push", "repo", meta.Name, "err", err)
		return denied(stderr, "%s has a %s file that can't be read (%v); only admins can push", meta.Name, PushKeysFile, err)
	}
	if pk != nil && !pk.Has(id.Key.Fingerprint) {
		return denied(stderr, "your key is not listed in %s's %s", meta.Name, PushKeysFile)
	}
	return nil
}

// pushKeys reads .push-keys from the repo's default branch as it is now,
// before the push (§8). It returns nil, nil if there is no such file (or no
// default branch yet).
func (s *Service) pushKeys(name string) (*keys.Set, error) {
	gr, err := s.Repos.Open(name)
	if err != nil {
		return nil, err
	}
	_, h, ok := gitutil.ResolveHEAD(gr.Storer)
	if !ok {
		return nil, nil
	}
	c, err := object.GetCommit(gr.Storer, h)
	if err != nil {
		return nil, err
	}
	tree, err := c.Tree()
	if err != nil {
		return nil, err
	}
	f, err := tree.File(PushKeysFile)
	if errors.Is(err, object.ErrFileNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	content, err := f.Contents()
	if err != nil {
		return nil, err
	}
	ks, err := keys.Parse([]byte(content))
	if err != nil {
		return nil, err
	}
	return keys.NewSet(ks), nil
}

// checkRef applies the per-ref rules of §7.2 and returns a rejection reason,
// or "".
func checkRef(c gitproto.Command) string {
	if !gitproto.IsVisibleRef(c.Name) {
		return "only refs/heads/* and refs/tags/* can be pushed"
	}
	if err := c.Name.Validate(); err != nil {
		return "invalid ref name"
	}
	if strings.Contains(c.Name.String(), "\x00") {
		return "invalid ref name"
	}
	return ""
}

// allowedDelete returns the index of the not-yet-rejected command deleting
// head, or -1. head is "" for a repository whose HEAD is unset.
func allowedDelete(cmds []gitproto.Command, rejected []string, head plumbing.ReferenceName) int {
	if head == "" {
		return -1
	}
	for i, c := range cmds {
		if rejected[i] == "" && c.IsDelete() && c.Name == head {
			return i
		}
	}
	return -1
}

// refsAfter lists the branches and tags st would hold once the commands not
// rejected have run.
func refsAfter(st storer.ReferenceStorer, cmds []gitproto.Command, rejected []string) (map[plumbing.ReferenceName]bool, error) {
	out := map[plumbing.ReferenceName]bool{}
	iter, err := st.IterReferences()
	if err != nil {
		return nil, err
	}
	err = iter.ForEach(func(r *plumbing.Reference) error {
		if gitproto.IsVisibleRef(r.Name()) {
			out[r.Name()] = true
		}
		return nil
	})
	iter.Close()
	if err != nil {
		return nil, err
	}
	for i, c := range cmds {
		if rejected[i] != "" {
			continue
		}
		if c.IsDelete() {
			delete(out, c.Name)
		} else {
			out[c.Name] = true
		}
	}
	return out, nil
}

// deleteHelp is the message sent when a push tries to delete the default
// branch too early: it says how to delete the repository instead.
func deleteHelp(head plumbing.ReferenceName, others int) string {
	return fmt.Sprintf(`%s is this repository's default branch; it can only be deleted last.
%d other branch(es) or tag(s) would remain.
To delete the repository, delete every other branch and tag, then delete
%s with a forced push:
    git push --force origin :%s
Deleting the last branch moves the repository to the trash, where an admin
can restore it.`, head.Short(), others, head.Short(), head.Short())
}

// deleteIfEmptyLocked trashes the repository after a push deleted its
// default branch, if no branch or tag is left; the caller holds the repo
// lock. It re-reads the refs under that lock, since a concurrent push may
// have added one since step 3. It returns a nil entry if the repository
// stays, with the error if it stays only because its refs couldn't be read
// or trashing it failed; either way the pusher is told (keptMessage).
func (s *Service) deleteIfEmptyLocked(name string, st storer.ReferenceStorer, id Identity) (*repo.TrashEntry, error) {
	left, err := refsAfter(st, nil, nil)
	if err != nil {
		// Unreadable refs must never pass for "none left", so the repo
		// stays; but the default branch is already gone, so say why.
		s.Log.Warn("could not list refs after deleting the default branch", "repo", name, "err", err)
		return nil, err
	}
	if len(left) > 0 {
		return nil, nil // fixHEAD picks a new default branch
	}
	entry, err := s.Repos.DeleteLocked(name, id.Key.Name())
	if err != nil {
		// The refs are gone either way; the empty repository stays, whole.
		s.Log.Error("could not delete emptied repository", "repo", name, "err", err)
		return nil, err
	}
	return &entry, nil
}

// keptMessage tells the pusher that their last branch is gone but the
// repository could not be trashed (err from DeleteLocked). The error itself
// can hold server paths, so only its kind is passed on.
func keptMessage(name string, err error) string {
	why := "an internal error"
	if errors.Is(err, repo.ErrInUse) {
		why = "it is in use (a clone or fetch is still reading it)"
	}
	return fmt.Sprintf("Could not move repository %s to the trash: %s. Its branches are deleted but the empty repository remains; push a branch to use it again, or ask an admin to delete it (functl repo delete %s).", name, why, name)
}

// checkObject verifies, after the pack is stored, that a branch points at a
// commit.
func checkObject(st storer.EncodedObjectStorer, c gitproto.Command) string {
	obj, err := st.EncodedObject(plumbing.AnyObject, c.New)
	if err != nil {
		return "missing object " + c.New.String()
	}
	if c.Name.IsBranch() && obj.Type() != plumbing.CommitObject {
		return "branches must point at commits"
	}
	return ""
}

// kindOf classifies a successful update (§7.2 step 7).
func kindOf(ctx context.Context, st storer.EncodedObjectStorer, c gitproto.Command) string {
	switch {
	case c.IsCreate():
		return events.KindCreate
	case c.IsDelete():
		return events.KindDelete
	case c.Name.IsTag():
		return events.KindForce // a tag that moves has been rewritten
	}
	ok, known := gitproto.IsAncestor(ctx, st, c.Old, c.New)
	switch {
	case !known:
		return events.KindForceMaybe
	case ok:
		return events.KindFastForward
	default:
		return events.KindForce
	}
}

// fixHEAD points HEAD at a branch if it is unborn and this push created
// branches: main first, then master, then the first one pushed (§7.2 step 6).
func (s *Service) fixHEAD(name string, st storer.ReferenceStorer, results []gitproto.Result) error {
	if _, _, ok := gitutil.ResolveHEAD(st); ok {
		return nil
	}
	var pick plumbing.ReferenceName
	for _, r := range results {
		if !r.OK() || !r.IsCreate() || !r.Name.IsBranch() {
			continue
		}
		switch {
		case r.Name == "refs/heads/main":
			pick = r.Name
		case r.Name == "refs/heads/master" && pick != "refs/heads/main":
			pick = r.Name
		case pick == "":
			pick = r.Name
		}
	}
	if pick == "" {
		return nil
	}
	return s.Repos.SetHEAD(name, pick.Short())
}
