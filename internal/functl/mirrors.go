package functl

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/mirror"
	"github.com/indrora/superfund/internal/repo"
	"github.com/spf13/cobra"
)

// Mirrorer is the part of the mirror service functl uses.
type Mirrorer interface {
	// Start begins a sync in the background; false if one was running.
	Start(name string, actor events.Actor) (started bool, err error)
	// SyncNow syncs and waits, joining a sync already running.
	SyncNow(ctx context.Context, name string, actor events.Actor) (res events.MirrorSyncData, joined bool, err error)
	List() []mirror.Status
	Forget(name string) error
}

func (c *call) mirrors() (Mirrorer, error) {
	if c.b.Mirrors == nil {
		return nil, errors.New("mirroring is not available")
	}
	return c.b.Mirrors, nil
}

// mirror list
func mirrorList(c *call) error {
	ms, err := c.mirrors()
	if err != nil {
		return err
	}
	list := ms.List()
	if len(list) == 0 {
		c.printf("no mirrors configured\n")
		return nil
	}
	cfg := c.b.Config()
	tw := c.table()
	fmt.Fprintf(tw, "NAME\tUPSTREAM\tCADENCE\tLAST SYNC\tNEXT\tINDEXED\tSTATUS\n")
	for _, s := range list {
		status := string(s.Sync)
		if s.Reason != "" {
			status += ": " + s.Reason
		}
		next := "now"
		if s.State.NextSync.After(time.Now()) {
			next = "in " + time.Until(s.State.NextSync).Round(time.Minute).String()
		}
		row(tw, s.Config.Name, s.Config.Upstream,
			cfg.MirrorCadence(&s.Config).String(), fmtTime(s.State.LastSuccess), next,
			indexCell(c.b, s.Config.Name), status)
	}
	return tw.Flush()
}

// mirror sync NAME [--wait]: start a sync and return; with --wait, stay
// for the result.
func mirrorSync(c *call, wait bool) error {
	pos := c.args
	ms, err := c.mirrors()
	if err != nil {
		return err
	}
	name, err := repoName(pos[0])
	if err != nil {
		return err
	}
	if !wait {
		started, err := ms.Start(name, c.id.Actor())
		if err != nil {
			return err
		}
		if started {
			c.printf("sync of %s started", name)
		} else {
			c.printf("%s is already syncing", name)
		}
		if c.id.Admin {
			c.printf("; see `functl mirror list` or `functl log %s`, or use --wait\n", name)
		} else {
			// The list and the log are the admins'.
			c.printf("; use --wait to stay for the result\n")
		}
		return nil
	}
	c.printf("syncing %s...\n", name)
	res, joined, err := ms.SyncNow(c.ctx, name, c.id.Actor())
	if joined {
		c.printf("(joined the sync already in progress)\n")
	}
	if err != nil {
		if c.ctx.Err() != nil {
			// The session ended, not the sync: it carries on in the server.
			return fmt.Errorf("stopped waiting (%w); the sync carries on in the server", err)
		}
		return err
	}
	ev, err := events.New(events.TypeMirrorSync, name, c.id.Actor(), res)
	if err != nil {
		return err
	}
	c.printf("%s: %s\n", name, oneLine(ev.Summary()))
	return nil
}

// mirror add NAME UPSTREAM [flags]
// mirrorAddFlags are the flags of `mirror add`.
type mirrorAddFlags struct {
	cadence           string
	timestamp         bool
	timestampBranches string // comma-separated
	tokenEnv          string
	tokenFile         string
	sshKey            string
	knownHosts        string
}

