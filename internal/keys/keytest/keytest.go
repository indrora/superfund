// Package keytest makes SSH keys for tests. It imports nothing from this
// module, so any package's tests (keys' own included) can use it.
package keytest

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// Key is a freshly generated ed25519 key.
type Key struct {
	Public  ssh.PublicKey
	Private ed25519.PrivateKey
	Line    string // authorized_keys form: "ssh-ed25519 AAAA... comment"
}

// New generates an ed25519 key. Line ends in " "+comment, or has no comment
// field at all when comment is "".
func New(t testing.TB, comment string) Key {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
	if comment != "" {
		line += " " + comment
	}
	return Key{Public: sp, Private: priv, Line: line}
}
