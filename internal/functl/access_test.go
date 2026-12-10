package functl

import (
	"strings"
	"testing"

	"github.com/indrora/superfund/internal/repo"
)

// Someone who is not an admin gets a tree without the admin commands: they
// are not in the help, and running one is the same usage error as running a
// word that was never a command.
func TestUserTreeHasNoAdminCommands(t *testing.T) {
	fx := newFixture(t)
	fx.ok("repo", "create", "proj") // by the admin
	fx.as = fx.user

	help := fx.ok("help")
	for _, want := range []string{"repo", "mirror", "cache"} {
		if !strings.Contains(help, "\n  "+want+" ") {
			t.Errorf("user help lacks %q:\n%s", want, help)
		}
	}
	for _, hidden := range []string{"key", "trash", "log", "status", "config", "reindex"} {
		if strings.Contains(help, "\n  "+hidden+" ") {
			t.Errorf("user help lists %q:\n%s", hidden, help)
		}
	}
	repoHelp := fx.ok("repo")
	for _, want := range []string{"list", "show", "create", "rename", "describe", "set-head", "set", "hooks", "delete"} {
		if !strings.Contains(repoHelp, "\n  "+want+" ") {
			t.Errorf("user repo help lacks %q:\n%s", want, repoHelp)
		}
	}
	for _, hidden := range []string{"visibility", "lock", "unlock"} {
		if strings.Contains(repoHelp, "\n  "+hidden+" ") {
			t.Errorf("user repo help lists %q:\n%s", hidden, repoHelp)
		}
	}
	if out := fx.ok("mirror"); !strings.Contains(out, "sync") || strings.Contains(out, "convert") || strings.Contains(out, "\n  list ") {
		t.Errorf("user mirror help:\n%s", out)
	}
	if out := fx.ok("help", "repo", "create"); strings.Contains(out, "--unlisted") {
		t.Errorf("user help offers --unlisted:\n%s", out)
	}
	if out := fx.ok("help", "repo", "list"); strings.Contains(out, "--all") {
		t.Errorf("user help offers --all:\n%s", out)
	}
	// `help <admin command>` says no more than `help <nonsense>`.
	if out, errs, _ := fx.run("help", "key"); strings.Contains(out+errs, "allow a key to push") {
		t.Errorf("help key as a user:\n%s%s", out, errs)
	}

	// Exactly what `functl frobnicate` gets: exit 2, unknown command.
	for _, args := range [][]string{
		{"key", "list"},
		{"key", "add", "ssh-ed25519", "AAAA"},
		{"trash", "list"},
		{"log"},
		{"status"},
		{"config", "reload"},
		{"reindex"},
		{"repo", "visibility", "proj", "unlisted"},
		{"repo", "lock", "proj"},
		{"repo", "unlock", "proj"},
		{"mirror", "list"},
		{"mirror", "add", "m", "https://example.com/m.git"},
		{"mirror", "del", "upstream"},
		{"mirror", "convert", "upstream"},
	} {
		fx.fail(2, "unknown command", args...)
	}
	// With a flag, Cobra trips over the flag before the word; an admin
	// command must get the very answer a word that is no command gets.
	_, hidden, hiddenCode := fx.run("trash", "purge", "--expired")
	_, nonsense, nonsenseCode := fx.run("frobnicate", "purge", "--expired")
	if hidden != nonsense || hiddenCode != nonsenseCode || hiddenCode != 2 {
		t.Errorf("trash purge --expired: exit %d %q; nonsense: exit %d %q", hiddenCode, hidden, nonsenseCode, nonsense)
	}
	// Admin flags are unknown flags.
	fx.fail(2, "unknown flag: --all", "repo", "list", "--all")
	fx.fail(2, "unknown flag: --unlisted", "repo", "create", "hidden", "--unlisted")
	// Flushing everything is the admins': the repo is not optional.
	fx.fail(2, "usage: functl cache flush <repo>", "cache", "flush")

	// Nothing above changed anything.
	if m, err := fx.b.Repos.Get("proj"); err != nil || m.Locked || m.Visibility != repo.Public {
		t.Fatalf("proj = %+v %v", m, err)
	}
	if fx.b.Repos.Exists("hidden") || fx.reloads != 0 {
		t.Fatalf("an admin command ran for a user (reloads %d)", fx.reloads)
	}

	// The admin's tree is whole.
	fx.as = fx.admin
	for _, args := range [][]string{{"key", "list"}, {"trash", "list"}, {"status"}, {"log"}, {"repo", "list", "--all"}, {"cache", "flush"}} {
		fx.ok(args...)
	}
}

