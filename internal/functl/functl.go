// Package functl is Superfund's admin command line, run over SSH as
// `ssh git@host functl ...` (DESIGN.md §15). Only admin keys reach it; sshd
// checks that before calling Run.
//
// Output is plain text meant for people; exit status is 0 on success, 1 on
// failure and 2 on a usage error. Every command that changes something
// records an event attributed to the admin who ran it.
package functl

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"charm.land/log/v2"
	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/githost"
	"github.com/indrora/superfund/internal/keys"
	"github.com/indrora/superfund/internal/names"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
)

// Backend is everything functl acts on. The func fields return current
// values, so reloads are seen.
type Backend struct {
	Repos   *repo.Manager
	Keys    *keys.File
	Admins  func() *keys.Set
	Events  *events.Log
	Bus     *events.Bus
	Store   *store.Store
	Config  func() *config.Config
	Reload  func() error
	Started time.Time
	Log     *log.Logger
	// Search is the indexer, for reindex and status; nil if unavailable.
	Search Indexer
	// Mirrors syncs mirrors, for functl mirror and status; nil if unavailable.
	Mirrors Mirrorer
	// Hooks runs post-push hooks; only its queue depth is shown. May be nil.
	Hooks interface{ QueueDepth() int }
	// Archives is the archive cache; `cache flush` empties it before it
	// reports. May be nil: the flush event still drops archives, later.
	Archives ArchiveCache
}

// ArchiveCache is the part of the archive cache functl flushes.
type ArchiveCache interface {
	Flush() error
	DropRepo(repo string) error
}

// Functl runs admin commands.
type Functl struct {
	b    Backend
	cmds []*command
}

type command struct {
	path  string // "repo create"
	args  string // usage after the path
	help  string
	run   func(c *call) error
	group string
}

// call is one invocation.
type call struct {
	ctx  context.Context
	id   githost.Identity
	cmd  *command
	args []string
	out  io.Writer
	b    *Backend
}

// usageError makes Run print the command's usage and exit 2.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, args ...any) error { return usageError{fmt.Sprintf(format, args...)} }

// New builds functl over b.
func New(b Backend) *Functl {
	if b.Log == nil {
		b.Log = log.Default()
	}
	f := &Functl{b: b}
	f.cmds = []*command{
		{group: "Keys", path: "key list", help: "list admin and push keys", run: keyList},
		{group: "Keys", path: "key add", args: "<authorized_keys line>", help: "allow a key to push", run: keyAdd},
		{group: "Keys", path: "key del", args: "<SHA256:fingerprint>", help: "remove a key from the keyfile", run: keyDel},

		{group: "Repositories", path: "repo list", args: "[--all]", help: "list repositories (--all adds the trash)", run: repoList},
		{group: "Repositories", path: "repo show", args: "<name>", help: "show one repository's settings", run: repoShow},
		{group: "Repositories", path: "repo create", args: "<name> [--description text] [--unlisted]", help: "create an empty repository", run: repoCreate},
		{group: "Repositories", path: "repo rename", args: "<old> <new>", help: "rename a repository (its event log moves too)", run: repoRename},
		{group: "Repositories", path: "repo describe", args: "<name> <text...>", help: "set the description (no text clears it)", run: repoDescribe},
		{group: "Repositories", path: "repo visibility", args: "<name> public|unlisted", help: "list or hide a repository", run: repoVisibility},
		{group: "Repositories", path: "repo set-head", args: "<name> <branch>", help: "change the default branch", run: repoSetHead},
		{group: "Repositories", path: "repo set", args: "<name> global-log on|off|default", help: "show or hide its events in the global log", run: repoSet},
		{group: "Repositories", path: "repo hooks", args: "<name> [--enabled on|off|default] [--timeout 5m] [--max-output 4MiB] [--reset]", help: "show or override hook settings", run: repoHooks},
		{group: "Repositories", path: "repo lock", args: "<name>", help: "refuse pushes from non-admins", run: repoLock},
		{group: "Repositories", path: "repo unlock", args: "<name>", help: "allow pushes again", run: repoUnlock},
		{group: "Repositories", path: "repo delete", args: "<name>", help: "move a repository to the trash", run: repoDelete},

		{group: "Mirrors", path: "mirror list", help: "list mirrors with their last and next sync", run: mirrorList},
		{group: "Mirrors", path: "mirror add", args: "<name> <upstream> [--cadence 6h] [--timestamp] [--timestamp-branch main,dev] [--token-env VAR | --token-file F | --ssh-key K --ssh-known-hosts H]", help: "mirror an upstream (edits config.toml)", run: mirrorAdd},
		{group: "Mirrors", path: "mirror sync", args: "<name> [--wait]", help: "start syncing a mirror now; --wait stays for the result", run: mirrorSync},
		{group: "Mirrors", path: "mirror del", args: "<name>", help: "stop mirroring; the repository stays, read-only", run: mirrorDel},
		{group: "Mirrors", path: "mirror convert", args: "<name>", help: "make a mirror an ordinary, pushable repository", run: mirrorConvert},

		{group: "Trash", path: "trash list", help: "list deleted repositories", run: trashList},
		{group: "Trash", path: "trash restore", args: "<id> [newname]", help: "bring a deleted repository back", run: trashRestore},
		{group: "Trash", path: "trash purge", args: "<id> | --expired", help: "delete permanently", run: trashPurge},

		{group: "Operations", path: "log", args: "[repo] [--since 24h] [--type push] [-n 50] [--before ID] [-v]", help: "show the event log, newest first", run: logCmd},
		{group: "Operations", path: "status", help: "show server status", run: status},
		{group: "Operations", path: "config reload", help: "reload config.toml and the keyfile", run: configReload},
		{group: "Operations", path: "reindex", args: "[repo]", help: "rebuild the search index (all repositories if none given)", run: reindex},
		{group: "Operations", path: "cache flush", args: "[repo]", help: "drop cached data (safe; it is rebuilt)", run: cacheFlush},
		{group: "Operations", path: "help", args: "[command]", help: "show this help", run: nil},
	}
	return f
}