func mirrorAdd(c *call, opts mirrorAddFlags) error {
	pos := c.args
	ms, err := c.mirrors()
	if err != nil {
		return err
	}
	name, err := repoName(pos[0])
	if err != nil {
		return err
	}
	if _, err := config.UpstreamURL(pos[1]); err != nil {
		return usagef("upstream: %v", err)
	}
	cfg := c.b.Config()
	if cfg.IsMirror(name) {
		return fmt.Errorf("%s is already a mirror", name)
	}
	// Reconciliation refuses a mirror whose name an ordinary repo has, so
	// check before touching config.toml.
	if c.b.Repos.Exists(name) {
		return fmt.Errorf("a repository named %s already exists; pick another name for the mirror", name)
	}
	m := config.MirrorConfig{Name: name, Upstream: pos[1], Timestamp: opts.timestamp,
		AuthTokenEnv: opts.tokenEnv, AuthTokenFile: opts.tokenFile, SSHKey: opts.sshKey, SSHKnownHosts: opts.knownHosts}
	if opts.cadence != "" {
		var d config.Duration
		if err := d.UnmarshalText([]byte(opts.cadence)); err != nil || d <= 0 {
			return usagef("--cadence %q: want a duration like 6h or 1d", opts.cadence)
		}
		m.Cadence = d
	}
	if opts.timestampBranches != "" {
		for b := range strings.SplitSeq(opts.timestampBranches, ",") {
			if b = strings.TrimSpace(b); b != "" {
				m.TimestampBranch = append(m.TimestampBranch, b)
			}
		}
		m.Timestamp = true
	}

	err = config.EditFile(cfg.Path,
		func(b []byte) ([]byte, error) { return config.AppendMirrorText(b, m), nil },
		config.CheckMirrorAdded(name))
	if err != nil {
		return err
	}
	if err := c.b.Reload(); err != nil {
		return fmt.Errorf("config.toml was updated but the reload failed: %w", err)
	}
	c.publish(events.TypeMirrorAdd, name, events.ChangeData{After: m.Upstream})
	c.printf("added mirror %s of %s\n", name, m.Upstream)

	// Sync at once rather than at the scheduler's next pick. The sync can
	// take a while, so it runs in the mirror service: it outlives this
	// session, and the server's shutdown waits for it.
	if _, err := ms.Start(name, c.id.Actor()); err != nil {
		// The mirror is added; the scheduler will sync it.
		return fmt.Errorf("mirror added, but its first sync didn't start: %w", err)
	}
	c.printf("first sync started; see `functl mirror list` or `functl log %s`\n", name)
	return nil
}

// removeFromConfig cuts name's block from config.toml and reloads.
func (c *call) removeMirrorFromConfig(name string) error {
	cfg := c.b.Config()
	err := config.EditFile(cfg.Path,
		func(b []byte) ([]byte, error) { return config.RemoveMirrorText(b, name) },
		config.CheckMirrorRemoved(name))
	if err != nil {
		return err
	}
	if err := c.b.Reload(); err != nil {
		return fmt.Errorf("config.toml was updated but the reload failed: %w", err)
	}
	return nil
}

// mirror del NAME: stop mirroring. The repository stays, read-only.
func mirrorDel(c *call) error {
	pos := c.args
	ms, err := c.mirrors()
	if err != nil {
		return err
	}
	name, err := repoName(pos[0])
	if err != nil {
		return err
	}
	m, ok := c.b.Config().FindMirror(name)
	if !ok {
		return fmt.Errorf("%s is not a configured mirror", name)
	}
	if err := c.removeMirrorFromConfig(name); err != nil {
		return err
	}
	_ = ms.Forget(name)
	c.publish(events.TypeMirrorDel, name, events.ChangeData{Before: m.Upstream})
	c.printf("stopped mirroring %s; the repository is kept read-only\n", name)
	c.printf("(`functl mirror convert %s` makes it pushable, `functl repo delete %s` trashes it)\n", name, name)
	return nil
}

