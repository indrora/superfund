// Package sigs inspects and verifies signatures on git commits and tags.
//
// SSH signatures (gpg.format=ssh) are verified for real: the signature must
// be valid over the object and made by a key the caller trusts (the server's
// keys file and admin keys). PGP and X.509 signatures are parsed for their
// key ID but can't be verified, since the server keeps no keyring; they're
// reported as "unverified", never as "verified".
package sigs

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"golang.org/x/crypto/ssh"
)

// Kinds of signature.
const (
	KindSSH     = "ssh"
	KindPGP     = "pgp"
	KindX509    = "x509"
	KindUnknown = "unknown"
)

// Statuses.
const (
	// Verified: valid over this object, by a key this server trusts.
	Verified = "verified"
	// Unverified: well-formed, but the signer can't be confirmed (unknown
	// key, or a kind the server can't check).
	Unverified = "unverified"
	// Bad: the signature doesn't match the object, or can't be parsed.
	Bad = "bad"
)

// Info describes one signature. A nil *Info means "not signed".
type Info struct {
	Kind        string
	Status      string
	Signer      string // name of the trusted key, if verified
	Fingerprint string // SSH key fingerprint ("SHA256:…")
	KeyID       string // PGP issuer key ID / fingerprint, hex
	Detail      string // one line explaining the status
}

// Label is the badge text.
func (i *Info) Label() string {
	if i == nil {
		return ""
	}
	switch i.Status {
	case Verified:
		return "Verified"
	case Bad:
		return "Bad signature"
	default:
		// As GitHub and GitLab say it: signed, but not by anyone we know.
		return "Unverified"
	}
}

// KindName is a human name for the kind.
func (i *Info) KindName() string {
	switch i.Kind {
	case KindSSH:
		return "SSH"
	case KindPGP:
		return "GPG"
	case KindX509:
		return "X.509"
	}
	return "Unknown"
}

// Trust maps an SSH public key to the name of a trusted key, or reports
// that it isn't trusted.
type Trust func(pub ssh.PublicKey) (name string, ok bool)

// Commit checks c's signature. It returns nil for an unsigned commit.
func Commit(c *object.Commit, trust Trust) *Info {
	if c == nil || strings.TrimSpace(c.PGPSignature) == "" {
		return nil
	}
	obj := &plumbing.MemoryObject{}
	if err := c.EncodeWithoutSignature(obj); err != nil {
		return &Info{Kind: KindUnknown, Status: Bad, Detail: "can't re-encode the commit: " + err.Error()}
	}
	return check(c.PGPSignature, obj, trust)
}

// Tag checks an annotated tag's signature. It returns nil if unsigned.
func Tag(t *object.Tag, trust Trust) *Info {
	if t == nil || strings.TrimSpace(t.PGPSignature) == "" {
		return nil
	}
	obj := &plumbing.MemoryObject{}
	if err := t.EncodeWithoutSignature(obj); err != nil {
		return &Info{Kind: KindUnknown, Status: Bad, Detail: "can't re-encode the tag: " + err.Error()}
	}
	return check(t.PGPSignature, obj, trust)
}

func check(sig string, obj *plumbing.MemoryObject, trust Trust) *Info {
	rd, err := obj.Reader()
	if err != nil {
		return &Info{Kind: KindUnknown, Status: Bad, Detail: err.Error()}
	}
	payload, err := io.ReadAll(rd)
	if err != nil {
		return &Info{Kind: KindUnknown, Status: Bad, Detail: err.Error()}
	}
	s := strings.TrimSpace(sig)
	switch {
	case strings.HasPrefix(s, "-----BEGIN SSH SIGNATURE-----"):
		return checkSSH(s, payload, trust)
	case strings.HasPrefix(s, "-----BEGIN PGP SIGNATURE-----"):
		return inspectPGP(s)
	case strings.HasPrefix(s, "-----BEGIN SIGNED MESSAGE-----"):
		return &Info{Kind: KindX509, Status: Unverified, Detail: "X.509 (gpgsm) signatures can't be checked by this server"}
	}
	return &Info{Kind: KindUnknown, Status: Unverified, Detail: "unrecognized signature format"}
}

// --- SSH (PROTOCOL.sshsig) ---

const sshsigMagic = "SSHSIG"

// gitNamespace is the namespace git signs commits and tags in.
const gitNamespace = "git"

