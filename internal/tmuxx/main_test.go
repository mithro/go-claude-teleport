//go:build !tmuxlive

package tmuxx

import (
	"os"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/testsock"
)

// TestMain keeps the developer's own tmux servers out of reach of every
// test here. The tmuxlive build has its own TestMain
// (foreground_live_test.go), which does the same.
func TestMain(m *testing.M) { os.Exit(testsock.Main(m)) }
