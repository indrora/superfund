package repo

import (
	"fmt"
	"time"

	"github.com/indrora/superfund/internal/config"
)

// Visibility controls where a repo shows up on the web (DESIGN.md §2).
type Visibility string

const (
	// Public repos are listed, searchable globally, and in the global log.
	Public Visibility = "public"
	// Unlisted repos are hidden from the index, global search and (by
	// default) the global log, but direct URLs and clones still work.
	Unlisted Visibility = "unlisted"
)

// ParseVisibility validates a visibility string.
func ParseVisibility(s string) (Visibility, error) {
	switch v := Visibility(s); v {
	case Public, Unlisted:
		return v, nil
	}
	return "", fmt.Errorf("visibility must be %q or %q, not %q", Public, Unlisted, s)
}

// HookOverrides are per-repo hook settings (functl repo hooks). Nil fields
// fall back to the global [server.hooks] values.
type HookOverrides struct {
	Enabled   *bool            `json:"enabled,omitempty"`
	Timeout   *config.Duration `json:"timeout,omitempty"`
	MaxOutput *config.Size     `json:"max_output,omitempty"`
}

// Meta is a repo's metadata, stored at meta/repo/<name>. The git repo itself
// is the authority for refs and HEAD; Meta only holds what git can't.
type Meta struct {
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	Visibility  Visibility    `json:"visibility"`
	Locked      bool          `json:"locked,omitempty"`
	Mirror      bool          `json:"mirror,omitempty"`
	GlobalLog   *bool         `json:"global_log,omitempty"` // nil = default for visibility
	Created     time.Time     `json:"created"`
	Hooks       HookOverrides `json:"hooks,omitzero"`
}

// ShowInGlobalLog is the effective global_log setting (§12.2): explicit if
// set, otherwise on for public repos and off for unlisted ones.
func (m Meta) ShowInGlobalLog() bool {
	if m.GlobalLog != nil {
		return *m.GlobalLog
	}
	return m.Visibility != Unlisted
}

// TrashEntry records a soft-deleted repo (functl repo delete).
type TrashEntry struct {
	ID        string    `json:"id"` // "<name>-<unix seconds>", also the dir name
	Name      string    `json:"name"`
	DeletedAt time.Time `json:"deleted_at"`
	By        string    `json:"by,omitempty"`
	Meta      Meta      `json:"meta"`
}
