package functl

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
	"github.com/spf13/cobra"
)

// --- trash --------------------------------------------------------------

func trashList(c *call) error {
	return trashTable(c)
}

func trashTable(c *call) error {
	entries, err := c.b.Repos.Trash()
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		c.printf("trash is empty\n")
		return nil
	}
	retention := c.b.Config().Repos.TrashRetention.D()
	tw := c.table()
	fmt.Fprintln(tw, "ID\tNAME\tDELETED\tBY\tPURGE AFTER")
	for _, e := range entries {
		purge := "never"
		if retention > 0 {
			purge = fmtTime(e.DeletedAt.Add(retention))
		}
		row(tw, e.ID, e.Name, fmtTime(e.DeletedAt), e.By, purge)
	}
	return tw.Flush()
}

func trashRestore(c *call) error {
	pos := c.args
	var err error
	newName := ""
	if len(pos) == 2 {
		if newName, err = repoName(pos[1]); err != nil {
			return err
		}
		if err := c.notMirrorName(newName); err != nil {
			return err
		}
	}
	m, err := c.b.Repos.Restore(pos[0], newName)
	if err != nil {
		return inUse(pos[0], err)
	}
	c.publish(events.TypeRepoRestore, m.Name, events.ChangeData{Before: pos[0], After: m.Name})
	c.printf("restored %s as %s\n", pos[0], m.Name)
	return nil
}

func trashPurge(c *call, expired bool) error {
	pos := c.args
	switch {
	case expired && len(pos) == 0:
		purged, err := c.b.Repos.PurgeExpired(c.b.Config().Repos.TrashRetention.D())
		for _, e := range purged {
			c.publish(events.TypeAdminTrashPurge, e.Name, events.ChangeData{Before: e.ID, Note: "expired"})
			c.printf("purged %s\n", e.ID)
		}
		if len(purged) == 0 && err == nil {
			c.printf("nothing has expired\n")
		}
		return err
	case !expired && len(pos) == 1:
		var name string
		for _, e := range mustTrash(c) {
			if e.ID == pos[0] {
				name = e.Name
			}
		}
		if err := c.b.Repos.Purge(pos[0]); err != nil {
			return inUse(pos[0], err)
		}
		c.publish(events.TypeAdminTrashPurge, name, events.ChangeData{Before: pos[0]})
		c.printf("purged %s permanently\n", pos[0])
		return nil
	default:
		return usagef("give a trash id or --expired, not both")
	}
}

func mustTrash(c *call) []repo.TrashEntry {
	e, _ := c.b.Repos.Trash()
	return e
}

// --- log ----------------------------------------------------------------

// logFlags are the flags of `log`.
type logFlags struct {
	since   string
	typ     string
	limit   int
	before  string
	verbose bool
}