// sshsigBlob is the signature blob after the magic preamble.
type sshsigBlob struct {
	Version       uint32
	PublicKey     []byte
	Namespace     string
	Reserved      string
	HashAlgorithm string
	Signature     []byte
}

func checkSSH(armored string, payload []byte, trust Trust) *Info {
	info := &Info{Kind: KindSSH, Status: Bad}
	raw, err := dearmorSSH(armored)
	if err != nil {
		info.Detail = err.Error()
		return info
	}
	if !bytes.HasPrefix(raw, []byte(sshsigMagic)) {
		info.Detail = "not an SSHSIG blob"
		return info
	}
	var blob sshsigBlob
	if err := ssh.Unmarshal(raw[len(sshsigMagic):], &blob); err != nil {
		info.Detail = "malformed SSH signature: " + err.Error()
		return info
	}
	if blob.Version != 1 {
		info.Detail = fmt.Sprintf("unsupported SSH signature version %d", blob.Version)
		return info
	}
	pub, err := ssh.ParsePublicKey(blob.PublicKey)
	if err != nil {
		info.Detail = "bad public key in signature: " + err.Error()
		return info
	}
	info.Fingerprint = ssh.FingerprintSHA256(pub)
	if blob.Namespace != gitNamespace {
		info.Detail = fmt.Sprintf("signed for namespace %q, not %q", blob.Namespace, gitNamespace)
		return info
	}
	var digest []byte
	switch blob.HashAlgorithm {
	case "sha512":
		h := sha512.Sum512(payload)
		digest = h[:]
	case "sha256":
		h := sha256.Sum256(payload)
		digest = h[:]
	default:
		info.Detail = fmt.Sprintf("unsupported hash algorithm %q", blob.HashAlgorithm)
		return info
	}
	var sig ssh.Signature
	if err := ssh.Unmarshal(blob.Signature, &sig); err != nil {
		info.Detail = "malformed signature: " + err.Error()
		return info
	}
	// The signed data is the magic, then namespace, reserved, hash
	// algorithm and the message digest, each as an SSH string.
	var signed bytes.Buffer
	signed.WriteString(sshsigMagic)
	for _, f := range [][]byte{[]byte(blob.Namespace), []byte(blob.Reserved), []byte(blob.HashAlgorithm), digest} {
		writeString(&signed, f)
	}
	if err := pub.Verify(signed.Bytes(), &sig); err != nil {
		info.Detail = "the signature doesn't match this commit"
		return info
	}
	if trust != nil {
		if name, ok := trust(pub); ok {
			info.Status, info.Signer = Verified, name
			info.Detail = "signed with " + name + ", a key registered on this server"
			return info
		}
	}
	info.Status = Unverified
	info.Detail = "valid signature, but the key isn't registered on this server"
	return info
}

func writeString(b *bytes.Buffer, s []byte) {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(s)))
	b.Write(n[:])
	b.Write(s)
}

func dearmorSSH(s string) ([]byte, error) {
	const begin, end = "-----BEGIN SSH SIGNATURE-----", "-----END SSH SIGNATURE-----"
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, begin) || !strings.HasSuffix(s, end) {
		return nil, errors.New("malformed SSH signature armor")
	}
	body := strings.Join(strings.Fields(s[len(begin):len(s)-len(end)]), "")
	raw, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		return nil, fmt.Errorf("malformed SSH signature: %w", err)
	}
	return raw, nil
}

// --- PGP ---

// inspectPGP reads the issuer from a PGP signature. It can't verify it: the
// server has no keyring.
func inspectPGP(armored string) *Info {
	info := &Info{Kind: KindPGP, Status: Unverified, Detail: "GPG signatures can't be verified by this server (it keeps no keyring)"}
	block, err := armor.Decode(strings.NewReader(armored))
	if err != nil {
		info.Status, info.Detail = Bad, "malformed GPG signature armor"
		return info
	}
	p, err := packet.Read(block.Body)
	if err != nil {
		info.Status, info.Detail = Bad, "malformed GPG signature"
		return info
	}
	sig, ok := p.(*packet.Signature)
	if !ok {
		info.Status, info.Detail = Bad, "GPG armor holds no signature"
		return info
	}
	switch {
	case len(sig.IssuerFingerprint) > 0:
		info.KeyID = strings.ToUpper(fmt.Sprintf("%x", sig.IssuerFingerprint))
	case sig.IssuerKeyId != nil:
		info.KeyID = strings.ToUpper(fmt.Sprintf("%016x", *sig.IssuerKeyId))
	}
	return info
}
