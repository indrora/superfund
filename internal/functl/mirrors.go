package functl

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/mirror"
	"github.com/indrora/superfund/internal/repo"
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
	if _, err := c.noFlags(0, 0); err != nil {
		return err
	}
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
func mirrorSync(c *call) error {
	fs := flag.NewFlagSet("mirror sync", flag.ContinueOnError)
	wait := fs.Bool("wait", false, "wait for the sync to finish and show what changed")
	pos, err := c.parse(fs, 1, 1)
	if err != nil {
		return err
	}
	ms, err := c.mirrors()
	if err != nil {
		return err
	}
	name, err := repoName(pos[0])
	if err != nil {
		return err
	}
	if !*wait {
		started, err := ms.Start(name, c.id.Actor())
		if err != nil {
			return err
		}
		if started {
			c.printf("sync of %s started", name)
		} else {
			c.printf("%s is already syncing", name)
		}
		c.printf("; see `functl mirror list` or `functl log %s`, or use --wait\n", name)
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
func mirrorAdd(c *call) error {
	fs := flag.NewFlagSet("mirror add", flag.ContinueOnError)
	cadence := fs.String("cadence", "", "how often to sync (default repos.mirror_cadence)")
	timestamp := fs.Bool("timestamp", false, "keep timestamp refs of branch tips")
	tsBranches := fs.String("timestamp-branch", "", "comma-separated branches to timestamp (default: upstream's default branch)")
	tokenEnv := fs.String("token-env", "", "environment variable holding an HTTP token")
	tokenFile := fs.String("token-file", "", "file holding an HTTP token")
	sshKey := fs.String("ssh-key", "", "SSH private key for the upstream")
	knownHosts := fs.String("ssh-known-hosts", "", "known_hosts file pinning the upstream's host key")
	pos, err := c.parse(fs, 2, 2)
	if err != nil {
		return err
	}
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
	m := config.MirrorConfig{Name: name, Upstream: pos[1], Timestamp: *timestamp,
		AuthTokenEnv: *tokenEnv, AuthTokenFile: *tokenFile, SSHKey: *sshKey, SSHKnownHosts: *knownHosts}
	if *cadence != "" {
		var d config.Duration
		if err := d.UnmarshalText([]byte(*cadence)); err != nil || d <= 0 {
			return usagef("--cadence %q: want a duration like 6h or 1d", *cadence)
		}
		m.Cadence = d
	}
	if *tsBranches != "" {
		for b := range strings.SplitSeq(*tsBranches, ",") {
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
	pos, err := c.noFlags(1, 1)
	if err != nil {
		return err
	}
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
	meta, _, err := c.repoArgs(nil, 1, 1)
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
