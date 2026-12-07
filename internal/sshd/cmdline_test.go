package sshd

import (
	"slices"
	"testing"
)

func TestSplitCommand(t *testing.T) {
	good := map[string][]string{
		`git-upload-pack '/repo/x.git'`:         {"git-upload-pack", "/repo/x.git"},
		`git-receive-pack 'it'\''s.git'`:        {"git-receive-pack", "it's.git"},
		`git upload-pack "/repo/x.git"`:         {"git", "upload-pack", "/repo/x.git"},
		`functl key add "ssh-ed25519 AAAA c"`:   {"functl", "key", "add", "ssh-ed25519 AAAA c"},
		`  a   b	c  `:                           {"a", "b", "c"},
		`a\ b`:                                  {"a b"},
		`"x\"y" "a\b"`:                          {`x"y`, `a\b`},
		`''`:                                    {""},
		`functl repo describe r "a 'quoted' x"`: {"functl", "repo", "describe", "r", "a 'quoted' x"},
	}
	for in, want := range good {
		got, err := splitCommand(in)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("splitCommand(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		`a; rm -rf /`, `a && b`, `a | b`, `a > f`, `$(x)`, "`x`", `a $HOME`,
		"a\nb", `'unterminated`, `"unterminated`, `trailing\`,
	} {
		if got, err := splitCommand(in); err == nil {
			t.Errorf("splitCommand(%q) = %q; want error", in, got)
		}
	}
	// Metacharacters are fine when quoted.
	if got, err := splitCommand(`functl repo describe r 'a; b | c'`); err != nil || got[4] != "a; b | c" {
		t.Errorf("quoted metachars: %q %v", got, err)
	}
}