// What a user does have works, and is recorded under their name.
func TestUserCommands(t *testing.T) {
	fx := newFixture(t)
	fx.as = fx.user

	fx.ok("repo", "create", "mine", "--description", "first")
	if ev := fx.lastEvent("mine"); ev.Actor.Name != fx.user.Key.Name() || ev.Actor.Fingerprint != fx.user.Key.Fingerprint {
		t.Fatalf("create attributed to %+v", ev.Actor)
	}
	fx.ok("repo", "describe", "mine", "second", "thoughts")
	if m, _ := fx.b.Repos.Get("mine"); m.Description != "second thoughts" {
		t.Fatalf("description = %q", m.Description)
	}
	fx.ok("repo", "set", "mine", "global-log", "off")
	fx.ok("repo", "hooks", "mine", "--timeout", "5m")
	fx.fail(1, "no branch", "repo", "set-head", "mine", "dev")
	if out := fx.ok("repo", "list"); !strings.Contains(out, "mine") {
		t.Fatalf("list:\n%s", out)
	}
	// Server paths are for those who run the server.
	if out := fx.ok("repo", "show", "mine"); !strings.Contains(out, "second thoughts") || strings.Contains(out, "path") {
		t.Fatalf("show as a user:\n%s", out)
	}
	fx.ok("cache", "flush", "mine")
	fx.ok("repo", "rename", "mine", "ours")
	// The sync command is there; this fixture just has no mirror service.
	fx.fail(1, "mirroring is not available", "mirror", "sync", "upstream")

	out := fx.ok("repo", "delete", "ours")
	if !strings.Contains(out, "an admin can bring it back") {
		t.Fatalf("delete said %q", out)
	}
	trash, _ := fx.b.Repos.Trash()
	if len(trash) != 1 || trash[0].By != fx.user.Key.Name() {
		t.Fatalf("trash = %+v", trash)
	}
	fx.fail(2, "unknown command", "trash", "restore", trash[0].ID)
}

// A user changes a repository with functl only if they may push to it.
func TestUserCannotChangeWhatTheyCannotPush(t *testing.T) {
	fx := newFixture(t)
	fx.ok("repo", "create", "proj", "--description", "kept")
	fx.ok("repo", "lock", "proj")

	fx.as = fx.user
	changes := [][]string{
		{"repo", "describe", "proj", "changed"},
		{"repo", "rename", "proj", "other"},
		{"repo", "set-head", "proj", "main"},
		{"repo", "set", "proj", "global-log", "off"},
		{"repo", "hooks", "proj", "--enabled", "off"},
		{"repo", "delete", "proj"},
	}
	for _, args := range changes {
		fx.fail(1, "proj is locked", args...)
	}
	// Reading is still fine.
	fx.ok("repo", "show", "proj")
	fx.ok("repo", "hooks", "proj")
	// Mirrors are read-only to everyone who isn't an admin, settings included.
	fx.fail(1, "mirror", "repo", "describe", "upstream", "changed")

	m, err := fx.b.Repos.Get("proj")
	if err != nil || m.Description != "kept" || !m.Locked || m.GlobalLog != nil || m.Hooks != (repo.HookOverrides{}) {
		t.Fatalf("locked repo changed: %+v %v", m, err)
	}

	// Unlocked by an admin, it is the user's to change again.
	fx.as = fx.admin
	fx.ok("repo", "unlock", "proj")
	fx.as = fx.user
	fx.ok("repo", "describe", "proj", "changed")

	// Without the push rules nobody can tell who may push: refuse (the
	// admin is never asked).
	fx.b.CanPush = nil
	fx.f = New(fx.b)
	fx.fail(1, "only admins can", "repo", "describe", "proj", "again")
	fx.as = fx.admin
	fx.ok("repo", "describe", "proj", "again")
}
