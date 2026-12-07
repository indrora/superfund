package repo

import (
	"crypto/rand"
	"errors"
	"fmt"
	"time"
	"unicode"
	"unicode/utf8"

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

// MaxDescription is the longest description accepted, in characters.
const MaxDescription = 500

// ValidateDescription refuses descriptions that can't be shown safely: they
// end up in admins' terminals (functl) and in web pages and titles, so only
// one line of printable, valid UTF-8 is allowed. Control characters would
// let whoever sets a description drive an admin's terminal with escape
// sequences; bidi controls would let it disguise what it says.
func ValidateDescription(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("description is not valid UTF-8")
	}
	if n := utf8.RuneCountInString(s); n > MaxDescription {
		return fmt.Errorf("description is %d characters, longer than %d", n, MaxDescription)
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return fmt.Errorf("description must be one line of printable text (found %U)", r)
		}
	}
	return nil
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
	// Instance is random, set when the repo is made and kept through
	// renames, trash and restore. It tells this repo from a later one that
	// reuses its name (SameRepo); Created alone can't, since the clock on
	// some systems only ticks every half millisecond. Repos made before it
	// existed have none.
	Instance string `json:"instance,omitempty"`
}

// newInstance returns a fresh Meta.Instance.
func newInstance() string { return rand.Text() }

// SameRepo reports whether o describes the same repository as m: not just
// the same name, but the same one, not deleted and made again in between.
// Long operations that let go of the repo lock (a push uploading its pack)
// check this when they take it back.
func (m Meta) SameRepo(o Meta) bool {
	return m.Name == o.Name && m.Instance == o.Instance && m.Created.Equal(o.Created)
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
