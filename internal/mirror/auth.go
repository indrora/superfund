package mirror

import (
	"errors"
	"fmt"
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
		f, err := os.Open(m.AuthTokenFile)
		if err != nil {
			return nil, fmt.Errorf("token file: %w", err)
		}
		defer f.Close()
		buf := make([]byte, maxTokenFile)
		n, _ := f.Read(buf)
		tok := strings.TrimSpace(string(buf[:n]))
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
