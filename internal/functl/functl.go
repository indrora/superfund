// Package functl is Superfund's command line, run over SSH as
// `ssh git@host functl ...` (DESIGN.md §15). Every authorized key reaches
// it, but not every key gets the same commands:
//
//   - Admins get everything.
//   - Everyone else gets the everyday repository commands (create, describe,
//     rename, set-head, delete, ...), `mirror sync` and `cache flush <repo>`.
//
// The command tree is built for the caller (see tree): a command or flag the
// caller may not use is never added to it. To Cobra it does not exist, so it
// is absent from the help and using it is the same "unknown command" or
// "unknown flag" usage error as a misspelt one. Build admin commands with
// adminLeaf and admin flags inside `if t.id.Admin`.
//
// On top of that, someone who is not an admin may only change a repository
// they may push to (call.mayChange): a lock or a .push-keys file protects a
// repository's settings as well as its refs.
//
// Output is plain text meant for people; exit status is 0 on success, 1 on
// failure and 2 on a usage error. Commands and flags are parsed by Cobra;
// each file builds the commands it implements (see tree). Every command that
// changes something records an event attributed to whoever ran it.
package functl

import (
	"context"
	"errors"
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
	"github.com/spf13/cobra"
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
	// CanPush reports whether id may push to an existing repository (nil) or
	// why not; githost.Service.CanPush. Someone who is not an admin may only
	// change a repository they may push to. nil refuses them all (fail
	// closed); admins are never asked.
	CanPush func(meta repo.Meta, id githost.Identity) error
}

// ArchiveCache is the part of the archive cache functl flushes.
type ArchiveCache interface {
	Flush() error
	DropRepo(repo string) error
}

// Functl runs functl commands.
type Functl struct {
	b Backend
}

// call is one invocation of one command.
type call struct {
	ctx context.Context
	id  githost.Identity
	// args are the positional arguments. Cobra has already taken the flags
	// out and checked the count against the command's Args.
	args []string
	out  io.Writer
	b    *Backend
}

// usageError makes Run print the command's usage and exit 2.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, args ...any) error { return usageError{fmt.Sprintf(format, args...)} }

func init() {
	// On Windows, Cobra checks whether the process was started by a
	// double-click in Explorer and, if so, prints MousetrapHelpText, waits
	// and exits. That is meant for command line programs; functl runs inside
	// the server, which may well be started that way, and the first admin
	// command must not take the server down. An empty text turns it off.
	cobra.MousetrapHelpText = ""
}

// New builds functl over b.
func New(b Backend) *Functl {
	if b.Log == nil {
		b.Log = log.Default()
	}
	return &Functl{b: b}
}

// tree builds the command tree of one invocation.
//
// A tree is built for every Run and thrown away afterwards. Cobra commands
// keep what they parsed (flag values, arguments, the context), so a tree
// shared between two SSH sessions running functl at once would be a data
// race, and a flag given in one invocation would still be set in the next.
//
// It is also built for one caller: what id may not run is left out (see
// adminLeaf), so the tree of someone who is not an admin is a smaller one.
type tree struct {
	id githost.Identity
	b  *Backend
}

// errAdminOnly is what an admin command answers if it is ever reached by
// someone who is not an admin. That can't happen through the tree, which
// doesn't hold the command for them; it is the second lock on the door.
var errAdminOnly = errors.New("permission denied")

// root returns the whole `functl` command for an invocation by id.
func (f *Functl) root(id githost.Identity) *cobra.Command {
	t := &tree{id: id, b: &f.b}
	// Builders return nil for a command id doesn't have; group skips those.
	// `repo` has commands for everyone, so the root is never empty.
	children := []*cobra.Command{t.keyCommand(), t.repoCommand(), t.mirrorCommand(), t.trashCommand(), t.reindexCommand()}
	children = append(children, t.opsCommands()...)
	root := group("functl", "Superfund's command line", children...)
	if root == nil {
		// Not reachable (see above), but Run must have a command to execute.
		root = &cobra.Command{Use: "functl", Short: "Superfund's command line",
			Args: positional(cobra.NoArgs), RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	}
	// Run reports errors itself, in functl's own format and with its exit
	// codes, so Cobra must print neither the error nor the usage text.
	root.SilenceErrors = true
	root.SilenceUsage = true
	// Shell completion scripts are no use over `ssh git@host functl ...`.
	root.CompletionOptions.DisableDefaultCmd = true
	// A bad flag is a usage error (exit 2) like a bad argument count. The
	// function is inherited by every subcommand.
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError{err.Error()} })
	return root
}

