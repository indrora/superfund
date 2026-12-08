package mirror

import (
	"time"
)

// SyncStatus is where a mirror stands against its upstream.
type SyncStatus string

const (
	// NeverSynced: no sync has been attempted yet.
	NeverSynced SyncStatus = "never synced"
	// Syncing: a sync is running now.
	Syncing SyncStatus = "syncing"
	// InSync: the last sync succeeded and the next isn't overdue.
	InSync SyncStatus = "in sync"
	// OutOfSync: the last sync failed, or a sync was missed (the server
	// was down or the scheduler fell behind), so the mirror may lag its
	// upstream by more than its cadence.
	OutOfSync SyncStatus = "out of sync"
)

// overdueGrace is how long past its due time a sync may start before the
// mirror counts as out of sync. The scheduler starts at most one sync per
// tick, so mirrors due together start a few seconds apart; that alone
// shouldn't flag them.
const overdueGrace = 5 * time.Minute

// Status reports where the mirror stands at now, and why when it is out
// of sync. It is derived from the stored state each time, not stored
// itself: a stored "in sync" would go on claiming so while the server was
// down and nothing synced.
func (st State) Status(now time.Time, running bool) (SyncStatus, string) {
	switch {
	case running:
		return Syncing, ""
	case st.LastAttempt.IsZero():
		return NeverSynced, ""
	case st.LastError != "":
		return OutOfSync, "last sync failed: " + st.LastError
	case !st.NextSync.IsZero() && now.After(st.NextSync.Add(overdueGrace)):
		return OutOfSync, "missed a sync; overdue by " + now.Sub(st.NextSync).Round(time.Minute).String()
	}
	return InSync, ""
}
