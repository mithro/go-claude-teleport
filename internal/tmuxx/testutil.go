//go:build tmuxlive

package tmuxx

import (
	"testing"

	"github.com/mithro/go-claude-teleport/internal/testsock"
)

// StartTestServer starts a throwaway tmux server (session "default",
// window "h"), private to the test and killed when it ends, and returns
// its socket's path and the directory it is in. See testsock.TmuxServer,
// which does the work: this name is the one the tmuxlive tests have always
// called.
func StartTestServer(t testing.TB) (socketPath, socketDir string) {
	t.Helper()
	return testsock.TmuxServer(t)
}