func logCmd(c *call, opts logFlags) error {
	pos := c.args
	var err error
	q := events.Query{Type: opts.typ, Limit: opts.limit, Before: opts.before}
	if opts.limit < 1 || opts.limit > 1000 {
		return usagef("-n must be between 1 and 1000")
	}
	if len(pos) == 1 {
		if q.Repo, err = repoName(pos[0]); err != nil {
			return err
		}
	}
	if opts.since != "" {
		d, err := config.ParseDuration(opts.since)
		if err != nil {
			return usagef("bad --since: %v", err)
		}
		q.Since = time.Now().Add(-d.D())
	}
	evs, next, err := c.b.Events.List(q)
	if err != nil {
		return err
	}
	if len(evs) == 0 {
		c.printf("no events\n")
		return nil
	}
	if opts.verbose {
		for _, ev := range evs {
			c.printEventLong(ev)
		}
		if next != "" {
			c.printf("more: functl log %s--before %s\n", moreArgs(q.Repo, opts.typ, opts.since, opts.limit, true), next)
		}
		return nil
	}
	tw := c.table()
	fmt.Fprintln(tw, "TIME\tTYPE\tREPO\tBY\tFROM\tDETAILS")
	for _, ev := range evs {
		r := ev.Repo
		if r == "" {
			r = "-"
		}
		from := ev.Actor.RemoteAddr
		if from == "" {
			from = "-"
		}
		row(tw, fmtTime(ev.Time), ev.Type, r, actor(ev.Actor), from, ev.Summary())
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if next != "" {
		c.printf("\nmore: functl log %s--before %s\n", moreArgs(q.Repo, opts.typ, opts.since, opts.limit, false), next)
	}
	return nil
}

// printEventLong prints one event with its whole payload, for log -v. Hook
// output is shown as an indented block; everything else as its JSON.
func (c *call) printEventLong(ev events.Event) {
	r := ev.Repo
	if r == "" {
		r = "-"
	}
	c.printf("%s  %s  %s  by %s", fmtTime(ev.Time), ev.Type, r, actor(ev.Actor))
	if ev.Actor.RemoteAddr != "" {
		c.printf(" from %s", ev.Actor.RemoteAddr)
	}
	c.printf("  [%s]\n    %s\n", ev.ID, oneLine(ev.Summary()))
	var d events.HookRunData
	switch {
	case ev.Type == events.TypeHookRun && ev.Decode(&d) == nil:
		if d.Error != "" {
			c.printf("    error: %s\n", oneLine(d.Error))
		}
		out := strings.TrimRight(d.Output, "\r\n")
		if out == "" {
			c.printf("    (no output)\n")
		}
		for line := range strings.SplitSeq(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
			if out != "" {
				c.printf("    | %s\n", line)
			}
		}
	case len(ev.Data) > 0:
		c.printf("    %s\n", string(ev.Data))
	}
	c.printf("\n")
}

func actor(a events.Actor) string {
	switch {
	case a.System:
		return "(system)"
	case a.Name != "":
		return a.Name
	case a.Fingerprint != "":
		return a.Fingerprint
	}
	return "-"
}

func repoArg(r string) string {
	if r == "" {
		return ""
	}
	return r + " "
}

// moreArgs repeats a log query's filters for its "more:" hint, so following
// the hint continues the same listing.
func moreArgs(repo, typ, since string, n int, verbose bool) string {
	s := repoArg(repo)
	if typ != "" {
		s += "--type " + typ + " "
	}
	if since != "" {
		s += "--since " + since + " "
	}
	if n != 50 {
		s += fmt.Sprintf("-n %d ", n)
	}
	if verbose {
		s += "-v "
	}
	return s
}

// --- status / config / cache ---------------------------------------------

func status(c *call) error {
	cfg := c.b.Config()
	metas, err := c.b.Repos.List()
	if err != nil {
		return err
	}
	var public, unlisted, mirrors, locked int
	for _, m := range metas {
		switch {
		case m.Mirror:
			mirrors++
		case m.Visibility == repo.Unlisted:
			unlisted++
		default:
			public++
		}
		if m.Locked {
			locked++
		}
	}
	trash := mustTrash(c)
	retention := "forever"
	if cfg.Log.Retention > 0 {
		retention = cfg.Log.Retention.String()
	}

	tw := c.table()
	field := func(k, v string) { row(tw, k, v) }
	field("server", cfg.Server.Name)
	field("uptime", time.Since(c.b.Started).Round(time.Second).String()+" (since "+fmtTime(c.b.Started)+")")
	field("go", runtime.Version()+" "+runtime.GOOS+"/"+runtime.GOARCH)
	field("config", cfg.Path)
	field("data root", cfg.Repos.Root)
	field("repositories", fmt.Sprintf("%d public, %d unlisted, %d mirrors (%d locked)", public, unlisted, mirrors, locked))
	field("trash", fmt.Sprintf("%d (kept %s)", len(trash), cfg.Repos.TrashRetention))
	field("keys", fmt.Sprintf("%d push, %d admin (keyfile %s)", c.b.Keys.Set().Len(), c.b.Admins().Len(), c.b.Keys.Path()))
	field("mirrors", mirrorStatus(c.b))
	field("search index", searchStatus(c.b))
	hooks := fmt.Sprintf("run_hooks=%v timeout=%s workers=%d", cfg.Server.Hooks.RunHooks, cfg.Server.Hooks.Timeout, cfg.Server.Hooks.Workers)
	if c.b.Hooks != nil {
		hooks += fmt.Sprintf(" queued=%d", c.b.Hooks.QueueDepth())
	}
	field("hooks", hooks)
	field("event retention", retention)
	return tw.Flush()
}

func configReload(c *call) error {
	if c.b.Reload == nil {
		return errors.New("reload is not available")
	}
	if err := c.b.Reload(); err != nil {
		return fmt.Errorf("reload failed; the running configuration is unchanged: %w", err)
	}
	c.publish(events.TypeAdminConfigReload, "", nil)
	c.printf("configuration reloaded from %s\n", c.b.Config().Path)
	return nil
}

func cacheFlush(c *call) error {
	pos := c.args
	if len(pos) == 0 && !c.id.Admin {
		// Flushing everything is the admins'; the tree asks others for a repo.
		return errAdminOnly
	}
	if len(pos) == 1 {
		m, err := c.liveRepo(pos[0])
		if err != nil {
			return err
		}
		if err := c.b.Store.DropPrefix(store.PrefixRepoCache(m.Name)...); err != nil {
			return err
		}
		archives := c.flushArchives(func(a ArchiveCache) error { return a.DropRepo(m.Name) })
		c.publish(events.TypeAdminCacheFlush, m.Name, nil)
		c.printf("flushed the cache for %s%s\n", m.Name, archives)
		return nil
	}
	if err := c.b.Store.DropPrefix(store.PrefixCache); err != nil {
		return err
	}
	archives := c.flushArchives(ArchiveCache.Flush)
	c.publish(events.TypeAdminCacheFlush, "", events.ChangeData{Note: "all repositories"})
	c.printf("flushed the cache for all repositories%s\n", archives)
	return nil
}

// flushArchives drops built archives now, so "flushed" is true when it is
// printed, and returns a note for the message when some are left. The
// flush event published afterwards drops them again; that is harmless.
func (c *call) flushArchives(drop func(ArchiveCache) error) string {
	if c.b.Archives == nil {
		return "; archives are removed in the background"
	}
	if err := drop(c.b.Archives); err != nil {
		// On Windows a file being downloaded can't be removed; eviction
		// reclaims it later. The error names server paths: log it only.
		c.b.Log.Warn("cache flush: could not remove every archive", "err", err)
		return "; some archives are in use and are removed later"
	}
	return ""
}

// --- commands -------------------------------------------------------------

// trashCommand is `functl trash ...`: admins only, so nil for anyone else.
func (t *tree) trashCommand() *cobra.Command {
	var expired bool
	purge := t.adminLeaf("purge [id]", "delete permanently: one trash id, or everything --expired",
		cobra.MaximumNArgs(1), func(c *call) error { return trashPurge(c, expired) })
	if purge != nil {
		purge.Flags().BoolVar(&expired, "expired", false, "purge everything past trash_retention")
	}

	return group("trash", "list, restore and purge deleted repositories",
		t.adminLeaf("list", "list deleted repositories", cobra.NoArgs, trashList),
		t.adminLeaf("restore <id> [newname]", "bring a deleted repository back", cobra.RangeArgs(1, 2), trashRestore),
		purge,
	)
}

// opsCommands are the commands about the server itself: log, status,
// config and cache. They are the admins', except that anyone may flush the
// cache of one repository. An entry is nil if the caller doesn't have it.
func (t *tree) opsCommands() []*cobra.Command {
	// Dropping one repository's cache is harmless (it is rebuilt) and is how
	// a stale page is refreshed, so everyone has it. Dropping all of it at
	// once is the admins': for others the repo argument is not optional.
	flush := t.leaf("flush <repo>", "drop a repository's cached data (safe; it is rebuilt)", cobra.ExactArgs(1), cacheFlush)
	if t.id.Admin {
		flush = t.leaf("flush [repo]", "drop cached data (safe; it is rebuilt)", cobra.MaximumNArgs(1), cacheFlush)
	}
	cache := group("cache", "manage cached data", flush)
	if !t.id.Admin {
		return []*cobra.Command{cache}
	}

	var opts logFlags
	logCommand := t.adminLeaf("log [repo]", "show the event log, newest first", cobra.MaximumNArgs(1),
		func(c *call) error { return logCmd(c, opts) })
	flags := logCommand.Flags()
	flags.StringVar(&opts.since, "since", "", "only events newer than this (e.g. 24h, 7d)")
	flags.StringVar(&opts.typ, "type", "", `event type, or a prefix ending in "." (e.g. repo.)`)
	// pflag wants a long name behind every short one; -n and -v are what
	// functl has always taken and what the "more:" hint prints.
	flags.IntVarP(&opts.limit, "limit", "n", 50, "how many events (1 to 1000)")
	flags.StringVar(&opts.before, "before", "", "continue from this event ID")
	flags.BoolVarP(&opts.verbose, "verbose", "v", false, "show each event's full payload (hook output included)")

	return []*cobra.Command{
		logCommand,
		t.adminLeaf("status", "show server status", cobra.NoArgs, status),
		group("config", "manage the running configuration",
			t.adminLeaf("reload", "reload config.toml and the keyfile", cobra.NoArgs, configReload)),
		cache,
	}
}
