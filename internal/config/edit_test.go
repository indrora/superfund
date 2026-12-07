package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const editBase = `# My server.
[server]
name = "test"

[repos]
keyfile = "keys"
root = "data"

# The first mirror.
[[repos.mirror]]
name = "one"
upstream = "https://example.com/one.git"
timestamp_branch = [
  "main",
]
timestamp = true

# Mirror two, with a comment.
[[repos.mirror]]
name = 'two'   # single quotes
upstream = "git+https://example.com/two.git"

[log]
retention = "30d"
`

func writeConfig(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRemoveMirrorText(t *testing.T) {
	p := writeConfig(t, editBase)
	err := EditFile(p, func(b []byte) ([]byte, error) { return RemoveMirrorText(b, "one") }, CheckMirrorRemoved("one"))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	s := string(got)
	for _, gone := range []string{`name = "one"`, "The first mirror", `"main"`} {
		if strings.Contains(s, gone) {
			t.Errorf("still contains %q:\n%s", gone, s)
		}
	}
	for _, kept := range []string{"# My server.", "# Mirror two, with a comment.", "name = 'two'", `retention = "30d"`} {
		if !strings.Contains(s, kept) {
			t.Errorf("lost %q:\n%s", kept, s)
		}
	}
	if _, err := os.Stat(p + ".bak"); err != nil {
		t.Error("no .bak written")
	}

	// The last mirror before another table.
	if err := EditFile(p, func(b []byte) ([]byte, error) { return RemoveMirrorText(b, "two") }, CheckMirrorRemoved("two")); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil || len(cfg.Repos.Mirror) != 0 || cfg.Log.Retention.D() != 30*24*time.Hour {
		t.Fatalf("after removing both: %+v %v", cfg, err)
	}

	// Unknown and inline-table mirrors are refused.
	if _, err := RemoveMirrorText([]byte(editBase), "three"); !errors.Is(err, ErrEditByHand) {
		t.Errorf("missing mirror: %v", err)
	}
	inline := "[repos]\nmirror = [{name = \"x\", upstream = \"https://e.com/x\"}]\n"
	if _, err := RemoveMirrorText([]byte(inline), "x"); !errors.Is(err, ErrEditByHand) {
		t.Errorf("inline mirror: %v", err)
	}
	// So is a block whose name can't be told for sure.
	twice := "[[repos.mirror]]\nname = \"x\"\nname = \"y\"\nupstream = \"https://e.com/x\"\n"
	if _, err := RemoveMirrorText([]byte(twice), "x"); !errors.Is(err, ErrEditByHand) {
		t.Errorf("two name lines: %v", err)
	}
}

func TestAppendMirrorText(t *testing.T) {
	p := writeConfig(t, editBase)
	// A local upstream is refused (mirrors can't read the server's disk)...
	bad := MirrorConfig{Name: "three", Upstream: "file:///etc"}
	err := EditFile(p, func(b []byte) ([]byte, error) { return AppendMirrorText(b, bad), nil }, CheckMirrorAdded("three"))
	if err == nil {
		t.Fatal("file:// upstream accepted")
	}
	// ...and the file is untouched.
	if got, _ := os.ReadFile(p); string(got) != editBase {
		t.Fatal("refused edit changed the file")
	}

	// Quotes and backslashes survive the round trip.
	m := MirrorConfig{Name: "three", Upstream: `https://example.com/a"quoted"\path.git`, Cadence: Duration(2 * time.Hour),
		Timestamp: true, TimestampBranch: []string{"main", "dev"}, AuthTokenEnv: "TOKEN"}
	if err := EditFile(p, func(b []byte) ([]byte, error) { return AppendMirrorText(b, m), nil }, CheckMirrorAdded("three")); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := cfg.FindMirror("three")
	if !ok || got.Upstream != m.Upstream || got.Cadence != m.Cadence || !got.Timestamp || strings.Join(got.TimestampBranch, ",") != "main,dev" || got.AuthTokenEnv != "TOKEN" {
		t.Errorf("appended mirror = %+v", got)
	}
	if len(cfg.Repos.Mirror) != 3 {
		t.Errorf("%d mirrors", len(cfg.Repos.Mirror))
	}
}

func TestEditRefusesSurprises(t *testing.T) {
	p := writeConfig(t, editBase)
	// An "edit" that also changes another setting is refused by the check.
	err := EditFile(p, func(b []byte) ([]byte, error) {
		out, err := RemoveMirrorText(b, "one")
		return []byte(strings.Replace(string(out), `"30d"`, `"1d"`, 1)), err
	}, CheckMirrorRemoved("one"))
	if !errors.Is(err, ErrEditByHand) {
		t.Errorf("collateral change: %v", err)
	}
	// A concurrent external edit is detected.
	err = EditFile(p, func(b []byte) ([]byte, error) {
		if err := os.WriteFile(p, append(b, []byte("\n# someone else\n")...), 0o600); err != nil {
			t.Fatal(err)
		}
		return RemoveMirrorText(b, "one")
	}, CheckMirrorRemoved("one"))
	if err == nil || !strings.Contains(err.Error(), "changed on disk") {
		t.Errorf("concurrent edit: %v", err)
	}
	if tomlString("a\"b\\c\n\x01") != `"a\"b\\c\n\u0001"` {
		t.Errorf("tomlString = %s", tomlString("a\"b\\c\n\x01"))
	}
}
