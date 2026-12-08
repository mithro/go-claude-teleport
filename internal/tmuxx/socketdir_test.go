package tmuxx

import (
	"os"
	"testing"
)

func TestSocketDir(t *testing.T) {
	for _, c := range []struct {
		tmpdir string
		uid    int
		want   string
	}{
		{"", 1000, "/tmp/tmux-1000"},
		{"/run/user/1000", 1000, "/run/user/1000/tmux-1000"},
		{"/x/", 0, "/x/tmux-0"},
	} {
		if got := SocketDir(c.tmpdir, c.uid); got != c.want {
			t.Errorf("SocketDir(%q, %d) = %q, want %q", c.tmpdir, c.uid, got, c.want)
		}
	}
}

// Every package that can reach tmux runs its tests behind testsock.Main:
// this is what that leaves a test, and a child it starts, to find.
func TestTheDevelopersTmuxIsOutOfReach(t *testing.T) {
	if v := os.Getenv("TMUX"); v != "" {
		t.Errorf("TMUX = %q", v)
	}
	if v := os.Getenv("TMUX_PANE"); v != "" {
		t.Errorf("TMUX_PANE = %q", v)
	}
	dir := SocketDir(os.Getenv("TMUX_TMPDIR"), os.Getuid())
	if os.Getenv("TMUX_TMPDIR") == "" || dir == SocketDir("", os.Getuid()) {
		t.Fatalf("TMUX_TMPDIR = %q: discovery would look in %s", os.Getenv("TMUX_TMPDIR"), dir)
	}
	if live, err := ListLiveServers(dir); err != nil || len(live) != 0 {
		t.Errorf("ListLiveServers(%s) = %v, %v: want none", dir, live, err)
	}
}
