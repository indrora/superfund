package mirror

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"testing"

	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/indrora/superfund/internal/config"
)

// writeFile writes data to a new file in a temp dir and returns its path.
func writeFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// wantToken checks that a is HTTP basic auth carrying tok as the password.
func wantToken(t *testing.T, a any, err error, tok string) {
	t.Helper()
	if err != nil {
		t.Fatalf("Auth: %v", err)
	}
	b, ok := a.(*githttp.BasicAuth)
	if !ok || b.Username != tokenUser || b.Password != tok {
		t.Fatalf("auth = %#v, want basic auth %s:%s", a, tokenUser, tok)
	}
}

func TestAuthToken(t *testing.T) {
	// Surrounding whitespace (a trailing newline, typically) is not part
	// of the token.
	t.Setenv("SF_TEST_MIRROR_TOKEN", " from-env\n")
	a, err := Auth(config.MirrorConfig{AuthTokenEnv: "SF_TEST_MIRROR_TOKEN"})
	wantToken(t, a, err, "from-env")

	f := writeFile(t, "token", []byte("from-file\r\n"))
	a, err = Auth(config.MirrorConfig{AuthTokenFile: f})
	wantToken(t, a, err, "from-file")

	// A missing or blank secret is an error, never a silent fall back to
	// anonymous access.
	t.Setenv("SF_TEST_MIRROR_BLANK", "  \n")
	blank := writeFile(t, "blank", []byte("\n\t\n"))
	for _, m := range []config.MirrorConfig{
		{AuthTokenEnv: "SF_TEST_MIRROR_BLANK"},
		{AuthTokenEnv: "SF_TEST_MIRROR_UNSET_" + t.Name()},
		{AuthTokenFile: blank},
		{AuthTokenFile: filepath.Join(t.TempDir(), "missing")},
	} {
		if a, err := Auth(m); err == nil {
			t.Errorf("Auth(%+v) = %#v, want an error", m, a)
		}
	}

	// No credentials configured: anonymous.
	if a, err := Auth(config.MirrorConfig{Upstream: "https://example.com/x.git"}); a != nil || err != nil {
		t.Errorf("anonymous: %#v, %v", a, err)
	}
}

// TestAuthTokenFileSize checks that a token file at the limit is read whole
// and one past it is refused rather than silently cut short.
func TestAuthTokenFileSize(t *testing.T) {
	big := make([]byte, maxTokenFile)
	for i := range big {
		big[i] = 'a' + byte(i%26)
	}
	a, err := Auth(config.MirrorConfig{AuthTokenFile: writeFile(t, "full", big)})
	wantToken(t, a, err, string(big))

	over := append(big, 'z')
	if a, err := Auth(config.MirrorConfig{AuthTokenFile: writeFile(t, "over", over)}); err == nil {
		t.Fatalf("oversized token file: got %T, want an error", a)
	}
}

func TestAuthSSHRefusesUnknownHosts(t *testing.T) {
	_, clientKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(clientKey, "")
	if err != nil {
		t.Fatal(err)
	}
	keyFile := writeFile(t, "id_ed25519", pem.EncodeToMemory(block))

	hostKey := func() ssh.PublicKey {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		k, err := ssh.NewPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	known := hostKey()
	knownHosts := writeFile(t, "known_hosts", []byte(knownhosts.Line([]string{"git.example"}, known)+"\n"))

	m := config.MirrorConfig{Upstream: "git+ssh://alice@git.example/x.git", SSHKey: keyFile, SSHKnownHosts: knownHosts}
	a, err := Auth(m)
	if err != nil {
		t.Fatalf("Auth: %v", err)
	}
	keys, ok := a.(*gitssh.PublicKeys)
	if !ok {
		t.Fatalf("auth = %T, want ssh public keys", a)
	}
	if keys.User != "alice" {
		t.Errorf("user = %q, want the one from the URL", keys.User)
	}
	if keys.HostKeyCallback == nil {
		t.Fatal("no host key callback: any host would be trusted")
	}
	addr := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 22}
	if err := keys.HostKeyCallback("git.example:22", addr, known); err != nil {
		t.Errorf("known host refused: %v", err)
	}
	// No trust on first use: a host not in known_hosts is refused, and so
	// is a known host presenting a different key.
	if err := keys.HostKeyCallback("other.example:22", addr, known); err == nil {
		t.Error("unknown host accepted")
	}
	if err := keys.HostKeyCallback("git.example:22", addr, hostKey()); err == nil {
		t.Error("known host with a changed key accepted")
	}

	// Without a user in the URL, "git" is used.
	m.Upstream = "git+ssh://git.example/x.git"
	if a, err := Auth(m); err != nil || a.(*gitssh.PublicKeys).User != "git" {
		t.Errorf("default user: %#v, %v", a, err)
	}
	// A key without known_hosts is refused rather than trusting anything.
	m.SSHKnownHosts = ""
	if _, err := Auth(m); err == nil {
		t.Error("ssh_key without ssh_known_hosts accepted")
	}
}
