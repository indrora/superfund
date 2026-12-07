//go:build !windows

package repo

// renameBusy reports whether a failed rename may succeed once open files
// under the directory are closed. Outside Windows open files never block a
// rename, so a failure is real and retrying it would only delay the error.
func renameBusy(error) bool { return false }
