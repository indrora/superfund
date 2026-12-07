package hooks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Paths of the hook in a pushed tree (§9.1, §9.3).
const (
	hookPath    = ".superfund/post-push"
	hookPathPS1 = ".superfund/post-push.ps1"
	hookPathCmd = ".superfund/post-push.cmd"
)

// script is the hook to run for one ref: its path in the tree and how to
// start it. Argv entries may contain the placeholder scriptArg, replaced by
// the script's absolute path in the checkout.
type script struct {
	Path string
	Argv []string
	// ExtraPath is a directory to add to the hook's PATH (sh.exe's own
	// directory, so Git for Windows' coreutils are found).
	ExtraPath string
}

const scriptArg = "\x00script"

// argv returns the command line with the script's location in checkout dir
// filled in. sh.exe wants forward slashes.
func (s script) argv(dir string) []string {
	abs := filepath.Join(dir, filepath.FromSlash(s.Path))
	out := make([]string, len(s.Argv))
	for i, a := range s.Argv {
		if a == scriptArg {
			if s.ExtraPath != "" { // sh.exe
				a = filepath.ToSlash(abs)
			} else {
				a = abs
			}
		}
		out[i] = a
	}
	return out
}

// errSkip carries the reason a hook exists but won't run.
type errSkip struct{ path, reason string }

func (e *errSkip) Error() string { return fmt.Sprintf("%s: %s", e.path, e.reason) }

// lookPathFunc finds an interpreter; exec.LookPath in production.
type lookPathFunc func(string) (string, error)

// findScript picks the hook to run from tree for goos. It returns (nil, nil)
// when the tree has no hook at all, and an *errSkip when there is one that
// can't be run.
func findScript(tree *object.Tree, goos string, lookPath lookPathFunc) (*script, error) {
	if tree == nil {
		return nil, nil
	}
	if goos != "windows" {
		e, err := entry(tree, hookPath)
		if err != nil || e == nil {
			return nil, err
		}
		switch e.Mode {
		case filemode.Executable:
			return &script{Path: hookPath, Argv: []string{scriptArg}}, nil
		case filemode.Regular, filemode.Deprecated:
			return nil, &errSkip{hookPath, "not executable (commit it with mode 100755)"}
		default:
			return nil, &errSkip{hookPath, "not a regular file"}
		}
	}

	// Windows has no exec bit: pick by extension (§9.3).
	if e, err := entry(tree, hookPathPS1); err != nil {
		return nil, err
	} else if e != nil {
		if !e.Mode.IsFile() || e.Mode == filemode.Symlink {
			return nil, &errSkip{hookPathPS1, "not a regular file"}
		}
		ps := windowsTool(lookPath, "powershell.exe", `System32\WindowsPowerShell\v1.0\powershell.exe`)
		if ps == "" {
			return nil, &errSkip{hookPathPS1, "powershell.exe not found"}
		}
		// ExecutionPolicy Bypass: the default policy refuses unsigned
		// scripts, and the hook is no less trusted than one run via cmd.
		return &script{Path: hookPathPS1, Argv: []string{ps, "-NoProfile", "-NonInteractive",
			"-ExecutionPolicy", "Bypass", "-File", scriptArg}}, nil
	}
	if e, err := entry(tree, hookPathCmd); err != nil {
		return nil, err
	} else if e != nil {
		if !e.Mode.IsFile() || e.Mode == filemode.Symlink {
			return nil, &errSkip{hookPathCmd, "not a regular file"}
		}
		cmd := windowsTool(lookPath, "cmd.exe", `System32\cmd.exe`)
		if cmd == "" {
			return nil, &errSkip{hookPathCmd, "cmd.exe not found"}
		}
		return &script{Path: hookPathCmd, Argv: []string{cmd, "/d", "/c", scriptArg}}, nil
	}
	e, err := entry(tree, hookPath)
	if err != nil || e == nil {
		return nil, err
	}
	if !e.Mode.IsFile() || e.Mode == filemode.Symlink {
		return nil, &errSkip{hookPath, "not a regular file"}
	}
	sh, err := lookPath("sh.exe")
	if err != nil || sh == "" {
		return nil, &errSkip{hookPath, "no sh.exe on PATH to run it (install Git for Windows, or add post-push.ps1 or post-push.cmd)"}
	}
	return &script{Path: hookPath, Argv: []string{sh, scriptArg}, ExtraPath: filepath.Dir(sh)}, nil
}

// windowsTool finds a system program, preferring %SystemRoot% over PATH so
// a stray copy earlier on the server's PATH isn't used.
func windowsTool(lookPath lookPathFunc, name, underRoot string) string {
	if root := os.Getenv("SystemRoot"); root != "" {
		p := filepath.Join(root, underRoot)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	if p, err := lookPath(name); err == nil {
		return p
	}
	return ""
}

// entry looks up path in tree; a missing path is (nil, nil).
func entry(tree *object.Tree, path string) (*object.TreeEntry, error) {
	e, err := tree.FindEntry(path)
	if errors.Is(err, object.ErrEntryNotFound) || errors.Is(err, object.ErrDirectoryNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return e, nil
}
