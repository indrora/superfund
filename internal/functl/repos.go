package functl

import (
	"fmt"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/repo"
	"github.com/spf13/cobra"
)

func repoList(c *call, all bool) error {
	if all && !c.id.Admin {
		return errAdminOnly // the trash is the admins'; the flag isn't offered either
	}
	metas, err := c.b.Repos.List()
	if err != nil {
		return err
	}
	tw := c.table()
	fmt.Fprintln(tw, "NAME\tVISIBILITY\tFLAGS\tCREATED\tDESCRIPTION")
	for _, m := range metas {
		row(tw, m.Name, string(m.Visibility), flags(m), fmtTime(m.Created), m.Description)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if all {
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
	m, _, err := c.repoArgs()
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
	field := func(k, v string) { row(tw, k, v) }
	field("name", m.Name)
	field("description", m.Description)
	field("visibility", string(m.Visibility))
	field("mirror", fmtBool(&m.Mirror))
	field("locked", fmtBool(&m.Locked))
	field("global log", fmt.Sprintf("%v (%s)", m.ShowInGlobalLog(), fmtBool(m.GlobalLog)))
	field("created", fmtTime(m.Created))
	field("HEAD", headStr)
	field("branches / tags", fmt.Sprintf("%d / %d", branches, tags))
	field("ref generation", fmt.Sprint(gen))
	field("hooks", hookSummary(m.Hooks, cfg))
	if c.id.Admin {
		// Where things are on the server's disk is for those who run it.
		field("path", c.b.Repos.Path(m.Name))
	}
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

func repoCreate(c *call, description string, unlisted bool) error {
	pos := c.args
	if unlisted && !c.id.Admin {
		return errAdminOnly // hiding is the admins'; the flag isn't offered either
	}
	name, err := repoName(pos[0])
	if err != nil {
		return err
	}
	if err := c.notMirrorName(name); err != nil {
		return err
	}
	vis := repo.Public
	if unlisted {
		vis = repo.Unlisted
	}
	m, err := c.b.Repos.Create(name, repo.CreateOptions{Description: description, Visibility: vis})
	if err != nil {
		return err
	}
	c.publish(events.TypeRepoCreate, name, events.ChangeData{Note: "created by functl", After: string(vis)})
	c.printf("created %s (%s)\n", m.Name, m.Visibility)
	return nil
}

func repoRename(c *call) error {
	m, pos, err := c.repoArgs()
	if err != nil {
		return err
	}
	if m.Mirror {
		return fmt.Errorf("%s is a mirror; mirrors are named in config.toml", m.Name)
	}
	if err := c.mayChange(m); err != nil {
		return err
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
	// Free text: everything after the name, untouched by flag parsing (see
	// repoCommand, which turns interspersed flags off for this command).
	m, err := c.liveRepo(c.args[0])
	if err != nil {
		return err
	}
	if err := c.mayChange(m); err != nil {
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
	m, pos, err := c.repoArgs()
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
	m, pos, err := c.repoArgs()
	if err != nil {
		return err
	}
	if err := c.mayChange(m); err != nil {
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
	m, pos, err := c.repoArgs()
	if err != nil {
		return err
	}
	if err := c.mayChange(m); err != nil {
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

// hookFlags are the flags of `repo hooks`. An empty string means the flag
// was not given, which leaves that override as it is.
type hookFlags struct {
	enabled   string
	timeout   string
	maxOutput string
	reset     bool
}

func repoHooks(c *call, opts hookFlags) error {
	m, _, err := c.repoArgs()
	if err != nil {
		return err
	}
	def := c.b.Config().Server.Hooks
	if opts.enabled == "" && opts.timeout == "" && opts.maxOutput == "" && !opts.reset {
		c.printf("%s: %s\n", m.Name, hookSummary(m.Hooks, def))
		return nil
	}

	// Showing the settings is for everyone; changing them is not.
	if err := c.mayChange(m); err != nil {
		return err
	}

	var next repo.HookOverrides
	if !opts.reset {
		next = m.Hooks
		if opts.enabled != "" {
			if next.Enabled, err = onOff(opts.enabled); err != nil {
				return err
			}
		}
		if opts.timeout != "" {
			next.Timeout = nil
			if opts.timeout != "default" {
				d, err := config.ParseDuration(opts.timeout)
				if err != nil || d <= 0 {
					return usagef("bad --timeout %q", opts.timeout)
				}
				next.Timeout = &d
			}
		}
		if opts.maxOutput != "" {
			next.MaxOutput = nil
			if opts.maxOutput != "default" {
				sz, err := config.ParseSize(opts.maxOutput)
				if err != nil || sz <= 0 {
					return usagef("bad --max-output %q", opts.maxOutput)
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
	m, _, err := c.repoArgs()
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
	m, _, err := c.repoArgs()
	if err != nil {
		return err
	}
	if err := c.notMirrorName(m.Name); err != nil {
		return err
	}
	if err := c.mayChange(m); err != nil {
		return err
	}
	e, err := c.b.Repos.Delete(m.Name, c.id.Key.Name())
	if err != nil {
		return inUse(m.Name, err)
	}
	c.publish(events.TypeRepoDelete, m.Name, events.ChangeData{Note: "trash " + e.ID})
	undo := fmt.Sprintf("`functl trash restore %s` to undo", e.ID)
	if !c.id.Admin {
		// The trash commands are the admins'.
		undo = fmt.Sprintf("an admin can bring it back with `functl trash restore %s`", e.ID)
	}
	c.printf("moved %s to the trash as %s (purged after %s; %s)\n",
		m.Name, e.ID, c.b.Config().Repos.TrashRetention, undo)
	return nil
}

// repoCommand is `functl repo ...`. Hiding (visibility, create --unlisted),
// locking and the trash (list --all) are the admins'; the rest is for
// everyone, on the repositories they may push to (call.mayChange).
func (t *tree) repoCommand() *cobra.Command {
	var all bool
	list := t.leaf("list", "list repositories", cobra.NoArgs,
		func(c *call) error { return repoList(c, all) })
	if t.id.Admin {
		list.Flags().BoolVar(&all, "all", false, "also list the trash")
	}

	var description string
	var unlisted bool
	create := t.leaf("create <name>", "create an empty repository", cobra.ExactArgs(1),
		func(c *call) error { return repoCreate(c, description, unlisted) })
	create.Flags().StringVar(&description, "description", "", "the repository's description")
	if t.id.Admin {
		create.Flags().BoolVar(&unlisted, "unlisted", false, "hide it from listings")
	}

	describe := t.leaf("describe <name> [text...]", "set the description (no text clears it)",
		cobra.MinimumNArgs(1), repoDescribe)
	// The description is free text: stop looking for flags at the name, so
	// `repo describe tool --fast parser` describes it as "--fast parser"
	// and doesn't fail on an unknown flag.
	describe.Flags().SetInterspersed(false)

	var hooks hookFlags
	hooksCmd := t.leaf("hooks <name>", "show or override hook settings", cobra.ExactArgs(1),
		func(c *call) error { return repoHooks(c, hooks) })
	hooksCmd.Flags().StringVar(&hooks.enabled, "enabled", "", "on, off or default")
	hooksCmd.Flags().StringVar(&hooks.timeout, "timeout", "", "a duration such as 5m, or default")
	hooksCmd.Flags().StringVar(&hooks.maxOutput, "max-output", "", "a size such as 4MiB, or default")
	hooksCmd.Flags().BoolVar(&hooks.reset, "reset", false, "remove all overrides")

	return group("repo", "manage repositories",
		list,
		t.leaf("show <name>", "show one repository's settings", cobra.ExactArgs(1), repoShow),
		create,
		t.leaf("rename <old> <new>", "rename a repository (its event log moves too)", cobra.ExactArgs(2), repoRename),
		describe,
		t.adminLeaf("visibility <name> public|unlisted", "list or hide a repository", cobra.ExactArgs(2), repoVisibility),
		t.leaf("set-head <name> <branch>", "change the default branch", cobra.ExactArgs(2), repoSetHead),
		t.leaf("set <name> global-log on|off|default", "show or hide its events in the global log", cobra.ExactArgs(3), repoSet),
		hooksCmd,
		t.adminLeaf("lock <name>", "refuse pushes from non-admins", cobra.ExactArgs(1), repoLock),
		t.adminLeaf("unlock <name>", "allow pushes again", cobra.ExactArgs(1), repoUnlock),
		t.leaf("delete <name>", "move a repository to the trash", cobra.ExactArgs(1), repoDelete),
	)
}
