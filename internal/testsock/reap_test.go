package testsock

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

// What may be killed when a test's tmux server is cleaned up. The pids
// here are made up and nothing is signalled: kill only records.
func TestReapKillsOnlyTheProcessThatWasIdentified(t *testing.T) {
	// The process table "now": pid -> start time.
	now := map[int]string{
		100: "5000", // the server, still the same process
		200: "9999", // pid 200 went to a stranger after the pane's shell died
		400: "7000", // a zombie
		500: "8000", // its start time could not be read when it was listed
	}
	startTime := func(pid int) (string, error) {
		if s, ok := now[pid]; ok {
			return s, nil
		}
		return "", errors.New("no such process")
	}
	zombie := func(pid int) bool { return pid == 400 }
	procs := []leftover{
		{pid: 100, what: "the tmux server", start: "5000"},
		{pid: 200, what: "a pane's process", start: "6000"},
		{pid: 300, what: "a pane's process", start: "6500"}, // exited
		{pid: 400, what: "a pane's process", start: "7000"},
		{pid: 500, what: "a pane's process", start: ""},
	}
	var killedPids []int
	killed := reap(procs, 30*time.Millisecond, startTime, zombie, func(pid int) { killedPids = append(killedPids, pid) })
	if !reflect.DeepEqual(killedPids, []int{100}) {
		t.Errorf("killed pids %v, want only 100: a reused pid, an exited one, a zombie and an unidentified one are gone, not ours to kill", killedPids)
	}
	if len(killed) != 1 || killed[0].pid != 100 {
		t.Errorf("reported %+v, want the server only", killed)
	}
	for _, l := range procs[1:] {
		if l.running(startTime, zombie) {
			t.Errorf("%+v counts as still running", l)
		}
	}
}

// The server's identity is taken when its pid is learned. If the pid is
// reused for a stranger before cleanup, the stranger is left alone.
func TestIdentifyThenPidReuse(t *testing.T) {
	start := "5000"
	startTime := func(int) (string, error) { return start, nil }
	never := func(int) bool { return false }
	server := identify(100, "the tmux server", startTime)
	if !server.running(startTime, never) {
		t.Fatal("the freshly identified server does not count as running")
	}
	start = "9999" // the server died; pid 100 now belongs to someone else
	var kills int
	if got := reap([]leftover{server}, 0, startTime, never, func(int) { kills++ }); len(got) != 0 || kills != 0 {
		t.Errorf("reap reported %+v and killed %d time(s): a reused pid is gone, not a leak", got, kills)
	}

	unreadable := identify(100, "the tmux server", func(int) (string, error) { return "", errors.New("no /proc") })
	if got := reap([]leftover{unreadable}, 0, startTime, never, func(int) { kills++ }); len(got) != 0 || kills != 0 {
		t.Errorf("a pid whose start time was never read was reported %+v / killed %d time(s)", got, kills)
	}
}

func TestReapWaitsForAProcessToGo(t *testing.T) {
	calls := 0
	startTime := func(int) (string, error) {
		calls++
		if calls > 3 {
			return "", errors.New("gone")
		}
		return "5000", nil
	}
	got := reap([]leftover{{pid: 100, start: "5000"}}, 10*time.Second, startTime, func(int) bool { return false }, func(int) { t.Error("killed a process that went away in time") })
	if len(got) != 0 {
		t.Errorf("reap reported %+v", got)
	}
}

func TestWithoutUserBus(t *testing.T) {
	got := withoutUserBus([]string{"HOME=/h", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus", "XDG_RUNTIME_DIR=/run/user/1000", "XDG_DATA_HOME=/d"})
	if want := []string{"HOME=/h", "XDG_DATA_HOME=/d"}; !reflect.DeepEqual(got, want) {
		t.Errorf("withoutUserBus = %q, want %q", got, want)
	}
}
