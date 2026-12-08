//go:build !linux

package transfer

// exchange is not available here: replacePlaced takes the path that moves
// the destination's copy aside and places the newer one without replacing.
func exchange(a, b string) error { return errNoExchange }

func renameNoReplace(old, new string) error { return renameIfAbsent(old, new) }
