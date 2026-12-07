package events

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/indrora/superfund/internal/store"
)

func newLog(t *testing.T, policy GlobalLogPolicy) *Log {
	t.Helper()
	st, err := store.Open("", log.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return NewLog(st, 0, policy)
}

func mustNew(t *testing.T, typ, repo string, data any) Event {
	t.Helper()
	ev, err := New(typ, repo, Actor{Name: "alice"}, data)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func TestScopes(t *testing.T) {
	// "pub" shows up in the global log, "hid" does not.
	l := newLog(t, func(r string) bool { return r == "pub" })

	for _, ev := range []Event{
		mustNew(t, TypePush, "pub", PushData{Commands: []RefUpdate{{Ref: "refs/heads/main", Kind: KindCreate}}}),
		mustNew(t, TypePush, "hid", PushData{}),
		mustNew(t, TypeRepoLock, "hid", nil), // global type: global even for hid
		mustNew(t, TypeKeyAdd, "", KeyData{Fingerprint: "SHA256:x"}),
		mustNew(t, "admin.reindex", "", nil),
	} {
		if err := l.Record(&ev); err != nil {
			t.Fatal(err)
		}
	}

	count := func(q Query) int {
		evs, _, err := l.List(q)
		if err != nil {
			t.Fatal(err)
		}
		return len(evs)
	}
	if n := count(Query{}); n != 4 {
		t.Errorf("global = %d, want 4", n)
	}
	if n := count(Query{Repo: "hid"}); n != 2 {
		t.Errorf("hid = %d, want 2", n)
	}
	if n := count(Query{Repo: "pub"}); n != 1 {
		t.Errorf("pub = %d, want 1", n)
	}
	if n := count(Query{Type: "admin."}); n != 1 {
		t.Errorf("admin. = %d, want 1", n)
	}

	evs, _, _ := l.List(Query{Repo: "pub"})
	var pd PushData
	if err := evs[0].Decode(&pd); err != nil || pd.Commands[0].Kind != KindCreate {
		t.Errorf("decode = %+v %v", pd, err)
	}
}

func TestPagingAndSince(t *testing.T) {
	l := newLog(t, nil)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 7 {
		ev := mustNew(t, TypePush, "r", nil)
		ev.Time = base.Add(time.Duration(i) * time.Hour)
		if err := l.Record(&ev); err != nil {
			t.Fatal(err)
		}
	}
	var all []Event
	cursor := ""
	for {
		page, next, err := l.List(Query{Repo: "r", Limit: 3, Before: cursor})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, page...)
		if next == "" {
			break
		}
		cursor = next
	}
	if len(all) != 7 {
		t.Fatalf("paged %d events, want 7", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i].ID >= all[i-1].ID {
			t.Fatal("not newest-first")
		}
	}
	since, _, _ := l.List(Query{Repo: "r", Since: base.Add(4 * time.Hour)})
	if len(since) != 3 {
		t.Fatalf("since = %d, want 3", len(since))
	}
	if _, _, err := l.List(Query{Before: "not-a-ulid"}); err == nil {
		t.Fatal("bad cursor should error")
	}
}

func TestSummary(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	cases := []struct {
		ev   Event
		want string
	}{
		{mustNew(t, TypePush, "r", PushData{Created: true, Commands: []RefUpdate{
			{Ref: "refs/heads/main", New: a, Kind: KindCreate},
			{Ref: "refs/tags/v1", Old: a, New: b, Kind: KindForce},
			{Ref: "refs/heads/old", Old: b, Kind: KindDelete},
		}}), "new repository; main created at aaaaaaa; v1 force aaaaaaa..bbbbbbb; old deleted (was bbbbbbb)"},
		{mustNew(t, TypeKeyAdd, "", KeyData{Fingerprint: "SHA256:x", Comment: "bob"}), "SHA256:x (bob)"},
		{mustNew(t, TypeRepoRename, "r", ChangeData{Before: "a", After: "b"}), "a → b"},
		{mustNew(t, TypeRepoSet, "r", ChangeData{Field: "description", After: "hi"}), "description: hi"},
		{mustNew(t, TypeRepoDelete, "r", ChangeData{Note: "trash r-1"}), "(trash r-1)"},
		{mustNew(t, TypeRepoLock, "r", nil), ""},
	}
	for _, c := range cases {
		if got := c.ev.Summary(); got != c.want {
			t.Errorf("%s: Summary() = %q, want %q", c.ev.Type, got, c.want)
		}
	}
}

func TestMoveRepo(t *testing.T) {
	l := newLog(t, nil)
	for range 3 {
		ev := mustNew(t, TypePush, "old", nil)
		if err := l.Record(&ev); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := l.MoveRepo("old", "new"); err != nil || n != 3 {
		t.Fatalf("moved %d, %v", n, err)
	}
	if evs, _, _ := l.List(Query{Repo: "new"}); len(evs) != 3 {
		t.Fatalf("new has %d events", len(evs))
	}
	if evs, _, _ := l.List(Query{Repo: "old"}); len(evs) != 0 {
		t.Fatalf("old still has %d events", len(evs))
	}
}

type failRec struct{}

func (failRec) Record(*Event) error { return errors.New("disk on fire") }

func TestBus(t *testing.T) {
	l := newLog(t, nil)
	b := NewBus(l, log.New(io.Discard))
	fast := b.Subscribe("fast", 10)
	slow := b.Subscribe("slow", 1)

	for _, repo := range []string{"r", "r", "q"} {
		if _, err := b.Publish(mustNew(t, TypePush, repo, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if len(fast.C) != 3 || len(slow.C) != 1 {
		t.Fatalf("fast=%d slow=%d", len(fast.C), len(slow.C))
	}
	if ev := <-fast.C; ev.ID == "" {
		t.Fatal("delivered event has no ID")
	}
	// The slow subscriber is told what it missed, once per type/repo.
	select {
	case <-fast.Missed:
		t.Error("fast subscriber told it missed events")
	default:
	}
	select {
	case <-slow.Missed:
	default:
		t.Fatal("slow subscriber not told it missed events")
	}
	got := slow.TakeMissed()
	if len(got) != 2 || got[0].Repo != "q" || got[1].Repo != "r" || got[0].Type != TypePush {
		t.Fatalf("missed = %+v, want push to q and r", got)
	}
	if again := slow.TakeMissed(); len(again) != 0 {
		t.Fatalf("missed not forgotten: %+v", again)
	}
	if evs, _, _ := l.List(Query{Repo: "r"}); len(evs) != 2 {
		t.Fatalf("recorded %d for r, want 2 even though slow dropped", len(evs))
	}

	b.Close()
	if _, err := b.Publish(mustNew(t, TypePush, "r", nil)); !errors.Is(err, ErrClosed) {
		t.Fatalf("after close: %v", err)
	}
	for range fast.C {
	}

	// A recorder failure is reported, but subscribers still get the event.
	b2 := NewBus(failRec{}, log.New(io.Discard))
	ch := b2.Subscribe("s", 1)
	if _, err := b2.Publish(mustNew(t, TypePush, "r", nil)); err == nil {
		t.Fatal("want record error")
	}
	if len(ch.C) != 1 {
		t.Fatal("event not delivered after record failure")
	}
}
