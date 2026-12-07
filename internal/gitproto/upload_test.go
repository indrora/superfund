package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
)

// serverRepo is a small repository for upload-pack tests:
//
//	refs/heads/main      -> tip -> base -> root
//	refs/tags/v1         -> annotated tag of base
//	refs/superfund/stage -> hidden, a commit no visible ref reaches
type serverRepo struct {
	st                           *memory.Storage
	root, base, tip, tag, hidden plumbing.Hash
}

func newServerRepo(t *testing.T) *serverRepo {
	t.Helper()
	st := memory.NewStorage()
	put := func(o interface {
		Encode(plumbing.EncodedObject) error
	}) plumbing.Hash {
		obj := st.NewEncodedObject()
		if err := o.Encode(obj); err != nil {
			t.Fatal(err)
		}
		h, err := st.SetEncodedObject(obj)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	n := 0
	commit := func(content string, parents ...plumbing.Hash) plumbing.Hash {
		n++
		tree := put(&object.Tree{Entries: []object.TreeEntry{{Name: "f", Mode: filemode.Regular, Hash: blob(t, st, content)}}})
		sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(int64(1000+n), 0)}
		return put(&object.Commit{Author: sig, Committer: sig, Message: content, TreeHash: tree, ParentHashes: parents})
	}
	r := &serverRepo{st: st}
	r.root = commit("root\n")
	r.base = commit("base\n", r.root)
	r.tip = commit("tip\n", r.base)
	r.hidden = commit("hidden\n", r.base)
	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(5000, 0)}
	r.tag = put(&object.Tag{Name: "v1", Tagger: sig, Message: "v1\n", TargetType: plumbing.CommitObject, Target: r.base})

	for _, ref := range []*plumbing.Reference{
		plumbing.NewHashReference("refs/heads/main", r.tip),
		plumbing.NewHashReference("refs/tags/v1", r.tag),
		plumbing.NewHashReference("refs/superfund/stage", r.hidden),
		plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main"),
	} {
		if err := st.SetReference(ref); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

// pkts encodes lines as pkt-lines; "" is a flush-pkt.
func pkts(t *testing.T, lines ...string) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	enc := pktline.NewEncoder(&b)
	for _, l := range lines {
		var err error
		if l == "" {
			err = enc.Flush()
		} else {
			err = enc.EncodeString(l)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return &b
}

// upload runs one stateful (SSH-style) upload-pack session.
func (r *serverRepo) upload(t *testing.T, lines ...string) (UploadStats, string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	stats, err := UploadPack(context.Background(), r.st, pkts(t, lines...), &out, &stderr, SSHUpload)
	return stats, out.String() + stderr.String(), err
}

// TestUploadPackAdvertisement: only branches, tags (with their peeled
// object) and HEAD are advertised; capabilities the server doesn't
// implement aren't offered.
func TestUploadPackAdvertisement(t *testing.T) {
	r := newServerRepo(t)
	_, out, err := r.upload(t) // client hangs up after the advertisement
	if err != nil {
		t.Fatalf("ls-remote style session: %v", err)
	}
	for _, want := range []string{
		r.tip.String() + " HEAD",
		r.tip.String() + " refs/heads/main",
		r.tag.String() + " refs/tags/v1",
		r.base.String() + " refs/tags/v1^{}",
		"symref=HEAD:refs/heads/main",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("advertisement lacks %q: %q", want, out)
		}
	}
	for _, hidden := range []string{"refs/superfund", r.hidden.String()} {
		if strings.Contains(out, hidden) {
			t.Errorf("advertisement leaks %q: %q", hidden, out)
		}
	}
	// A client only sends shallow/deepen/filter lines if these were
	// offered; offering them would promise something UploadPack refuses.
	for _, c := range []string{"shallow", "deepen", "filter", "allow-tip-sha1-in-want", "allow-reachable-sha1-in-want", "allow-any-sha1-in-want"} {
		if strings.Contains(out, c) {
			t.Errorf("advertisement offers unsupported capability %q: %q", c, out)
		}
	}
}

// TestUploadPackFetch is the positive control for the refusals below: an
// advertised tip (or a tag's peeled commit) is served, and a common "have"
// is ACKed and trims the pack.
func TestUploadPackFetch(t *testing.T) {
	r := newServerRepo(t)

	stats, out, err := r.upload(t, "want "+r.tip.String()+" ofs-delta\n", "", "done\n")
	if err != nil {
		t.Fatalf("full fetch: %v (%q)", err, out)
	}
	// Three commits, each with its own tree and blob.
	if stats.Wants != 1 || stats.Objects != 9 || !strings.Contains(out, "NAK") || !strings.Contains(out, "PACK") {
		t.Errorf("full fetch: %+v, output %q", stats, out)
	}

	stats, out, err = r.upload(t, "want "+r.tip.String()+"\n", "", "have "+r.base.String()+"\n", "done\n")
	if err != nil {
		t.Fatalf("incremental fetch: %v (%q)", err, out)
	}
	if stats.Commons != 1 || stats.Objects != 3 || !strings.Contains(out, "ACK "+r.base.String()) {
		t.Errorf("incremental fetch: %+v, output %q", stats, out)
	}

	// The peeled commit of an advertised annotated tag may be wanted.
	if _, out, err := r.upload(t, "want "+r.base.String()+"\n", "", "done\n"); err != nil {
		t.Errorf("want of a tag's peeled commit: %v (%q)", err, out)
	}
}

// TestUploadPackRefusesUnadvertised: a client may only want what was
// advertised. Otherwise anyone who learns an object id could fetch commits
// that only hidden refs (mirror staging, deleted branches still in the
// object store) reach.
func TestUploadPackRefusesUnadvertised(t *testing.T) {
	r := newServerRepo(t)
	unknown := plumbing.NewHash(strings.Repeat("ab", 20))
	for _, tc := range []struct {
		name  string
		wants []plumbing.Hash
		bad   plumbing.Hash
	}{
		{"non-tip commit", []plumbing.Hash{r.tip, r.root}, r.root},
		{"hidden ref tip", []plumbing.Hash{r.hidden}, r.hidden},
		{"hidden after a good want", []plumbing.Hash{r.tip, r.hidden}, r.hidden},
		{"unknown object", []plumbing.Hash{unknown}, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lines []string
			for i, w := range tc.wants {
				l := "want " + w.String()
				if i == 0 {
					l += " side-band-64k"
				}
				lines = append(lines, l+"\n")
			}
			lines = append(lines, "", "done\n")
			stats, out, err := r.upload(t, lines...)
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("err = %v, want a protocol error", err)
			}
			if want := fmt.Sprintf("ERR upload-pack: not our ref %s", tc.bad); !strings.Contains(out, want) {
				t.Errorf("output lacks %q: %q", want, out)
			}
			if strings.Contains(out, "PACK") || stats.Objects != 0 {
				t.Errorf("objects were sent: %+v", stats)
			}
		})
	}
}

// TestUploadPackRefusesShallowAndPartial: shallow and partial clones aren't
// supported, so such a request ends with a clear ERR rather than a full
// pack the client didn't ask for.
func TestUploadPackRefusesShallowAndPartial(t *testing.T) {
	r := newServerRepo(t)
	want := "want " + r.tip.String() + " side-band-64k\n"
	for _, tc := range []struct {
		name, line, msg string
	}{
		{"deepen", "deepen 1\n", "ERR shallow clones are not supported"},
		{"deepen-since", "deepen-since 1000\n", "ERR shallow clones are not supported"},
		{"shallow", "shallow " + r.base.String() + "\n", "ERR shallow clones are not supported"},
		{"filter", "filter blob:none\n", "ERR partial clones are not supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stats, out, err := r.upload(t, want, tc.line, "", "done\n")
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("err = %v, want a protocol error", err)
			}
			if !strings.Contains(out, tc.msg) {
				t.Errorf("output lacks %q: %q", tc.msg, out)
			}
			if strings.Contains(out, "PACK") || stats.Objects != 0 {
				t.Errorf("objects were sent: %+v", stats)
			}
		})
	}
}
