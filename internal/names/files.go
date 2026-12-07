package names

// File names (DESIGN.md §5.1).
//
// Superfund holds one standard for names, whatever OS it runs on: a push
// that is accepted, archived or checked out for a hook on Linux behaves the
// same on Windows and macOS, and the other way round. There are two levels:
//
//   - CheckTreePath is for any path read out of a git tree (archives, search,
//     hook checkouts). It refuses what git itself refuses on every platform
//     (core.protectNTFS and core.protectHFS are on by default everywhere):
//     empty, "." and ".." components, NUL, backslashes, and every spelling of
//     ".git" that some filesystem would treat as the real thing.
//
//   - CheckPortable is for names the server creates on its own disk (repo
//     directories, files in a hook checkout). On top of the tree rules it
//     refuses what any of the three families can't store faithfully:
//     Windows' forbidden characters and device names (with or without an
//     extension: "con", "aux.c"), trailing dots and spaces (Windows drops
//     them, so "a." and "a" collide), control characters (terminals and
//     scripts), and components longer than 255 bytes (NAME_MAX).

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ErrUnsafePath is wrapped by every CheckTreePath and CheckPortable failure.
var ErrUnsafePath = errors.New("unsafe path")

// maxComponent is the longest file name every filesystem accepts.
const maxComponent = 255

// CheckTreePath checks a slash-separated path from a git tree.
func CheckTreePath(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return fmt.Errorf("%w: %q", ErrUnsafePath, p)
	}
	for c := range strings.SplitSeq(p, "/") {
		if err := checkTreeComponent(c); err != nil {
			return fmt.Errorf("%w: %q: %v", ErrUnsafePath, p, err)
		}
	}
	return nil
}

func checkTreeComponent(c string) error {
	switch {
	case c == "" || c == "." || c == "..":
		return errors.New("empty, '.' or '..' component")
	case strings.ContainsAny(c, "\x00\\"):
		return errors.New("NUL or backslash")
	case IsDotGit(c):
		return errors.New("a .git directory")
	}
	return nil
}

// IsDotGit reports whether a file system could take c for ".git": any case,
// NTFS's trailing dots and spaces, its alternate data streams
// (".git::$INDEX_ALLOCATION") and 8.3 short name ("GIT~1"), and HFS+'s
// ignorable code points (".g", U+200C, "it").
func IsDotGit(c string) bool {
	if i := strings.IndexByte(c, ':'); i >= 0 {
		c = c[:i]
	}
	c = strings.Map(func(r rune) rune {
		if hfsIgnorable(r) {
			return -1
		}
		return r
	}, c)
	c = strings.TrimRight(c, ". ")
	return strings.EqualFold(c, ".git") || strings.EqualFold(c, "git~1")
}

// hfsIgnorable are the code points HFS+ drops when comparing names.
func hfsIgnorable(r rune) bool {
	switch {
	case r >= 0x200c && r <= 0x200f, r >= 0x202a && r <= 0x202e,
		r >= 0x206a && r <= 0x206f, r == 0xfeff:
		return true
	}
	return false
}

// CheckPortable checks one path component the server is about to create on
// disk.
func CheckPortable(c string) error {
	if err := checkTreeComponent(c); err != nil {
		return fmt.Errorf("%w: %q: %v", ErrUnsafePath, c, err)
	}
	why := ""
	switch {
	case len(c) > maxComponent:
		why = fmt.Sprintf("longer than %d bytes", maxComponent)
	case !utf8.ValidString(c):
		why = "not valid UTF-8"
	case strings.ContainsFunc(c, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		why = "a control character"
	case strings.ContainsAny(c, `<>:"|?*`):
		why = `one of < > : " | ? *`
	case strings.TrimRight(c, ". ") != c:
		why = "a trailing dot or space"
	case IsReservedDevice(c):
		why = "a reserved device name"
	}
	if why != "" {
		return fmt.Errorf("%w: %q: %s", ErrUnsafePath, c, why)
	}
	return nil
}

// CheckPortablePath applies CheckTreePath to p and CheckPortable to each of
// its components.
func CheckPortablePath(p string) error {
	if err := CheckTreePath(p); err != nil {
		return err
	}
	for c := range strings.SplitSeq(p, "/") {
		if err := CheckPortable(c); err != nil {
			return err
		}
	}
	return nil
}

// devices are Windows' reserved device names. They are reserved with any
// extension and any case: "aux.c" and "Con.txt" open the device, not a file.
var devices = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"conin$": true, "conout$": true, "clock$": true,
}

// IsReservedDevice reports whether c names a Windows device.
func IsReservedDevice(c string) bool {
	base, _, _ := strings.Cut(c, ".")
	base = strings.ToLower(strings.TrimRight(base, " "))
	if devices[base] {
		return true
	}
	// COM0-9 and LPT0-9, including the superscript digits Windows also
	// treats as device numbers.
	for _, p := range []string{"com", "lpt"} {
		if rest, ok := strings.CutPrefix(base, p); ok {
			switch rest {
			case "0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
				return true
			}
		}
	}
	return false
}
