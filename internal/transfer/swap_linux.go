//go:build linux

package transfer

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// unsupported reports whether err is how renameat2 says that the kernel or
// the filesystem does not know the flag it was given.
func unsupported(err error) bool {
	return errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV)
}

// exchange swaps the two names a and b in one step (renameat2
// RENAME_EXCHANGE): neither is missing at any moment, and nothing is
// overwritten. Both must exist. It returns errNoExchange where that cannot
// be done.
func exchange(a, b string) error {
	err := unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
	if err == nil {
		return nil
	}
	if unsupported(err) {
		return errNoExchange
	}
	return &os.LinkError{Op: "exchange", Old: a, New: b, Err: err}
}

// renameNoReplace renames old to new unless something is at new
// (renameat2 RENAME_NOREPLACE). Where the kernel or filesystem cannot do
// that, it looks first and renames after, which is the best there is.
func renameNoReplace(old, new string) error {
	err := unix.Renameat2(unix.AT_FDCWD, old, unix.AT_FDCWD, new, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	if unsupported(err) {
		return renameIfAbsent(old, new)
	}
	return &os.LinkError{Op: "rename", Old: old, New: new, Err: err}
}
