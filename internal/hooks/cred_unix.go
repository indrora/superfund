//go:build unix

package hooks

import (
	"fmt"
	"os"
	"os/user"
	"strconv"

	"github.com/indrora/superfund/internal/config"
)

// resolveCredential decides who hooks run as (§9.4). It returns a nil
// credential when no switch is needed, a warning worth logging, or an error
// when the configured user can't be honored — which must stop the server
// rather than quietly run hooks as someone else.
func resolveCredential(cfg config.HooksConfig) (*Credential, string, error) {
	if cfg.User == "" {
		return nil, "server.hooks.user is empty; hooks run as the server's own user", nil
	}
	u, err := user.Lookup(cfg.User)
	if err != nil {
		return nil, "", fmt.Errorf("server.hooks.user %q: %w", cfg.User, err)
	}
	gidStr := u.Gid
	if cfg.Group != "" {
		g, err := user.LookupGroup(cfg.Group)
		if err != nil {
			return nil, "", fmt.Errorf("server.hooks.group %q: %w", cfg.Group, err)
		}
		gidStr = g.Gid
	}
	uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
	gid, err2 := strconv.ParseUint(gidStr, 10, 32)
	if err1 != nil || err2 != nil {
		return nil, "", fmt.Errorf("server.hooks.user %q: non-numeric uid/gid %s/%s", cfg.User, u.Uid, gidStr)
	}

	euid, egid := os.Geteuid(), os.Getegid()
	switch {
	case euid == 0:
		warn := ""
		if uid == 0 {
			warn = "server.hooks.user is root; hooks run with full privileges"
		}
		return &Credential{User: cfg.User, UID: uint32(uid), GID: uint32(gid)}, warn, nil
	case uint64(euid) == uid && uint64(egid) == gid:
		return nil, fmt.Sprintf("server.hooks.user %q is the server's own user; hooks run without a privilege drop", cfg.User), nil
	default:
		return nil, "", fmt.Errorf("hooks would run as %s (uid %d, gid %d) but the server runs as uid %d, gid %d "+
			"and can't switch; run the server as root, or set server.hooks.user/group to the server's own user",
			cfg.User, uid, gid, euid, egid)
	}
}
