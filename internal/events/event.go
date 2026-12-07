// Package events defines Superfund's event types, the in-process bus that fans
// them out, and the Badger-backed event log (DESIGN.md §3, §12).
//
// Anything that changes refs or server state publishes exactly one event. The
// bus records it in the event log first (synchronously, so accounting never
// depends on a slow subscriber), then hands it to subscribers such as the
// indexer and hook runner without blocking.
package events

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Event types (DESIGN.md §12.1).
const (
	TypePush = "push"

	TypeRepoCreate     = "repo.create"
	TypeRepoDelete     = "repo.delete"
	TypeRepoRestore    = "repo.restore"
	TypeRepoRename     = "repo.rename"
	TypeRepoLock       = "repo.lock"
	TypeRepoUnlock     = "repo.unlock"
	TypeRepoVisibility = "repo.visibility"
	TypeRepoSet        = "repo.set"

	TypeKeyAdd = "key.add"
	TypeKeyDel = "key.del"

	TypeMirrorAdd     = "mirror.add"
	TypeMirrorDel     = "mirror.del"
	TypeMirrorConvert = "mirror.convert"
	TypeMirrorSync    = "mirror.sync"

	TypeHookRun     = "hook.run"
	TypeHookSkipped = "hook.skipped"

	// TypeAdminPrefix covers functl actions not listed above ("admin.reindex",
	// "admin.gc", ...).
	TypeAdminPrefix = "admin."

	TypeAdminTrashPurge   = TypeAdminPrefix + "trash.purge" // functl, or automatic expiry
	TypeAdminReindex      = TypeAdminPrefix + "reindex"
	TypeAdminConfigReload = TypeAdminPrefix + "config.reload"
	TypeAdminCacheFlush   = TypeAdminPrefix + "cache.flush"
)

// globalTypes are written to the global log regardless of the repo's
// global_log setting (§12.2). Repo-scoped events of these types also go to the
// repo's own log.
var globalTypes = map[string]bool{
	TypeRepoCreate: true, TypeRepoDelete: true, TypeRepoRestore: true, TypeRepoRename: true,
	TypeRepoLock: true, TypeRepoUnlock: true, TypeRepoVisibility: true, TypeRepoSet: true,
	TypeKeyAdd: true, TypeKeyDel: true,
	TypeMirrorAdd: true, TypeMirrorDel: true, TypeMirrorConvert: true,
}

// IsGlobalType reports whether events of type typ always go to the global log.
func IsGlobalType(typ string) bool {
	return globalTypes[typ] || strings.HasPrefix(typ, TypeAdminPrefix)
}

// Actor is who caused an event. System events (mirror syncs, hook runs,
// startup reconciliation) have System set and no key.
type Actor struct {
	Name        string `json:"name,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	RemoteAddr  string `json:"remote_addr,omitempty"`
	System      bool   `json:"system,omitempty"`
}

// SystemActor is the actor for events Superfund causes on its own.
var SystemActor = Actor{Name: "superfund", System: true}

// Event is one entry in the event log.
type Event struct {
	ID     string          `json:"id"` // ULID, assigned when recorded
	Time   time.Time       `json:"time"`
	Type   string          `json:"type"`
	Repo   string          `json:"repo,omitempty"`
	Global bool            `json:"global,omitempty"` // always in the global log
	Actor  Actor           `json:"actor"`
	Data   json.RawMessage `json:"data,omitempty"`
}

// New builds an event, marshalling data (which may be nil) as its payload.
func New(typ, repo string, actor Actor, data any) (Event, error) {
	if typ == "" {
		return Event{}, fmt.Errorf("events: empty type")
	}
	ev := Event{Type: typ, Repo: repo, Actor: actor, Global: IsGlobalType(typ) || repo == ""}
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return Event{}, fmt.Errorf("events: marshal %s payload: %w", typ, err)
		}
		ev.Data = b
	}
	return ev, nil
}

// Decode unmarshals the payload into v.
func (e Event) Decode(v any) error {
	if len(e.Data) == 0 {
		return fmt.Errorf("events: %s event has no payload", e.Type)
	}
	return json.Unmarshal(e.Data, v)
}

// Ref update kinds in a push (§7.2 step 7).
const (
	KindCreate      = "create"
	KindDelete      = "delete"
	KindFastForward = "ff"
	KindForce       = "force"
	KindForceMaybe  = "force?" // ancestry check gave up on a huge history
)

// RefUpdate is one ref changed by a push or mirror sync.
type RefUpdate struct {
	Ref  string `json:"ref"`
	Old  string `json:"old"`
	New  string `json:"new"`
	Kind string `json:"kind"`
}

// PushData is the payload of a push event.
type PushData struct {
	Created  bool        `json:"created,omitempty"` // repo was auto-created by this push
	Commands []RefUpdate `json:"commands"`
}

// ChangeData is the payload for admin changes: what changed, from what, to
// what. Fields are free-form strings so one type fits every functl setter.
type ChangeData struct {
	Field  string `json:"field,omitempty"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
	Note   string `json:"note,omitempty"`
}

// KeyData is the payload of key.add / key.del.
type KeyData struct {
	Fingerprint string `json:"fingerprint"`
	Comment     string `json:"comment,omitempty"`
}

// MirrorSyncData is the payload of mirror.sync (§11.2 step 7). Ref lists hold
// short names ("main", "v1.0"); preserved refs are listed as "<old> → <kept>".
type MirrorSyncData struct {
	Upstream   string   `json:"upstream,omitempty"` // credentials never included
	Added      []string `json:"added,omitempty"`
	Updated    []string `json:"updated,omitempty"`
	Rewritten  []string `json:"rewritten,omitempty"`
	Deleted    []string `json:"deleted,omitempty"`
	Timestamps []string `json:"timestamps,omitempty"`
	Head       string   `json:"head,omitempty"` // new HEAD branch, if it changed
	Duration   string   `json:"duration"`
	Error      string   `json:"error,omitempty"`
}

// HookRunData is the payload of hook.run (§9.2 step 6).
type HookRunData struct {
	Ref       string `json:"ref"`
	SHA       string `json:"sha"`
	Script    string `json:"script"`           // path in the tree, e.g. ".superfund/post-push"
	Pusher    string `json:"pusher,omitempty"` // display name of whoever pushed
	PushID    string `json:"push_id,omitempty"`
	Exit      int    `json:"exit"` // -1 if the process never ran or was killed
	Duration  string `json:"duration"`
	TimedOut  bool   `json:"timed_out,omitempty"`
	Output    string `json:"output,omitempty"`
	Truncated int64  `json:"truncated,omitempty"` // output bytes dropped past max_output
	Error     string `json:"error,omitempty"`     // checkout or start failure
}

// HookSkipData is the payload of hook.skipped: a hook existed but was not run.
type HookSkipData struct {
	Ref    string `json:"ref"`
	SHA    string `json:"sha"`
	Script string `json:"script,omitempty"`
	Reason string `json:"reason"`
}

// Changed reports whether the sync changed any ref.
func (d MirrorSyncData) Changed() bool {
	return len(d.Added)+len(d.Updated)+len(d.Rewritten)+len(d.Deleted)+len(d.Timestamps) > 0 || d.Head != ""
}
