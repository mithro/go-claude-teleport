package transfer

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/session"
)

// Two helpers on one record — one appending journal lines as it replaces
// files, one folding the journal into installed.json — must not lose a
// line. Each goroutine opens the lock file itself, so they exclude each
// other exactly as two processes do.
func TestInstalledRecordSurvivesAppendsDuringFolds(t *testing.T) {
	dataDir := t.TempDir()
	const jobID = "99999999-9999-4999-8999-999999999999"
	const appenders, each = 8, 60
	var wg sync.WaitGroup
	stop := make(chan struct{})
	folded := make(chan error, 1)
	go func() {
		var err error
		for i := 0; err == nil; i++ {
			select {
			case <-stop:
				folded <- nil
				return
			default:
			}
			err = saveInstalled(dataDir, jobID, []installedRecord{{Dst: fmt.Sprintf("/fold/%d", i%3), Kind: kindFile, Category: session.CatRepo}})
		}
		folded <- err
	}()
	errs := make(chan error, appenders)
	for a := 0; a < appenders; a++ {
		wg.Add(1)
		go func(a int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if err := appendInstalled(dataDir, jobID, installedRecord{Dst: fmt.Sprintf("/a%d/f%d", a, i), Kind: kindFile, Category: session.CatRepo}); err != nil {
					errs <- err
					return
				}
				if _, err := loadInstalled(dataDir, jobID); err != nil {
					errs <- err
					return
				}
			}
		}(a)
	}
	wg.Wait()
	close(stop)
	if err := <-folded; err != nil {
		t.Fatal(err)
	}
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	all, err := loadInstalled(dataDir, jobID)
	if err != nil {
		t.Fatal(err)
	}
	for a := 0; a < appenders; a++ {
		for i := 0; i < each; i++ {
			if _, ok := all[fmt.Sprintf("/a%d/f%d", a, i)]; !ok {
				t.Fatalf("the record of /a%d/f%d was lost (%d records left)", a, i, len(all))
			}
		}
	}
	// No temporary file is left behind, and none has a fixed name.
	names, err := filepath.Glob(filepath.Join(job.Dir(dataDir, jobID), "*.tmp"))
	if err != nil || len(names) > 0 {
		t.Errorf("temporary files left: %v %v", names, err)
	}
}

// Reading the record of a job that has no directory creates nothing.
func TestLoadInstalledOfAnUnknownJobCreatesNothing(t *testing.T) {
	dataDir := t.TempDir()
	const jobID = "99999999-9999-4999-8999-999999999999"
	all, err := loadInstalled(dataDir, jobID)
	if err != nil || len(all) != 0 {
		t.Fatalf("got %v %v", all, err)
	}
	if err := CloseInstalled(dataDir, jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dataDir, "jobs")); !os.IsNotExist(err) {
		t.Errorf("a jobs directory was created: %v", err)
	}
}
