package testsock

import (
	"os"
	"testing"
)

// This package's tests start tmux servers too.
func TestMain(m *testing.M) { os.Exit(Main(m)) }
