package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// Command is one ref update a client asked for.
type Command struct {
	Old, New plumbing.Hash
	Name     plumbing.ReferenceName
}

// IsCreate reports whether the command creates a ref.
func (c Command) IsCreate() bool { return c.Old.IsZero() && !c.New.IsZero() }

// IsDelete reports whether the command deletes a ref.
func (c Command) IsDelete() bool { return !c.Old.IsZero() && c.New.IsZero() }

// Result is the outcome of one command. An empty Err means it succeeded.
type Result struct {
	Command
	Err string
}

// OK reports whether the command succeeded.
func (r Result) OK() bool { return r.Err == "" }

// receiveCaps are advertised by receive-pack. "no-thin" asks clients for
// self-contained packs, so incoming packs never depend on objects we'd have to
// resolve from the repository mid-stream.
func receiveCaps() *capability.List {
	c := capability.NewList()
	_ = c.Set(capability.ReportStatus)
	_ = c.Set(capability.DeleteRefs)
	_ = c.Set(capability.OFSDelta)
	_ = c.Set(capability.Sideband64k)
	_ = c.Set(capability.Sideband)
	_ = c.Set(capability.Agent, Agent)
	_ = c.Add("no-thin")
	return c
}

// ReceiveSession runs one git-receive-pack exchange in phases, so the caller
// can authorize between them:
//
//	Advertise → ReadCommands → (ReadPack | DiscardPack) → UpdateRefs → Report
//
// Messages can be sent with Message at any point after ReadCommands.
type ReceiveSession struct {
	r      io.Reader
	w      io.Writer
	stderr io.Writer

	caps *capability.List // what the client asked for
	out  *output          // set by ReadCommands
	cmds []Command
}

// NewReceiveSession starts a session reading the client's input from r and
// writing protocol output to w. stderr (may be nil) gets messages when the
// client didn't negotiate side-band.
func NewReceiveSession(r io.Reader, w, stderr io.Writer) *ReceiveSession {
	return &ReceiveSession{r: r, w: w, stderr: stderr, caps: capability.NewList()}
}

// Advertise sends the refs in st. For a repository that doesn't exist yet,
// pass an empty storer (memory.NewStorage()).
func (s *ReceiveSession) Advertise(st storer.Storer) error {
	ar, _, err := advertisement(st, receiveCaps(), false)
	if err != nil {
		return err
	}
	return ar.Encode(s.w)
}

// ReadCommands reads the client's ref update commands. It returns nil, nil if
// the client had nothing to push (it sends only a flush, or hangs up).
func (s *ReceiveSession) ReadCommands() ([]Command, error) {
	sc := pktline.NewScanner(s.r)
	seen := map[plumbing.ReferenceName]bool{}
	for {
		if !sc.Scan() {
			if err := sc.Err(); err != nil {
				return nil, err
			}
			if len(s.cmds) == 0 {
				return nil, nil
			}
			return nil, protoErr("client hung up in the command list")
		}
		line := sc.Bytes()
		if len(line) == 0 {
			break
		}
		text := string(line)
		if len(s.cmds) == 0 {
			// The first command carries capabilities after a NUL.
			var capStr string
			text, capStr, _ = strings.Cut(text, "\x00")
			caps, err := parseCaps(capStr)
			if err != nil {
				return nil, err
			}
			s.caps = caps
		}
		text = strings.TrimSuffix(text, "\n")
		if strings.HasPrefix(text, "shallow ") || strings.HasPrefix(text, "push-cert") {
			return nil, protoErr("unsupported request %q", text)
		}
		parts := strings.SplitN(text, " ", 3)
		if len(parts) != 3 {
			return nil, protoErr("bad command %q", text)
		}
		oldH, err := parseHash(parts[0])
		if err != nil {
			return nil, err
		}
		newH, err := parseHash(parts[1])
		if err != nil {
			return nil, err
		}
		name := plumbing.ReferenceName(parts[2])
		if oldH.IsZero() && newH.IsZero() {
			return nil, protoErr("command for %s has two zero ids", name)
		}
		if seen[name] {
			return nil, protoErr("ref %s appears twice", name)
		}
		seen[name] = true
		s.cmds = append(s.cmds, Command{Old: oldH, New: newH, Name: name})
	}
	s.out = newOutput(s.w, s.stderr, s.caps)
	return s.cmds, nil
}

