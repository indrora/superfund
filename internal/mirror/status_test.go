package mirror

import (
	"strings"
	"testing"
	"time"
)

func TestSyncStatus(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	ok := State{LastAttempt: now.Add(-time.Hour), LastSuccess: now.Add(-time.Hour), NextSync: now.Add(5 * time.Hour)}
	failed := ok
	failed.LastError = "fetch: connection refused"
	// Due an hour ago and never started: the server was down.
	missed := ok
	missed.NextSync = now.Add(-time.Hour)
	// Due a moment ago: the scheduler just hasn't reached it yet.
	justDue := ok
	justDue.NextSync = now.Add(-overdueGrace / 2)

	cases := []struct {
		name    string
		st      State
		running bool
		want    SyncStatus
		reason  string // substring; "" means no reason at all
	}{
		{"never", State{}, false, NeverSynced, ""},
		{"first sync running", State{}, true, Syncing, ""},
		{"ok", ok, false, InSync, ""},
		{"ok and running", ok, true, Syncing, ""},
		{"failed", failed, false, OutOfSync, "last sync failed: fetch: connection refused"},
		{"failed, retrying", failed, true, Syncing, ""},
		{"missed", missed, false, OutOfSync, "overdue by 1h0m0s"},
		{"just due", justDue, false, InSync, ""},
		{"failed and missed", State{LastAttempt: now.Add(-48 * time.Hour), LastError: "boom", NextSync: now.Add(-24 * time.Hour)}, false, OutOfSync, "boom"},
	}
	for _, c := range cases {
		got, reason := c.st.Status(now, c.running)
		if got != c.want {
			t.Errorf("%s: status = %q, want %q", c.name, got, c.want)
		}
		if c.reason == "" && reason != "" || !strings.Contains(reason, c.reason) {
			t.Errorf("%s: reason = %q, want %q", c.name, reason, c.reason)
		}
	}
}