// group returns a command that only holds subcommands, such as `repo`. Run
// by itself it prints its help; followed by a word that is no subcommand it
// is a usage error. (Without Args and RunE, Cobra would print the help and
// report success for `functl repo frobnicate`.)
//
// A nil child is a command the caller doesn't have (adminLeaf) and is
// skipped. A group left with no children doesn't exist for the caller
// either: group returns nil, which the group above it skips in turn.
func group(use, short string, children ...*cobra.Command) *cobra.Command {
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  positional(cobra.NoArgs),
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	for _, child := range children {
		if child != nil {
			cmd.AddCommand(child)
		}
	}
	if !cmd.HasSubCommands() {
		return nil
	}
	return cmd
}

// adminLeaf is leaf for a command only admins have. For anyone else it
// returns nil, so the command is never added to their tree: it isn't in the
// help, and running it is an "unknown command" usage error like any other
// word that is no command.
func (t *tree) adminLeaf(use, short string, args cobra.PositionalArgs, run func(c *call) error) *cobra.Command {
	if !t.id.Admin {
		return nil
	}
	return t.leaf(use, short, args, func(c *call) error {
		if !c.id.Admin {
			return errAdminOnly
		}
		return run(c)
	})
}

// leaf returns a command that does something: use is its name and the
// arguments it takes ("create <name>"), args checks how many it was given,
// and run is called with them once the flags are parsed.
func (t *tree) leaf(use, short string, args cobra.PositionalArgs, run func(c *call) error) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  positional(args),
		RunE: func(cmd *cobra.Command, args []string) error {
			return run(&call{ctx: cmd.Context(), id: t.id, args: args, out: cmd.OutOrStdout(), b: t.b})
		},
	}
}

// positional makes a failed argument check a usage error, so that Run exits
// 2 and shows the usage line.
func positional(check cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if err := check(cmd, args); err != nil {
			return usageError{err.Error()}
		}
		return nil
	}
}

// Run executes one functl command line (without the leading "functl").
func (f *Functl) Run(ctx context.Context, id githost.Identity, args []string, stdout, stderr io.Writer) int {
	// Everything functl prints goes through terminalSafe, so no command can
	// forget to defuse the outside text it shows (ref names, descriptions,
	// key comments, mirror and hook errors). That includes Cobra's own help
	// and the arguments it quotes back in errors.
	stdout, stderr = safeWriter{stdout}, safeWriter{stderr}
	if args == nil {
		// Given nil, Cobra falls back to os.Args: the server's own command
		// line, not the admin's.
		args = []string{}
	}
	root := f.root(id)
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	// cmd is the command the error belongs to: the one that ran, or the
	// deepest one found when the arguments didn't fit.
	cmd, err := root.ExecuteContextC(ctx)
	var ue usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ue):
		fmt.Fprintf(stderr, "ERROR: %s\nusage: %s\nhelp:  %s --help\n", ue.msg, cmd.UseLine(), cmd.CommandPath())
		return 2
	default:
		fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return 1
	}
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

// publish records an event attributed to whoever is running functl. A failure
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

// mayChange says whether the caller may change the settings of, rename or
// delete the existing repository m. Admins may, always. Anyone else may if
// they may push to it: not if it is locked, a mirror, or has a .push-keys
// file that doesn't list their key.
func (c *call) mayChange(m repo.Meta) error {
	if c.id.Admin {
		return nil
	}
	if c.b.CanPush == nil {
		// Fail closed: without the push rules nobody can tell.
		return fmt.Errorf("you may not change %s: only admins can", m.Name)
	}
	if err := c.b.CanPush(m, c.id); err != nil {
		return fmt.Errorf("you may not change %s: %w", m.Name, err)
	}
	return nil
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

// repoArgs returns the live repo that the first positional argument names,
// and the positionals after it. Only commands whose Args demand at least one
// argument may call it: Cobra has checked the count before the command runs.
func (c *call) repoArgs() (repo.Meta, []string, error) {
	m, err := c.liveRepo(c.args[0])
	return m, c.args[1:], err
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