// PackExpected reports whether the client will send a packfile: git sends one
// whenever at least one command isn't a delete, whatever we think of it.
func (s *ReceiveSession) PackExpected() bool {
	for _, c := range s.cmds {
		if !c.IsDelete() {
			return true
		}
	}
	return false
}

// Message sends a line the user sees as "remote: ...". Before ReadCommands
// it goes to stderr.
func (s *ReceiveSession) Message(msg string) {
	if s.out == nil {
		if s.stderr != nil {
			_, _ = io.WriteString(s.stderr, strings.TrimSuffix(msg, "\n")+"\n")
		}
		return
	}
	s.out.Message(msg, true)
}

// ReadPack stores the incoming packfile in st. Call it only if PackExpected.
func (s *ReceiveSession) ReadPack(ctx context.Context, st storer.Storer) error {
	r := &ctxReader{ctx: ctx, r: s.r}
	if err := packfile.UpdateObjectStorage(st, r); err != nil {
		return fmt.Errorf("unpack: %w", err)
	}
	return nil
}

// DiscardPack reads and throws away the incoming packfile, so the client
// finishes sending and can read our report. Call it only if PackExpected.
func (s *ReceiveSession) DiscardPack(ctx context.Context) error {
	_, err := io.Copy(io.Discard, &ctxReader{ctx: ctx, r: s.r})
	return err
}

// UpdateRefs applies the commands in st, skipping those with a non-empty
// entry in rejected (same order as the commands), and returns one Result per
// command. Each update checks the ref's current value against the client's
// old id, so a concurrent push can't be silently overwritten. Callers should
// hold the repository's lock.
func (s *ReceiveSession) UpdateRefs(st storer.Storer, rejected []string) []Result {
	results := make([]Result, len(s.cmds))
	for i, c := range s.cmds {
		results[i] = Result{Command: c}
		if i < len(rejected) && rejected[i] != "" {
			results[i].Err = rejected[i]
			continue
		}
		if err := applyCommand(st, c); err != nil {
			results[i].Err = err.Error()
		}
	}
	return results
}

func applyCommand(st storer.Storer, c Command) error {
	cur, err := st.Reference(c.Name)
	switch {
	case errors.Is(err, plumbing.ErrReferenceNotFound):
		cur = nil
	case err != nil:
		return err
	case cur.Type() != plumbing.HashReference:
		return errors.New("ref is symbolic")
	}

	switch {
	case c.IsDelete():
		if cur == nil {
			return errors.New("no such ref")
		}
		if cur.Hash() != c.Old {
			return errors.New("stale info: ref changed since you fetched it")
		}
		return st.RemoveReference(c.Name)
	case c.IsCreate():
		if cur != nil {
			return errors.New("already exists")
		}
	default:
		if cur == nil {
			return errors.New("no such ref")
		}
		if cur.Hash() != c.Old {
			return errors.New("stale info: ref changed since you fetched it")
		}
	}
	if _, err := st.EncodedObject(plumbing.AnyObject, c.New); err != nil {
		return fmt.Errorf("missing object %s", c.New)
	}
	return st.CheckAndSetReference(plumbing.NewHashReference(c.Name, c.New), cur)
}

// Report sends report-status (if the client asked for it) and ends the
// session's output. unpackErr, if set, is reported as the unpack status.
func (s *ReceiveSession) Report(results []Result, unpackErr error) error {
	if s.out == nil {
		return nil
	}
	if s.caps.Supports(capability.ReportStatus) {
		rs := packp.NewReportStatus()
		rs.UnpackStatus = "ok"
		if unpackErr != nil {
			rs.UnpackStatus = oneLine(unpackErr.Error())
		}
		for _, r := range results {
			status := "ok"
			if !r.OK() {
				status = oneLine(r.Err)
			}
			rs.CommandStatuses = append(rs.CommandStatuses, &packp.CommandStatus{ReferenceName: r.Name, Status: status})
		}
		var buf bytes.Buffer
		if err := rs.Encode(&buf); err != nil {
			return err
		}
		if _, err := s.out.Write(buf.Bytes()); err != nil {
			return err
		}
	}
	return s.out.Close()
}

// oneLine keeps report-status messages on one line, as the format requires.
func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.ReplaceAll(s, "\n", " ")
}

// ctxReader stops reading when ctx is done, so an abandoned session doesn't
// keep a goroutine blocked on a dead client forever.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
