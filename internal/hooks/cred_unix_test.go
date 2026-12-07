//go:build unix

package hooks

import (
	"os"
	"os/user"
	"strings"
	"testing"
	"time"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
)

func TestResolveCredential(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	// Our own user is always fine.
	if c, _, err := resolveCredential(config.HooksConfig{User: me.Username}); err != nil || (os.Geteuid() != 0 && c != nil) {
		t.Errorf("own user: %+v %v", c, err)
	}
	if _, _, err := resolveCredential(config.HooksConfig{User: "no-such-user-superfund"}); err == nil {
		t.Error("unknown user accepted")
	}
	if os.Geteuid() != 0 {
		// Not root: another user can't be honored, and that must be an
		// error (startup fails), not a silent fallback.
		if _, err := user.Lookup("nobody"); err == nil {
			if _, _, err := resolveCredential(config.HooksConfig{User: "nobody"}); err == nil || !strings.Contains(err.Error(), "can't switch") {
				t.Errorf("nobody as non-root: %v", err)
			}
		}
	}
}

// TestPrivilegeDrop runs only as root: the hook must run as hooks.user.
func TestPrivilegeDrop(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skip(err)
	}
	f := newFixture(t, func(c *config.Config) { c.Server.Hooks.User, c.Server.Hooks.Group = "nobody", "" })
	// The hooks user must be able to reach the checkout under root/tmp.
	if err := os.Chmod(f.repos.Root(), 0o755); err != nil {
		t.Fatal(err)
	}
	for d := f.repos.Root(); d != "/" && d != "."; d = parentDir(d) {
		_ = os.Chmod(d, 0o755)
	}
	sha := f.commit("drop", "main", map[string]file{".superfund/post-push": exe("#!/bin/sh\necho uid=$(id -u) gid=$(id -g)\ntouch written && echo wrote\n")})
	f.push("drop", "main", sha)
	ev := f.wait(30 * time.Second)
	var d events.HookRunData
	if err := ev.Decode(&d); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(d.Output, "uid="+nobody.Uid+" ") || !strings.Contains(d.Output, "wrote") || d.Exit != 0 {
		t.Errorf("hook ran as the wrong user or couldn't write: %+v", d)
	}
}

func parentDir(p string) string {
	i := strings.LastIndexByte(strings.TrimRight(p, "/"), '/')
	if i <= 0 {
		return "/"
	}
	return p[:i]
}
