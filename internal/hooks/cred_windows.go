//go:build windows

package hooks

import "github.com/indrora/superfund/internal/config"

// resolveCredential: Windows has no privilege drop (§9.4, decided). Hooks
// run as the service account; say so loudly.
func resolveCredential(config.HooksConfig) (*Credential, string, error) {
	return nil, "hooks run as the server's own account on Windows (no privilege drop); server.hooks.user/group are ignored", nil
}
