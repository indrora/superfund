//go:build windows

package repo

import (
	"errors"
	"syscall"
)

// Windows error codes a rename returns while something holds a file under
// the directory open (go-git pack files kept open by OpenRead, a virus
// scanner, the indexer).
const (
	errorAccessDenied     = syscall.Errno(5)
	errorSharingViolation = syscall.Errno(32)
	errorLockViolation    = syscall.Errno(33)
)

// renameBusy reports whether a failed rename may succeed once open files
// under the directory are closed.
func renameBusy(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case errorAccessDenied, errorSharingViolation, errorLockViolation:
		return true
	}
	return false
}
