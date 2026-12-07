package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
)

// blob stores a blob and returns its id.
func blob(t *testing.T, st *memory.Storage, content string) plumbing.Hash {
	t.Helper()
	o := st.NewEncodedObject()
	o.SetType(plumbing.BlobObject)
	w, _ := o.Writer()
	_, _ = w.Write([]byte(content))
	_ = w.Close()
	h, err := st.SetEncodedObject(o)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestApplyCommand(t *testing.T) {
	st := memory.NewStorage()
	a, b, c := blob(t, st, "a"), blob(t, st, "b"), blob(t, st, "c")
	ref := plumbing.ReferenceName("refs/tags/x")
	zero := plumbing.ZeroHash

	steps := []struct {
		cmd  Command
		want string // "" = success, else substring of the error
	}{
		{Command{zero, a, ref}, ""},
		{Command{zero, b, ref}, "already exists"},
		{Command{c, b, ref}, "stale info"}, // someone else moved it
		{Command{a, b, ref}, ""},
		{Command{a, zero, ref}, "stale info"},
		{Command{b, plumbing.NewHash(strings.Repeat("1", 40)), ref}, "missing object"},
		{Command{b, zero, ref}, ""},
		{Command{b, zero, ref}, "no such ref"},
		{Command{a, b, "refs/heads/nope"}, "no such ref"},
	}
	for i, s := range steps {
		err := applyCommand(st, s.cmd)
		switch {
		case s.want == "" && err != nil:
			t.Fatalf("step %d: unexpected error %v", i, err)
		case s.want != "" && (err == nil || !strings.Contains(err.Error(), s.want)):
			t.Fatalf("step %d: error %v, want %q", i, err, s.want)
		}
	}
}

// TestReadCommands feeds raw command lists to ReceiveSession.ReadCommands.
// Anything it lets through is authorized and applied by the caller, so a
// list it can't represent faithfully (the same ref twice, a create that is
// also a delete, a signed push it won't verify) must be refused whole.
func TestReadCommands(t *testing.T) {
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	z := plumbing.ZeroHash.String()
	main, dev := "refs/heads/main", "refs/heads/dev"
	cmd := func(old, new, ref string) string { return old + " " + new + " " + ref + "\n" }
	first := func(old, new, ref, caps string) string { return old + " " + new + " " + ref + "\x00" + caps + "\n" }

	for _, tc := range []struct {
		name  string
		lines []string // "" is a flush-pkt
		want  []Command
		err   string // substring of a protocol error; "" for success
	}{
		{name: "nothing to push", lines: []string{""}},
		{name: "hang up at once"},
		{
			name: "create, update and delete",
			lines: []string{
				first(z, a, main, "report-status side-band-64k"),
				cmd(a, b, dev),
				cmd(b, z, "refs/tags/v1"),
				"",
			},
			want: []Command{
				{Old: plumbing.ZeroHash, New: plumbing.NewHash(a), Name: plumbing.ReferenceName(main)},
				{Old: plumbing.NewHash(a), New: plumbing.NewHash(b), Name: plumbing.ReferenceName(dev)},
				{Old: plumbing.NewHash(b), New: plumbing.ZeroHash, Name: "refs/tags/v1"},
			},
		},
		{
			// Newer clients send capabilities we never advertised (or
			// heard of); they are ignored, not an error.
			name:  "unknown capabilities",
			lines: []string{first(z, a, main, "report-status object-format=sha1 session-id=xyz frobnicate agent=git/2.47.0"), ""},
			want:  []Command{{Old: plumbing.ZeroHash, New: plumbing.NewHash(a), Name: plumbing.ReferenceName(main)}},
		},
		{name: "duplicate ref", lines: []string{first(z, a, main, "report-status"), cmd(a, b, main), ""}, err: "appears twice"},
		{name: "duplicate ref, later lines", lines: []string{first(z, a, dev, ""), cmd(z, a, main), cmd(z, b, main), ""}, err: "appears twice"},
		{name: "two zero ids", lines: []string{first(z, z, main, "report-status"), ""}, err: "two zero ids"},
		{name: "push-cert", lines: []string{"push-cert\x00report-status\n", "certificate version 0.1\n", ""}, err: "unsupported"},
		{name: "shallow", lines: []string{"shallow " + a + "\n", cmd(z, a, main), ""}, err: "unsupported"},
		{name: "missing ref name", lines: []string{a + " " + b + "\x00report-status\n", ""}, err: "bad command"},
		{name: "garbage", lines: []string{"hello\n", ""}, err: "bad command"},
		{name: "short id", lines: []string{cmd(z, "abc", main), ""}, err: "bad object id"},
		{name: "uppercase id", lines: []string{cmd(z, strings.ToUpper(a), main), ""}, err: "bad object id"},
		{name: "bad capability", lines: []string{first(z, a, main, "agent"), ""}, err: "bad capabilities"},
		{name: "hang up mid-list", lines: []string{first(z, a, main, "report-status")}, err: "hung up"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			s := NewReceiveSession(pkts(t, tc.lines...), &out, nil)
			cmds, err := s.ReadCommands()
			if tc.err != "" {
				if !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want a protocol error containing %q", err, tc.err)
				}
				if cmds != nil {
					t.Errorf("refused list still returned commands %v", cmds)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error %v", err)
			}
			if !reflect.DeepEqual(cmds, tc.want) {
				t.Errorf("commands = %v, want %v", cmds, tc.want)
			}
		})
	}
}

