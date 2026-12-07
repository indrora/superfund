package functl

import (
	"flag"
	"fmt"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/repo"
)

func repoList(c *call) error {
	fs := flag.NewFlagSet("repo list", flag.ContinueOnError)
	all := fs.Bool("all", false, "include the trash")
	if _, err := c.parse(fs, 0, 0); err != nil {
		return err
	}
	metas, err := c.b.Repos.List()
	if err != nil {
		return err
	}
	tw := c.table()
	fmt.Fprintln(tw, "NAME\tVISIBILITY\tFLAGS\tCREATED\tDESCRIPTION")
	for _, m := range metas {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", m.Name, m.Visibility, flags(m), fmtTime(m.Created), m.Description)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if *all {
		c.printf("\n")
		return trashTable(c)
	}
	return nil
}

func flags(m repo.Meta) string {
	var f []string
	if m.Mirror {
		f = append(f, "mirror")
	}
	if m.Locked {
		f = append(f, "locked")
	}
	if m.GlobalLog != nil {
		f = append(f, "global-log="+fmtBool(m.GlobalLog))
	}
	if m.Hooks != (repo.HookOverrides{}) {
		f = append(f, "hooks*")
	}
	if len(f) == 0 {
		return "-"
	}
	return strings.Join(f, ",")
}

func repoShow(c *call) error {
	m, _, err := c.repoArgs(nil, 1, 1)
	if err != nil {
		return err
	}
	head, err := c.b.Repos.HEAD(m.Name)
	headStr := head.Short()
	if err != nil {
		headStr = "? (" + err.Error() + ")"
	}
	branches, tags := 0, 0
	if gr, err := c.b.Repos.Open(m.Name); err == nil {
		if iter, err := gr.Storer.IterReferences(); err == nil {
			_ = iter.ForEach(func(r *plumbing.Reference) error {
				switch {
				case r.Name().IsBranch():
					branches++
				case r.Name().IsTag():
					tags++
				}
				return nil
			})
		}
	}
	gen, _ := c.b.Repos.RefGen(m.Name)
	cfg := c.b.Config().Server.Hooks

	tw := c.table()
	row := func(k, v string) { fmt.Fprintf(tw, "%s\t%s\n", k, v) }
	row("name", m.Name)
	row("description", m.Description)
	row("visibility", string(m.Visibility))
	row("mirror", fmtBool(&m.Mirror))
	row("locked", fmtBool(&m.Locked))
	row("global log", fmt.Sprintf("%v (%s)", m.ShowInGlobalLog(), fmtBool(m.GlobalLog)))
	row("created", fmtTime(m.Created))
	row("HEAD", headStr)
	row("branches / tags", fmt.Sprintf("%d / %d", branches, tags))
	row("ref generation", fmt.Sprint(gen))
	row("hooks", hookSummary(m.Hooks, cfg))
	row("path", c.b.Repos.Path(m.Name))
	return tw.Flush()
}

func hookSummary(h repo.HookOverrides, def config.HooksConfig) string {
	enabled := def.RunHooks
	if h.Enabled != nil {
		enabled = *h.Enabled
	}
	timeout := def.Timeout
	if h.Timeout != nil {
		timeout = *h.Timeout
	}
	maxOut := def.MaxOutput
	if h.MaxOutput != nil {
		maxOut = *h.MaxOutput
	}
	s := fmt.Sprintf("enabled=%v timeout=%s max-output=%s", enabled, timeout, maxOut)
	if h != (repo.HookOverrides{}) {
		s += " (overridden)"
	}
	if h.Enabled != nil && *h.Enabled && !def.RunHooks {
		s += "; note: server.hooks.run_hooks is off, which wins"
	}
	return s
}

func repoCreate(c *call) error {
	fs := flag.NewFlagSet("repo create", flag.ContinueOnError)
	desc := fs.String("description", "", "description")
	unlisted := fs.Bool("unlisted", false, "hide from listings")
	pos, err := c.parse(fs, 1, 1)
	if err != nil {
		return err
	}
	name, err := repoName(pos[0])
	if err != nil {
		return err
	}
	if err := c.notMirrorName(name); err != nil {
		return err
	}
	vis := repo.Public
	if *unlisted {
		vis = repo.Unlisted
	}
	m, err := c.b.Repos.Create(name, repo.CreateOptions{Description: *desc, Visibility: vis})
	if err != nil {
		return err
	}
	c.publish(events.TypeRepoCreate, name, events.ChangeData{Note: "created by functl", After: string(vis)})
	c.printf("created %s (%s)\n", m.Name, m.Visibility)
	return nil
}

func repoRename(c *call) error {
	m, pos, err := c.repoArgs(nil, 2, 2)
	if err != nil {
		return err
	}
	if m.Mirror {
		return fmt.Errorf("%s is a mirror; mirrors are named in config.toml", m.Name)
	}
	newName, err := repoName(pos[0])
	if err != nil {
		return err
	}
	if err := c.notMirrorName(newName); err != nil {
		return err
	}
	if _, err := c.b.Repos.Rename(m.Name, newName); err != nil {
		return inUse(m.Name, err)
	}
	moved, err := c.b.Events.MoveRepo(m.Name, newName)
	if err != nil {
		c.printf("warning: renamed, but moving its event log failed after %d events: %v\n", moved, err)
	}
	c.publish(events.TypeRepoRename, newName, events.ChangeData{Before: m.Name, After: newName})
	c.printf("renamed %s → %s (%d events moved)\n", m.Name, newName, moved)
	return nil
}

