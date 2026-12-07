package web

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"golang.org/x/crypto/ssh"

	"github.com/indrora/superfund/internal/repo"
)

// trustedSigner is "registered on the server" in web tests; testTrust is
// the fixture's TrustedKey.
var trustedSigner = newSigner()

func newSigner() ssh.Signer {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		panic(err)
	}
	return s
}

func testTrust(pub ssh.PublicKey) (string, bool) {
	if bytes.Equal(pub.Marshal(), trustedSigner.PublicKey().Marshal()) {
		return "alice@laptop", true
	}
	return "", false
}

// sshSign makes a git SSH signature (PROTOCOL.sshsig, namespace "git") of
// payload. internal/sigs is tested against real git; this is only to drive
// the pages.
func sshSign(t *testing.T, s ssh.Signer, payload []byte) string {
	t.Helper()
	str := func(b *bytes.Buffer, v []byte) {
		_ = binary.Write(b, binary.BigEndian, uint32(len(v)))
		b.Write(v)
	}
	h := sha512.Sum512(payload)
	var signed bytes.Buffer
	signed.WriteString("SSHSIG")
	for _, f := range [][]byte{[]byte("git"), nil, []byte("sha512"), h[:]} {
		str(&signed, f)
	}
	sig, err := s.Sign(rand.Reader, signed.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	blob := append([]byte("SSHSIG"), ssh.Marshal(struct {
		Version       uint32
		PublicKey     []byte
		Namespace     string
		Reserved      string
		HashAlgorithm string
		Signature     []byte
	}{1, s.PublicKey().Marshal(), "git", "", "sha512", ssh.Marshal(sig)})...)
	enc := base64.StdEncoding.EncodeToString(blob)
	var lines []string
	for len(enc) > 70 {
		lines, enc = append(lines, enc[:70]), enc[70:]
	}
	lines = append(lines, enc)
	return "-----BEGIN SSH SIGNATURE-----\n" + strings.Join(lines, "\n") + "\n-----END SSH SIGNATURE-----\n"
}

// signedCommit stores a commit with message msg on parent, signed by s.
func signedCommit(t *testing.T, st storer.EncodedObjectStorer, tree plumbing.Hash, parent *plumbing.Hash, msg string, s ssh.Signer) plumbing.Hash {
	t.Helper()
	sig := object.Signature{Name: "Alice", Email: "alice@example.com", When: time.Now()}
	c := &object.Commit{Author: sig, Committer: sig, Message: msg, TreeHash: tree}
	if parent != nil {
		c.ParentHashes = []plumbing.Hash{*parent}
	}
	unsigned := &plumbing.MemoryObject{}
	if err := c.EncodeWithoutSignature(unsigned); err != nil {
		t.Fatal(err)
	}
	rd, _ := unsigned.Reader()
	payload, _ := io.ReadAll(rd)
	c.PGPSignature = sshSign(t, s, payload)
	obj := st.NewEncodedObject()
	if err := c.Encode(obj); err != nil {
		t.Fatal(err)
	}
	h, err := st.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestSignatures(t *testing.T) {
	f := newFixture(t)
	if _, err := f.repos.Create("signed", repo.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	r, err := f.repos.Open("signed")
	if err != nil {
		t.Fatal(err)
	}
	empty := object.Tree{}
	tobj := r.Storer.NewEncodedObject()
	_ = empty.Encode(tobj)
	tree, _ := r.Storer.SetEncodedObject(tobj)

	first := signedCommit(t, r.Storer, tree, nil, "Signed by a registered key", trustedSigner)
	second := signedCommit(t, r.Storer, tree, &first, "Signed by a stranger", newSigner())
	if err := r.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", second)); err != nil {
		t.Fatal(err)
	}

	_, list := f.get(t, "/repo/signed/commits")
	expect(t, list, `class="sig verified"`, `class="sig unverified"`, "alice@laptop")

	_, page := f.get(t, "/repo/signed/commit/"+first.String())
	// html/template writes "+" as "&#43;", and a random key's base64
	// fingerprint has one about half the time.
	fp := strings.ReplaceAll(ssh.FingerprintSHA256(trustedSigner.PublicKey()), "+", "&#43;")
	expect(t, page, `<details class="sig verified">`, "signed with a verified signature", "alice@laptop", fp)
	_, page = f.get(t, "/repo/signed/commit/"+second.String())
	expect(t, page, `<details class="sig unverified">`, "couldn't be verified", "isn&#39;t registered on this server")

	// Unsigned commits (the demo repo) show no badge at all.
	_, demo := f.get(t, "/repo/demo/commits")
	reject(t, demo, `class="sig `)
}
