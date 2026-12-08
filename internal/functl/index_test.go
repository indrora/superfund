package functl

import (
	"testing"
	"time"

	"github.com/indrora/superfund/internal/search"
)

// fakeIndexer answers IndexStatus from a map.
type fakeIndexer struct{ st map[string]search.IndexStatus }

func (f fakeIndexer) Reindex(string) error                       { return nil }
func (f fakeIndexer) QueueDepth() (int, int, int)                { return 0, 0, 0 }
func (f fakeIndexer) IndexStatus(name string) search.IndexStatus { return f.st[name] }

func TestIndexCell(t *testing.T) {
	at := time.Date(2026, 12, 7, 9, 30, 0, 0, time.UTC)
	idx := fakeIndexer{st: map[string]search.IndexStatus{
		"done":     {Indexed: true, Last: search.State{IndexedAt: at}},
		"failed":   {Indexed: true, Last: search.State{IndexedAt: at, Error: "boom"}},
		"running":  {Indexed: true, Last: search.State{IndexedAt: at}, Queue: search.QueueIndexing},
		"debounce": {Queue: search.QueueWaiting},
		"queued":   {Queue: search.QueueQueued},
	}}
	b := &Backend{Search: idx}
	for name, want := range map[string]string{
		"done":     "2026-12-07 09:30Z",
		"failed":   "2026-12-07 09:30Z (failed)",
		"running":  "indexing",
		"debounce": "waiting",
		"queued":   "queued",
		"new":      "never",
	} {
		if got := indexCell(b, name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	if got := indexCell(&Backend{}, "done"); got != "off" {
		t.Errorf("without search: %q", got)
	}
}
