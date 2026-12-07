// Package names validates and normalizes repository names and the paths
// clients use to refer to them.
//
// Repo names are flat and lowercase (DESIGN.md §5.1). Lowercasing keeps two
// names that differ only in case from colliding on case-insensitive
// filesystems (Windows, default macOS).
package names

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// MaxLen is the longest accepted repo name, after normalization.
const MaxLen = 100

var (
	// ErrInvalid is wrapped by every validation failure.
	ErrInvalid = errors.New("invalid repository name")

	validRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

	// Windows device names are reserved even with an extension ("con.git"),
	// so a repo with one of these names could not exist on disk there.
	windowsReserved = map[string]bool{
		"con": true, "prn": true, "aux": true, "nul": true,
		"com1": true, "com2": true, "com3": true, "com4": true, "com5": true,
		"com6": true, "com7": true, "com8": true, "com9": true,
		"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true,
		"lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
	}
)

// Normalize lowercases name, strips one trailing ".git", and validates the
// result. It returns the canonical name or an error wrapping ErrInvalid.
func Normalize(name string) (string, error) {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.TrimSuffix(n, ".git")
	if err := Validate(n); err != nil {
		return "", err
	}
	return n, nil
}

// Validate checks that n is already a canonical repo name.
func Validate(n string) error {
	switch {
	case n == "":
		return fmt.Errorf("%w: empty", ErrInvalid)
	case len(n) > MaxLen:
		return fmt.Errorf("%w: longer than %d characters", ErrInvalid, MaxLen)
	case !validRe.MatchString(n):
		return fmt.Errorf("%w: %q must be lowercase letters, digits, '.', '_' or '-', starting with a letter or digit", ErrInvalid, n)
	case strings.Contains(n, ".."):
		return fmt.Errorf("%w: %q contains '..'", ErrInvalid, n)
	case strings.HasSuffix(n, ".lock"):
		return fmt.Errorf("%w: %q ends in '.lock'", ErrInvalid, n)
	case strings.HasSuffix(n, ".git"):
		return fmt.Errorf("%w: %q ends in '.git'", ErrInvalid, n)
	case strings.HasSuffix(n, "."):
		// Windows silently drops trailing dots from file names.
		return fmt.Errorf("%w: %q ends in '.'", ErrInvalid, n)
	case windowsReserved[n]:
		return fmt.Errorf("%w: %q is a reserved device name", ErrInvalid, n)
	}
	return nil
}

// FromClientPath turns the path a git client sends (over SSH, e.g.
// "/repo/myrepo.git") into a canonical repo name.
//
// Accepted forms: /repo/NAME.git, repo/NAME.git, /NAME.git, NAME.git, NAME,
// with or without the ".git". A repo literally named "repo" is reachable as
// "/repo/repo.git" or "/repo.git".
func FromClientPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "/")
	if rest, ok := strings.CutPrefix(p, "repo/"); ok {
		p = rest
	}
	if strings.Contains(p, "/") {
		return "", fmt.Errorf("%w: %q has more than one path segment", ErrInvalid, p)
	}
	return Normalize(p)
}
