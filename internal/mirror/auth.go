package mirror

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/indrora/superfund/internal/config"
)

// tokenUser is the HTTP basic-auth user sent with a token. GitHub, GitLab
// and Gitea all accept any user name with a token as the password.
const tokenUser = "x-access-token"

// maxTokenFile bounds how much of a token file is read.
const maxTokenFile = 64 << 10

// Auth builds credentials for a mirror (§11.2 step 2). Secrets are read at
// sync time, so rotating a token file needs no reload, and they are never
// logged or put in errors. A nil method with a nil error means anonymous.
func Auth(m config.MirrorConfig) (transport.AuthMethod, error) {
	switch {
	case m.AuthTokenEnv != "":
		tok := strings.TrimSpace(os.Getenv(m.AuthTokenEnv))
		if tok == "" {
			return nil, fmt.Errorf("environment variable %s is empty or unset", m.AuthTokenEnv)
		}
		return &githttp.BasicAuth{Username: tokenUser, Password: tok}, nil

	case m.AuthTokenFile != "":
		raw, err := readTokenFile(m.AuthTokenFile)
		if err != nil {
			return nil, err
		}
		tok := strings.TrimSpace(string(raw))
		if tok == "" {
			return nil, fmt.Errorf("token file %s is empty", m.AuthTokenFile)
		}
		return &githttp.BasicAuth{Username: tokenUser, Password: tok}, nil

	case m.SSHKey != "":
		if m.SSHKnownHosts == "" {
			return nil, errors.New("ssh_key requires ssh_known_hosts") // config validation catches this too
		}
		user := "git"
		if u, err := url.Parse(strings.TrimPrefix(m.Upstream, "git+")); err == nil && u.User != nil && u.User.Username() != "" {
			user = u.User.Username()
		}
		keys, err := gitssh.NewPublicKeysFromFile(user, m.SSHKey, "")
		if err != nil {
			return nil, fmt.Errorf("ssh key: %w", err)
		}
		// Unknown hosts are refused: no trust on first use.
		cb, err := knownhosts.New(m.SSHKnownHosts)
		if err != nil {
			return nil, fmt.Errorf("ssh known_hosts: %w", err)
		}
		keys.HostKeyCallback = cb
		return keys, nil
	}
	return nil, nil
}

// readTokenFile reads a whole token file of at most maxTokenFile bytes. A
// single Read may stop short, and a file cut at the limit would send a
// truncated secret, so the file is read to EOF and an oversized one is an
// error. The error never quotes the file's contents.
func readTokenFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("token file: %w", err)
	}
	defer f.Close()
	// One byte past the limit tells "exactly at the limit" from "over it".
	raw, err := io.ReadAll(io.LimitReader(f, maxTokenFile+1))
	if err != nil {
		return nil, fmt.Errorf("token file %s: %w", path, err)
	}
	if len(raw) > maxTokenFile {
		return nil, fmt.Errorf("token file %s is larger than %d bytes", path, maxTokenFile)
	}
	return raw, nil
}