// Run executes one functl command line (without the leading "functl").
func (f *Functl) Run(ctx context.Context, id githost.Identity, args []string, stdout, stderr io.Writer) int {
	// Everything functl prints goes through terminalSafe, so no command can
	// forget to defuse the outside text it shows (ref names, descriptions,
	// key comments, mirror and hook errors).
	stdout, stderr = safeWriter{stdout}, safeWriter{stderr}
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		f.help(stdout, args)
		return 0
	}
	cmd, rest := f.find(args)
	if cmd == nil {
		fmt.Fprintf(stderr, "ERROR: unknown command %q; try `functl help`\n", strings.Join(args, " "))
		return 2
	}
	c := &call{ctx: ctx, id: id, cmd: cmd, args: rest, out: stdout, b: &f.b}
	err := cmd.run(c)
	var ue usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ue):
		fmt.Fprintf(stderr, "ERROR: %s\nusage: functl %s %s\n", ue.msg, cmd.path, cmd.args)
		return 2
	default:
		fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return 1
	}
}

// find matches the longest command path at the start of args.
func (f *Functl) find(args []string) (*command, []string) {
	for n := min(2, len(args)); n >= 1; n-- {
		p := strings.Join(args[:n], " ")
		for _, c := range f.cmds {
			if c.path == p && c.run != nil {
				return c, args[n:]
			}
		}
	}
	return nil, nil
}

func (f *Functl) help(w io.Writer, args []string) {
	topic := ""
	if len(args) > 1 {
		topic = strings.Join(args[1:], " ")
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	group := ""
	for _, c := range f.cmds {
		if topic != "" && !strings.HasPrefix(c.path, topic) {
			continue
		}
		if c.group != group {
			if group != "" {
				fmt.Fprintln(tw)
			}
			fmt.Fprintf(tw, "%s:\n", c.group)
			group = c.group
		}
		fmt.Fprintf(tw, "  functl %s %s\t%s\n", c.path, c.args, c.help)
	}
	_ = tw.Flush()
}

// --- helpers ------------------------------------------------------------

// safeWriter passes text through terminalSafe on its way to the admin's
// terminal. fmt.Fprintf writes once per call and tabwriter writes whole
// cells, so a multi-byte character is never split across Writes.
type safeWriter struct{ w io.Writer }

func (s safeWriter) Write(p []byte) (int, error) {
	if _, err := io.WriteString(s.w, terminalSafe(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

// terminalSafe replaces control characters other than newline and tab with
// '?', so text a pusher or upstream controls can't send escape sequences to
// the admin's terminal: ESC and the C1 controls start them, CR overwrites
// lines, bidi controls disguise text. Bytes that aren't valid UTF-8 (a raw
// 0x9b is CSI to some terminals) come out as U+FFFD.
func terminalSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return '?'
		}
		return r
	}, s)
}

func (c *call) printf(format string, args ...any) { fmt.Fprintf(c.out, format, args...) }

// table returns a tabwriter on the output; call Flush when done.
func (c *call) table() *tabwriter.Writer { return tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0) }

// row writes one table row: the cells, each flattened, separated by tabs.
// Always use it (not Fprintf) for rows that hold outside text.
func row(w io.Writer, cells ...string) {
	flat := make([]string, len(cells)) // leave the caller's slice alone
	for i, s := range cells {
		flat[i] = oneLine(s)
	}
	fmt.Fprintln(w, strings.Join(flat, "\t"))
}

