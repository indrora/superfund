package names

import (
	"errors"
	"strings"
	"testing"
)

// Invisible code points HFS+ ignores, spelled as escapes so the source stays
// readable (and free of a stray byte-order mark).
const (
	zwnj = string(rune(0x200c))
	bom  = string(rune(0xfeff))
)

func TestCheckTreePath(t *testing.T) {
	good := []string{"a", "a/b", "src/main.go", ".gitignore", ".github/x", "aux.c", "con", "a.", "x:y", "git~2", ".gitx"}
	for _, p := range good {
		if err := CheckTreePath(p); err != nil {
			t.Errorf("CheckTreePath(%q) = %v; want ok", p, err)
		}
	}
	bad := []string{
		"", "/a", "a/", "a//b", ".", "..", "a/../b", "a/./b", "a\\b", "a\x00b",
		".git", ".GIT", "x/.Git/config", ".git.", ".git ", ".git::$INDEX_ALLOCATION",
		"GIT~1", "git~1/config", ".g" + zwnj + "it", bom + ".git",
	}
	for _, p := range bad {
		err := CheckTreePath(p)
		if err == nil {
			t.Errorf("CheckTreePath(%q) ok; want error", p)
		} else if !errors.Is(err, ErrUnsafePath) {
			t.Errorf("CheckTreePath(%q) = %v; want ErrUnsafePath", p, err)
		}
	}
}

func TestCheckPortable(t *testing.T) {
	good := []string{"a", "main.go", "README", "x-y_z", "conx", "com10", "lpt", "auxiliary", "naïve"}
	for _, c := range good {
		if err := CheckPortable(c); err != nil {
			t.Errorf("CheckPortable(%q) = %v; want ok", c, err)
		}
	}
	bad := []string{
		// Tree-level rules apply too.
		"", ".", "..", ".git", "a\\b",
		// Windows devices, any case, any extension.
		"con", "CON", "con.txt", "Aux.c", "nul.tar.gz", "com1", "LPT9.log", "com¹", "conin$", "con .txt",
		// Characters some filesystem can't hold.
		"a:b", "a*b", "a?b", `a"b`, "a<b", "a|b", "a\tb", "a\x7fb", "bad\xffutf8",
		// Names Windows would silently change.
		"a.", "a ", "a. .",
		strings.Repeat("x", 256),
	}
	for _, c := range bad {
		err := CheckPortable(c)
		if err == nil {
			t.Errorf("CheckPortable(%q) ok; want error", c)
		} else if !errors.Is(err, ErrUnsafePath) {
			t.Errorf("CheckPortable(%q) = %v; want ErrUnsafePath", c, err)
		}
	}
	if err := CheckPortablePath("src/aux.c"); err == nil {
		t.Error("CheckPortablePath(src/aux.c) ok; want error")
	}
	if err := CheckPortablePath("src/main.go"); err != nil {
		t.Errorf("CheckPortablePath(src/main.go) = %v", err)
	}
}

// Repo names follow the same device rule as files, on every OS.
func TestValidateDevices(t *testing.T) {
	for _, n := range []string{"con", "con.txt", "aux.v2", "nul.old", "com3", "lpt1.x"} {
		if err := Validate(n); err == nil {
			t.Errorf("Validate(%q) ok; want error", n)
		}
	}
	if _, err := Normalize("Keep"); err == nil {
		t.Error("Normalize accepted a Kelvin sign as 'k'")
	}
}
