package sigs

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"golang.org/x/crypto/ssh"
)

func run(t *testing.T, dir string, env []string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Skipf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

func need(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
}

var gitEnv = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
	"GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.com"}

func TestSSHSignatures(t *testing.T) {
	need(t, "git", "ssh-keygen")
	dir := t.TempDir()
	key := filepath.Join(dir, "signing")
	run(t, dir, nil, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "alice@laptop", "-f", key)
	pubLine, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	trusted, _, _, _, err := ssh.ParseAuthorizedKey(pubLine)
	if err != nil {
		t.Fatal(err)
	}
	trust := func(pub ssh.PublicKey) (string, bool) {
		if bytes.Equal(pub.Marshal(), trusted.Marshal()) {
			return "alice@laptop", true
		}
		return "", false
	}
	distrust := func(ssh.PublicKey) (string, bool) { return "", false }

	repoDir := filepath.Join(dir, "r")
	sign := []string{"-c", "gpg.format=ssh", "-c", "user.signingkey=" + filepath.ToSlash(key)}
	run(t, dir, gitEnv, "git", "init", "-q", "-b", "main", repoDir)
	run(t, repoDir, gitEnv, "git", "commit", "-q", "--allow-empty", "-m", "unsigned")
	run(t, repoDir, gitEnv, "git", append(sign, "commit", "-q", "-S", "--allow-empty", "-m", "signed\n\nwith a body")...)
	run(t, repoDir, gitEnv, "git", append(sign, "tag", "-s", "v1", "-m", "release v1")...)

	r, err := git.PlainOpen(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := r.Head()
	c, err := r.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}

	info := Commit(c, trust)
	if info == nil || info.Status != Verified || info.Kind != KindSSH || info.Signer != "alice@laptop" ||
		info.Fingerprint != ssh.FingerprintSHA256(trusted) || info.Label() != "Verified" {
		t.Fatalf("trusted: %+v", info)
	}
	if info := Commit(c, distrust); info == nil || info.Status != Unverified || info.Label() != "Unverified" {
		t.Errorf("untrusted: %+v", info)
	}

	// Tampering with anything signed breaks it.
	forged := *c
	forged.Message = "signed\n\nwith a different body"
	if info := Commit(&forged, trust); info == nil || info.Status != Bad {
		t.Errorf("tampered message: %+v", info)
	}
	forged = *c
	forged.Author.Email = "mallory@example.com"
	if info := Commit(&forged, trust); info == nil || info.Status != Bad {
		t.Errorf("tampered author: %+v", info)
	}

	// A signature made for another purpose (ssh-keygen's "file" namespace)
	// isn't a commit signature, even from a trusted key. Check the reason:
	// it would be Bad anyway, as it signs other data.
	data := filepath.Join(dir, "data")
	if err := os.WriteFile(data, []byte("anything"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, dir, nil, "ssh-keygen", "-q", "-Y", "sign", "-f", key, "-n", "file", data)
	fileSig, err := os.ReadFile(data + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	forged = *c
	forged.PGPSignature = string(fileSig)
	if info := Commit(&forged, trust); info == nil || info.Status != Bad || !strings.Contains(info.Detail, "namespace") {
		t.Errorf("wrong namespace: %+v", info)
	}

	parent, _ := c.Parent(0)
	if info := Commit(parent, trust); info != nil {
		t.Errorf("unsigned commit: %+v", info)
	}

	ref, err := r.Tag("v1")
	if err != nil {
		t.Fatal(err)
	}
	tag, err := r.TagObject(ref.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if info := Tag(tag, trust); info == nil || info.Status != Verified {
		t.Errorf("tag: %+v", info)
	}
}

func TestGPGSignature(t *testing.T) {
	need(t, "git", "gpg")
	dir := t.TempDir()
	home := filepath.Join(dir, "gnupg")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	env := append([]string{"GNUPGHOME=" + msysPath(home)}, gitEnv...) // msys gpg misreads backslashes
	run(t, dir, env, "gpg", "--batch", "--pinentry-mode", "loopback", "--passphrase", "", "--quick-gen-key", "Test <t@example.com>", "ed25519", "sign", "never")
	t.Cleanup(func() { _ = exec.Command("gpgconf", "--homedir", msysPath(home), "--kill", "gpg-agent").Run() })
	repoDir := filepath.Join(dir, "r")
	run(t, dir, env, "git", "init", "-q", "-b", "main", repoDir)
	run(t, repoDir, env, "git", "-c", "user.signingkey=t@example.com", "commit", "-q", "-S", "--allow-empty", "-m", "gpg signed")

	r, err := git.PlainOpen(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := r.Head()
	c, _ := r.CommitObject(head.Hash())
	info := Commit(c, nil)
	if info == nil || info.Kind != KindPGP || info.Status != Unverified || info.KeyID == "" {
		t.Fatalf("gpg: %+v", info)
	}
	// The key ID matches the key gpg made.
	out := run(t, dir, env, "gpg", "--batch", "--with-colons", "--list-keys", "t@example.com")
	if !strings.Contains(out, info.KeyID) && !strings.Contains(out, info.KeyID[len(info.KeyID)-16:]) {
		t.Errorf("key ID %s not in\n%s", info.KeyID, out)
	}
}

func TestMalformed(t *testing.T) {
	c := &object.Commit{Message: "x", PGPSignature: "-----BEGIN SSH SIGNATURE-----\nnot base64!\n-----END SSH SIGNATURE-----"}
	if info := Commit(c, nil); info == nil || info.Status != Bad {
		t.Errorf("garbage ssh: %+v", info)
	}
	c.PGPSignature = "-----BEGIN PGP SIGNATURE-----\n\nAAAA\n-----END PGP SIGNATURE-----"
	if info := Commit(c, nil); info == nil || info.Status != Bad {
		t.Errorf("garbage pgp: %+v", info)
	}
	c.PGPSignature = "something else"
	if info := Commit(c, nil); info == nil || info.Status != Unverified || info.Kind != KindUnknown {
		t.Errorf("unknown: %+v", info)
	}
	var nilInfo *Info
	if nilInfo.Label() != "" {
		t.Error("nil label")
	}
}

// msysPath turns C:\x\y into /c/x/y, the only absolute form Git for
// Windows' msys gpg understands; other paths pass through.
func msysPath(p string) string {
	if runtime.GOOS != "windows" || len(p) < 2 || p[1] != ':' {
		return p
	}
	return "/" + strings.ToLower(p[:1]) + filepath.ToSlash(p[2:])
}