func repoDescribe(c *call) error {
	// Free text: everything after the name, untouched by flag parsing.
	if len(c.args) < 1 {
		return usagef("missing repository name")
	}
	m, err := c.liveRepo(c.args[0])
	if err != nil {
		return err
	}
	// repo.Manager refuses multi-line, control-character and overlong text.
	text := strings.TrimSpace(strings.Join(c.args[1:], " "))
	return c.update(m.Name, events.TypeRepoSet, "description", nil, func(m *repo.Meta) (string, string, error) {
		before := m.Description
		m.Description = text
		return before, text, nil
	})
}

func repoVisibility(c *call) error {
	m, pos, err := c.repoArgs(nil, 2, 2)
	if err != nil {
		return err
	}
	vis, err := repo.ParseVisibility(pos[0])
	if err != nil {
		return usagef("%v", err)
	}
	return c.update(m.Name, events.TypeRepoVisibility, "visibility", nil, func(m *repo.Meta) (string, string, error) {
		before := string(m.Visibility)
		m.Visibility = vis
		return before, string(vis), nil
	})
}

func repoSetHead(c *call) error {
	m, pos, err := c.repoArgs(nil, 2, 2)
	if err != nil {
		return err
	}
	branch := plumbing.NewBranchReferenceName(strings.TrimPrefix(pos[0], "refs/heads/"))
	gr, err := c.b.Repos.Open(m.Name)
	if err != nil {
		return err
	}
	if _, err := gr.Storer.Reference(branch); err != nil {
		return fmt.Errorf("%s has no branch %q", m.Name, branch.Short())
	}
	old, _ := c.b.Repos.HEAD(m.Name)
	if old == branch {
		c.printf("%s: HEAD is already %s\n", m.Name, branch.Short())
		return nil
	}
	if err := c.b.Repos.SetHEAD(m.Name, branch.Short()); err != nil {
		return err
	}
	if _, err := c.b.Repos.BumpRefGen(m.Name); err != nil {
		c.b.Log.Warn("refgen bump failed", "repo", m.Name, "err", err)
	}
	c.publish(events.TypeRepoSet, m.Name, events.ChangeData{Field: "HEAD", Before: old.Short(), After: branch.Short()})
	c.printf("%s: HEAD %s → %s\n", m.Name, old.Short(), branch.Short())
	return nil
}

func repoSet(c *call) error {
	m, pos, err := c.repoArgs(nil, 3, 3)
	if err != nil {
		return err
	}
	switch pos[0] {
	case "global-log":
		v, err := onOff(pos[1])
		if err != nil {
			return err
		}
		return c.update(m.Name, events.TypeRepoSet, "global-log", nil, func(m *repo.Meta) (string, string, error) {
			before := fmtBool(m.GlobalLog)
			m.GlobalLog = v
			return before, fmtBool(v), nil
		})
	default:
		return usagef("unknown setting %q (known: global-log)", pos[0])
	}
}

func repoHooks(c *call) error {
	fs := flag.NewFlagSet("repo hooks", flag.ContinueOnError)
	enabled := fs.String("enabled", "", "on, off or default")
	timeout := fs.String("timeout", "", "duration, or default")
	maxOut := fs.String("max-output", "", "size, or default")
	reset := fs.Bool("reset", false, "remove all overrides")
	m, _, err := c.repoArgs(fs, 1, 1)
	if err != nil {
		return err
	}
	def := c.b.Config().Server.Hooks
	if *enabled == "" && *timeout == "" && *maxOut == "" && !*reset {
		c.printf("%s: %s\n", m.Name, hookSummary(m.Hooks, def))
		return nil
	}

	var next repo.HookOverrides
	if !*reset {
		next = m.Hooks
		if *enabled != "" {
			if next.Enabled, err = onOff(*enabled); err != nil {
				return err
			}
		}
		if *timeout != "" {
			next.Timeout = nil
			if *timeout != "default" {
				d, err := config.ParseDuration(*timeout)
				if err != nil || d <= 0 {
					return usagef("bad --timeout %q", *timeout)
				}
				next.Timeout = &d
			}
		}
		if *maxOut != "" {
			next.MaxOutput = nil
			if *maxOut != "default" {
				sz, err := config.ParseSize(*maxOut)
				if err != nil || sz <= 0 {
					return usagef("bad --max-output %q", *maxOut)
				}
				next.MaxOutput = &sz
			}
		}
	}
	return c.update(m.Name, events.TypeRepoSet, "hooks", nil, func(m *repo.Meta) (string, string, error) {
		before := hookSummary(m.Hooks, def)
		m.Hooks = next
		return before, hookSummary(next, def), nil
	})
}

func repoLock(c *call) error   { return setLocked(c, true) }
func repoUnlock(c *call) error { return setLocked(c, false) }

func setLocked(c *call, locked bool) error {
	m, _, err := c.repoArgs(nil, 1, 1)
	if err != nil {
		return err
	}
	typ := events.TypeRepoUnlock
	if locked {
		typ = events.TypeRepoLock
	}
	// Lock events carry no payload; the type says it all.
	noData := func(string, string) any { return nil }
	return c.update(m.Name, typ, "locked", noData, func(m *repo.Meta) (string, string, error) {
		before := fmtBool(&m.Locked)
		m.Locked = locked
		return before, fmtBool(&locked), nil
	})
}

func repoDelete(c *call) error {
	m, _, err := c.repoArgs(nil, 1, 1)
	if err != nil {
		return err
	}
	if err := c.notMirrorName(m.Name); err != nil {
		return err
	}
	e, err := c.b.Repos.Delete(m.Name, c.id.Key.Name())
	if err != nil {
		return inUse(m.Name, err)
	}
	c.publish(events.TypeRepoDelete, m.Name, events.ChangeData{Note: "trash " + e.ID})
	c.printf("moved %s to the trash as %s (purged after %s; `functl trash restore %s` to undo)\n",
		m.Name, e.ID, c.b.Config().Repos.TrashRetention, e.ID)
	return nil
}