// TestReceiveSessionReport: the client's capabilities from the first
// command line decide whether a report-status is sent and how.
func TestReceiveSessionReport(t *testing.T) {
	st := memory.NewStorage()
	a := blob(t, st, "a")
	z := plumbing.ZeroHash.String()
	for _, tc := range []struct {
		caps   string
		report bool
	}{
		{"report-status", true},
		{"report-status side-band-64k", true},
		{"side-band-64k", false},
	} {
		var out bytes.Buffer
		s := NewReceiveSession(pkts(t, z+" "+a.String()+" refs/tags/t\x00"+tc.caps+"\n", ""), &out, nil)
		if _, err := s.ReadCommands(); err != nil {
			t.Fatal(err)
		}
		res := s.UpdateRefs(st, []string{"denied by policy"})
		if err := s.Report(res, nil); err != nil {
			t.Fatal(err)
		}
		got := out.String()
		if has := strings.Contains(got, "unpack ok") && strings.Contains(got, "ng refs/tags/t denied by policy"); has != tc.report {
			t.Errorf("caps %q: report sent = %v, want %v (%q)", tc.caps, has, tc.report, got)
		}
		if _, err := st.Reference("refs/tags/t"); err == nil {
			t.Errorf("caps %q: rejected command was applied", tc.caps)
		}
	}
}

func TestIsAncestor(t *testing.T) {
	st := memory.NewStorage()
	n := 0
	mk := func(parents ...plumbing.Hash) plumbing.Hash {
		n++ // distinct messages, or identical commits would share a hash
		c := &object.Commit{
			Message:      fmt.Sprintf("commit %d", n),
			TreeHash:     plumbing.ZeroHash,
			ParentHashes: parents,
		}
		o := st.NewEncodedObject()
		if err := c.Encode(o); err != nil {
			t.Fatal(err)
		}
		h, err := st.SetEncodedObject(o)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	root := mk()
	left := mk(root)
	right := mk(root)
	merge := mk(left, right)

	ctx := context.Background()
	for _, tc := range []struct {
		old, new plumbing.Hash
		ancestor bool
	}{
		{root, merge, true},
		{right, merge, true},
		{left, right, false},
		{merge, root, false},
		{left, left, true},
	} {
		got, known := IsAncestor(ctx, st, tc.old, tc.new)
		if !known || got != tc.ancestor {
			t.Errorf("IsAncestor(%s, %s) = %v, %v; want %v", tc.old, tc.new, got, known, tc.ancestor)
		}
	}
	if _, known := IsAncestor(ctx, st, root, plumbing.NewHash(strings.Repeat("2", 40))); known {
		t.Error("missing commit should be unknown")
	}
}
