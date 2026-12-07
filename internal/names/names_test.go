package names

import (
	"errors"
	"testing"
)

func TestNormalize(t *testing.T) {
	good := map[string]string{
		"myrepo":       "myrepo",
		"MyRepo":       "myrepo",
		"myrepo.git":   "myrepo",
		"a":            "a",
		"0day":         "0day",
		"foo.bar-baz_": "foo.bar-baz_",
		"  spaced  ":   "spaced",
	}
	for in, want := range good {
		got, err := Normalize(in)
		if err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", in, got, err, want)
		}
	}

	bad := []string{
		"", ".git", "-leading", ".hidden", "_x", "a/b", "a..b", "x.lock",
		"x.git.git", "trailing.", "con", "CON.git", "lpt1", "sp ace",
		"ünicode", string(make([]byte, 101)),
	}
	for _, in := range bad {
		if got, err := Normalize(in); err == nil {
			t.Errorf("Normalize(%q) = %q; want error", in, got)
		} else if !errors.Is(err, ErrInvalid) {
			t.Errorf("Normalize(%q) error %v does not wrap ErrInvalid", in, err)
		}
	}
}

func TestFromClientPath(t *testing.T) {
	good := map[string]string{
		"/repo/myrepo.git": "myrepo",
		"repo/myrepo.git":  "myrepo",
		"/myrepo.git":      "myrepo",
		"myrepo.git":       "myrepo",
		"myrepo":           "myrepo",
		"/repo/repo.git":   "repo",
		"/repo.git":        "repo",
	}
	for in, want := range good {
		got, err := FromClientPath(in)
		if err != nil || got != want {
			t.Errorf("FromClientPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"/a/b.git", "/repo/a/b.git", "/Repo/X.git", "../etc/passwd", "/repo/", ""} {
		if got, err := FromClientPath(in); err == nil {
			t.Errorf("FromClientPath(%q) = %q; want error", in, got)
		}
	}
}