// lineBreaks are what oneLine replaces: a line break inside a cell or a
// one-line field would forge a row of its own (a mirror error ending in
// "\nfake-repo\tok"), and a tab would shift the columns after it.
// terminalSafe lets \n and \t through for output meant to have them.
var lineBreaks = strings.NewReplacer("\r\n", "⏎", "\n", "⏎", "\r", "⏎", "\t", " ")

// oneLine flattens s for a table cell or a one-line field.
func oneLine(s string) string { return lineBreaks.Replace(s) }

// parse parses flags that may appear anywhere among the positional
// arguments, and checks the positional count is within [minPos, maxPos]
// (maxPos < 0 means unlimited).
func (c *call) parse(fs *flag.FlagSet, minPos, maxPos int) ([]string, error) {
	fs.SetOutput(io.Discard)
	args := c.args
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, usagef("%v", err)
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	if len(pos) < minPos || (maxPos >= 0 && len(pos) > maxPos) {
		return nil, usagef("wrong number of arguments")
	}
	return pos, nil
}

// noFlags is parse for commands without flags.
func (c *call) noFlags(minPos, maxPos int) ([]string, error) {
	return c.parse(flag.NewFlagSet(c.cmd.path, flag.ContinueOnError), minPos, maxPos)
}

// update applies fn to a repo's metadata and, if the value fn reports
// changed, records an event of type typ and says what changed. The event's
// payload is ChangeData{field, before, after}, or what data returns if it
// isn't nil.
func (c *call) update(name, typ, field string, data func(before, after string) any, fn func(*repo.Meta) (before, after string, err error)) error {
	var before, after string
	_, err := c.b.Repos.Update(name, func(m *repo.Meta) error {
		var err error
		before, after, err = fn(m)
		return err
	})
	if err != nil {
		return err
	}
	if before == after {
		c.printf("%s: %s is already %q\n", name, field, after)
		return nil
	}
	var payload any = events.ChangeData{Field: field, Before: before, After: after}
	if data != nil {
		payload = data(before, after)
	}
	c.publish(typ, name, payload)
	c.printf("%s: %s %q → %q\n", name, field, before, after)
	return nil
}

// publish records an event attributed to the admin running functl. A failure
// to record is reported but doesn't undo the change that already happened.
func (c *call) publish(typ, repoName string, data any) {
	ev, err := events.New(typ, repoName, c.id.Actor(), data)
	if err == nil {
		_, err = c.b.Bus.Publish(ev)
	}
	if err != nil {
		c.b.Log.Error("functl event not recorded", "type", typ, "repo", repoName, "err", err)
		c.printf("warning: the change was made but its event was not recorded: %v\n", err)
	}
}

// inUse turns repo.ErrInUse from moving what (a repo name or trash id) into
// a message that says what is going on and what to do, in place of the bare
// sentinel; other errors pass through unchanged.
func inUse(what string, err error) error {
	if errors.Is(err, repo.ErrInUse) {
		return fmt.Errorf("%s is in use (a clone, fetch or index build is reading it); try again", what)
	}
	return err
}

// repoName normalizes a repo name argument.
func repoName(s string) (string, error) { return names.Normalize(s) }

// liveRepo normalizes s and checks the repo exists.
func (c *call) liveRepo(s string) (repo.Meta, error) {
	n, err := repoName(s)
	if err != nil {
		return repo.Meta{}, err
	}
	return c.b.Repos.Get(n)
}

// repoArgs is parse for commands whose first positional argument names a
// live repo: it returns that repo and the positionals after it. minPos and
// maxPos count the name; fs may be nil for commands without flags.
func (c *call) repoArgs(fs *flag.FlagSet, minPos, maxPos int) (repo.Meta, []string, error) {
	if fs == nil {
		fs = flag.NewFlagSet(c.cmd.path, flag.ContinueOnError)
	}
	pos, err := c.parse(fs, max(minPos, 1), maxPos)
	if err != nil {
		return repo.Meta{}, nil, err
	}
	m, err := c.liveRepo(pos[0])
	return m, pos[1:], err
}

// notMirrorName refuses names that config.toml reserves for mirrors.
func (c *call) notMirrorName(name string) error {
	if c.b.Config().IsMirror(name) {
		return fmt.Errorf("%q is a configured mirror; change it in config.toml (functl mirror commands arrive in M6)", name)
	}
	return nil
}

// onOff parses on/off/default into a tri-state.
func onOff(s string) (*bool, error) {
	switch strings.ToLower(s) {
	case "on", "true", "yes":
		v := true
		return &v, nil
	case "off", "false", "no":
		v := false
		return &v, nil
	case "default":
		return nil, nil
	}
	return nil, usagef("want on, off or default, not %q", s)
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04Z")
}

func fmtBool(b *bool) string {
	if b == nil {
		return "default"
	}
	if *b {
		return "on"
	}
	return "off"
}
