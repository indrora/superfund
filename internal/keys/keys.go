// Package keys parses authorized_keys-format files and keeps the server's set
// of push keys in sync with the keyfile on disk (DESIGN.md §6.1, §15).
//
// Keys are identified by their SHA256 fingerprint ("SHA256:..."), the same
// form `ssh-keygen -lf` prints. Options before the key type
// (`command="..."`, `restrict`, ...) are accepted but ignored: Superfund only
// cares who a key is, not what OpenSSH would let it do.
package keys

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"
)

var (
	// ErrExists is returned when adding a key whose fingerprint is present.
	ErrExists = errors.New("key already present")
	// ErrNotFound is returned when removing a fingerprint that isn't present.
	ErrNotFound = errors.New("key not found")
)

// Key is one parsed public key.
type Key struct {
	Pub         ssh.PublicKey
	Fingerprint string // "SHA256:..."
	Comment     string
}

// Name is what logs and the web UI show for a key: its comment, or a short
// fingerprint when there is no comment.
func (k Key) Name() string {
	if c := strings.TrimSpace(k.Comment); c != "" {
		return c
	}
	return ShortFingerprint(k.Fingerprint)
}

// AuthorizedLine renders the key as a canonical authorized_keys line (no
// options, comment kept).
func (k Key) AuthorizedLine() string {
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k.Pub)))
	if k.Comment != "" {
		line += " " + k.Comment
	}
	return line
}

// Fingerprint returns the SHA256 fingerprint of pub.
func Fingerprint(pub ssh.PublicKey) string {
	if pub == nil {
		return ""
	}
	return ssh.FingerprintSHA256(pub)
}

// ShortFingerprint trims a "SHA256:..." fingerprint to 12 characters of hash,
// which is plenty to tell keys apart in a list.
func ShortFingerprint(fp string) string {
	h := strings.TrimPrefix(fp, "SHA256:")
	if len(h) > 12 {
		h = h[:12]
	}
	return "SHA256:" + h
}

// ParseLine parses a single authorized_keys line.
func ParseLine(line string) (Key, error) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return Key{}, errors.New("empty line or comment")
	}
	if strings.ContainsAny(line, "\r\n") {
		return Key{}, errors.New("key must be a single line")
	}
	pub, comment, _, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return Key{}, err
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return Key{}, errors.New("trailing data after key")
	}
	return Key{Pub: pub, Fingerprint: Fingerprint(pub), Comment: strings.TrimSpace(comment)}, nil
}

// Parse parses authorized_keys data strictly: blank lines and '#' comments are
// skipped, and any other line that isn't a valid key is an error naming its
// line number. Callers that gate access on the result should fail closed.
func Parse(data []byte) ([]Key, error) {
	var out []Key
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20) // allow very long RSA lines
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, err := ParseLine(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		out = append(out, k)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Set is an immutable set of keys indexed by fingerprint. A nil *Set is a
// valid empty set.
type Set struct {
	byFP  map[string]Key
	order []string // first-seen order, for stable listing
}

// NewSet builds a set. Duplicate fingerprints keep the first occurrence.
func NewSet(ks []Key) *Set {
	s := &Set{byFP: make(map[string]Key, len(ks))}
	for _, k := range ks {
		if _, dup := s.byFP[k.Fingerprint]; dup {
			continue
		}
		s.byFP[k.Fingerprint] = k
		s.order = append(s.order, k.Fingerprint)
	}
	return s
}

// SetFromLines parses each string as one authorized_keys line (used for
// server.admin_keys).
func SetFromLines(lines []string) (*Set, error) {
	ks := make([]Key, 0, len(lines))
	for i, l := range lines {
		k, err := ParseLine(l)
		if err != nil {
			return nil, fmt.Errorf("key %d: %w", i, err)
		}
		ks = append(ks, k)
	}
	return NewSet(ks), nil
}

// Lookup returns the key in s matching pub.
func (s *Set) Lookup(pub ssh.PublicKey) (Key, bool) {
	if s == nil || pub == nil {
		return Key{}, false
	}
	k, ok := s.byFP[Fingerprint(pub)]
	return k, ok
}

// Has reports whether fingerprint fp is in s.
func (s *Set) Has(fp string) bool {
	if s == nil {
		return false
	}
	_, ok := s.byFP[fp]
	return ok
}

// Len returns the number of keys.
func (s *Set) Len() int {
	if s == nil {
		return 0
	}
	return len(s.order)
}

// Keys returns the keys in first-seen order.
func (s *Set) Keys() []Key {
	if s == nil {
		return nil
	}
	out := make([]Key, 0, len(s.order))
	for _, fp := range s.order {
		out = append(out, s.byFP[fp])
	}
	return out
}

// Fingerprints returns the fingerprints in first-seen order.
func (s *Set) Fingerprints() []string {
	if s == nil {
		return nil
	}
	return slices.Clone(s.order)
}
