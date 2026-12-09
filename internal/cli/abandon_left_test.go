package cli

import (
	"os"
	"reflect"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/transfer"
)

// What `abandon --delete-destination-files` could not delete is named: the
// files among the ids this job installed that the destination did not
// report deleting. Directories and ids the job did not install are not.
func TestNotDeletedListsInstalledFilesTheDestinationKept(t *testing.T) {
	m := &transfer.Manifest{Entries: []transfer.Entry{
		{ID: 0, Dst: "/r/a.go", Mode: 0o644},
		{ID: 1, Dst: "/r/edited.go", Mode: 0o644},
		{ID: 2, Dst: "/r/sub", Mode: uint32(os.ModeDir | 0o755)},
		{ID: 3, Dst: "/r/sub/kept.go", Mode: 0o644},
		{ID: 4, Dst: "/r/already-there.go", Mode: 0o644},
	}}
	got := notDeleted(m, []int{0, 1, 2, 3}, []string{"/r/a.go"})
	if want := []string{"/r/edited.go", "/r/sub/kept.go"}; !reflect.DeepEqual(got, want) {
		t.Errorf("notDeleted = %v, want %v", got, want)
	}
	if got := notDeleted(m, []int{0}, []string{"/r/a.go"}); len(got) != 0 {
		t.Errorf("everything was deleted, yet %v is listed", got)
	}
}