// mirror convert NAME: turn a mirror into an ordinary, pushable repository,
// keeping every ref.
func mirrorConvert(c *call) error {
	ms, err := c.mirrors()
	if err != nil {
		return err
	}
	meta, _, err := c.repoArgs()
	if err != nil {
		return err
	}
	name := meta.Name
	upstream := ""
	if m, ok := c.b.Config().FindMirror(name); ok {
		upstream = m.Upstream
		if err := c.removeMirrorFromConfig(name); err != nil {
			return err
		}
	} else if !meta.Mirror {
		return fmt.Errorf("%s is not a mirror", name)
	}
	// Either config.toml or the flag said mirror, so this is always a change,
	// even for a repo whose flag was already cleared.
	err = c.update(name, events.TypeMirrorConvert, "mirror",
		func(string, string) any {
			return events.ChangeData{Before: upstream, Note: "now an ordinary repository"}
		},
		func(m *repo.Meta) (string, string, error) { m.Mirror = false; return "on", "off", nil })
	if err != nil {
		return err
	}
	_ = ms.Forget(name)
	// The generic change line (mirror "on" → "off") doesn't say what that
	// means for the admin: spell it out.
	c.printf("%s is now an ordinary repository; pushes are accepted\n", name)
	return nil
}

// mirrorStatus is the status line for mirrors.
func mirrorStatus(b *Backend) string {
	if b.Mirrors == nil {
		return "off"
	}
	list := b.Mirrors.List()
	var outOfSync, syncing []string
	var next time.Time
	nextName := ""
	for _, s := range list {
		switch s.Sync {
		case mirror.OutOfSync:
			outOfSync = append(outOfSync, s.Config.Name)
		case mirror.Syncing:
			syncing = append(syncing, s.Config.Name)
		}
		if nextName == "" || s.State.NextSync.Before(next) {
			next, nextName = s.State.NextSync, s.Config.Name
		}
	}
	out := fmt.Sprintf("%d configured", len(list))
	if nextName != "" {
		when := "now"
		if next.After(time.Now()) {
			when = "in " + time.Until(next).Round(time.Minute).String()
		}
		out += fmt.Sprintf(", next %s %s", nextName, when)
	}
	if len(syncing) > 0 {
		out += ", syncing: " + strings.Join(syncing, ", ")
	}
	if len(outOfSync) > 0 {
		out += ", out of sync: " + strings.Join(outOfSync, ", ")
	}
	return out
}

// mirrorCommand is `functl mirror ...`. Anyone may start a sync (it only
// fetches what the upstream already has, sooner than the schedule would);
// which mirrors there are, and listing them with their upstreams, is the
// admins'.
func (t *tree) mirrorCommand() *cobra.Command {
	var wait bool
	sync := t.leaf("sync <name>", "start syncing a mirror now", cobra.ExactArgs(1),
		func(c *call) error { return mirrorSync(c, wait) })
	sync.Flags().BoolVar(&wait, "wait", false, "wait for the sync to finish and show what changed")
	if !t.id.Admin {
		return group("mirror", "sync mirrors of upstream repositories", sync)
	}

	var add mirrorAddFlags
	addCmd := t.adminLeaf("add <name> <upstream>", "mirror an upstream (edits config.toml)", cobra.ExactArgs(2),
		func(c *call) error { return mirrorAdd(c, add) })
	flags := addCmd.Flags()
	flags.StringVar(&add.cadence, "cadence", "", "how often to sync, such as 6h (default repos.mirror_cadence)")
	flags.BoolVar(&add.timestamp, "timestamp", false, "keep timestamp refs of branch tips")
	flags.StringVar(&add.timestampBranches, "timestamp-branch", "", "comma-separated branches to timestamp (default: upstream's default branch)")
	flags.StringVar(&add.tokenEnv, "token-env", "", "environment variable holding an HTTP token")
	flags.StringVar(&add.tokenFile, "token-file", "", "file holding an HTTP token")
	flags.StringVar(&add.sshKey, "ssh-key", "", "SSH private key for the upstream")
	flags.StringVar(&add.knownHosts, "ssh-known-hosts", "", "known_hosts file pinning the upstream's host key")

	return group("mirror", "manage mirrors of upstream repositories",
		t.adminLeaf("list", "list mirrors with their last and next sync", cobra.NoArgs, mirrorList),
		addCmd,
		sync,
		t.adminLeaf("del <name>", "stop mirroring; the repository stays, read-only", cobra.ExactArgs(1), mirrorDel),
		t.adminLeaf("convert <name>", "make a mirror an ordinary, pushable repository", cobra.ExactArgs(1), mirrorConvert),
	)
}
