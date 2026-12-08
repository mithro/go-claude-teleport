// internal/transfer/installed.go
package transfer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/session"
)

// installedRecord is one thing THIS job's Install actually placed on this
// destination: the path, what it placed there, and the category it did it
// under. Ruling R-P3-B1f N3 makes this the only licence to delete
// anything: a manifest is a source-supplied wish list, and hash equality
// alone made every empty file (and every empty directory the manifest
// merely named) under $HOME removable by `abandon
// --delete-destination-files`.
type installedRecord struct {
	Dst      string           `json:"dst"`
	SHA256   string           `json:"sha256,omitempty"` // regular files only
	Category session.Category `json:"category"`
	Kind     string           `json:"kind"`              // "file", "dir" or "symlink"
	Symlink  string           `json:"symlink,omitempty"` // symlinks only
	// Prev is the hash of the content this job had placed at Dst before it
	// replaced it with SHA256 (update.go). The journal line that announces
	// a replacement is written before the file is swapped, so until the
	// swap is known to have happened either content may be the one on
	// disk — and both are this job's.
	Prev string `json:"prev,omitempty"`
	// Mode is the permission bits a regular file was placed with.
	Mode uint32 `json:"mode,omitempty"`
	// Open says the job that placed this was still in progress when the
	// record was last written. Only an open record licenses REPLACING the
	// file with a newer copy from the source (update.go): the job id is the
	// session id, so the record outlives the job, and a later teleport of
	// the same session must meet such a file as the collision it always
	// was. CloseInstalled clears it when the job ends; a record written by
	// a version that did not set it is closed.
	Open bool `json:"open,omitempty"`
}

// holds reports whether sum is content this job placed at the record's Dst.
func (r installedRecord) holds(sum string) bool {
	return sum != "" && (sum == r.SHA256 || sum == r.Prev)
}

const (
	kindFile    = "file"
	kindDir     = "dir"
	kindSymlink = "symlink"
)

// installedFile is jobs/<id>/installed.json on the DESTINATION.
type installedFile struct {
	Version int               `json:"version"`
	Entries []installedRecord `json:"entries"`
}

func installedPath(dataDir, jobID string) (string, error) {
	if err := job.ValidateID(jobID); err != nil {
		return "", fmt.Errorf("installed record: %w", err)
	}
	return filepath.Join(job.Dir(dataDir, jobID), "installed.json"), nil
}

// loadInstalled reads the record, keyed by cleaned Dst. A missing file
// means this job installed nothing here — so nothing here may be deleted.
func loadInstalled(dataDir, jobID string) (map[string]installedRecord, error) {
	path, err := installedPath(dataDir, jobID)
	if err != nil {
		return nil, err
	}
	installedReads.Add(1)
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var f installedFile
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	out := make(map[string]installedRecord, len(f.Entries))
	for _, r := range f.Entries {
		out[filepath.Clean(r.Dst)] = r
	}
	// The journal holds what an Install recorded as it went and has not
	// folded into the file yet (it was killed, or failed, before its final
	// flush). A later line wins. A line that does not parse is one whose
	// write was cut short, which is before the change it announces.
	journal, err := os.ReadFile(path + journalSuffix)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", path+journalSuffix, err)
	}
	for _, line := range bytes.Split(journal, []byte("\n")) {
		var r installedRecord
		if len(line) == 0 || json.Unmarshal(line, &r) != nil || r.Dst == "" {
			continue
		}
		out[filepath.Clean(r.Dst)] = r
	}
	return out, nil
}

// installedReads counts loadInstalled calls, for the test that holds an
// Install to reading the record a fixed number of times however many files
// it replaces.
var installedReads atomic.Int64

// journalSuffix names installed.json's journal: one installedRecord per
// line, appended by appendInstalled.
const journalSuffix = ".journal"

// appendInstalled records one placement at once, without rewriting
// installed.json: a single appended line, so that recording each of many
// replacements as it happens costs the same however many there are. It is
// not fsynced — the guard is against this process being killed, not the
// machine losing power.
func appendInstalled(dataDir, jobID string, r installedRecord) error {
	path, err := installedPath(dataDir, jobID)
	if err != nil {
		return err
	}
	r.Dst = filepath.Clean(r.Dst)
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("record installed: %w", err)
	}
	f, err := os.OpenFile(path+journalSuffix, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("record installed: %w", err)
	}
	// One write, newline first: a line cut short by an earlier kill must
	// not swallow this one.
	_, werr := f.Write(append(append([]byte("\n"), line...), '\n'))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fmt.Errorf("record installed: %w", werr)
	}
	return nil
}

// CloseInstalled marks every record of the job closed: the job is over
// (finished or abandoned), so nothing it placed may be replaced any more —
// see installedRecord.Open. The records themselves stay: they are still
// what `abandon --delete-destination-files` may remove.
func CloseInstalled(dataDir, jobID string) error {
	path, err := installedPath(dataDir, jobID)
	if err != nil {
		return err
	}
	all, err := loadInstalled(dataDir, jobID)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		return nil
	}
	for dst, r := range all {
		r.Open = false
		all[dst] = r
	}
	return writeInstalled(path, all)
}

// saveInstalled merges recs into jobs/<id>/installed.json (temp + rename,
// 0600). Merging, not replacing: Install is idempotent and re-runs after a
// crash, and each run may place a different subset.
func saveInstalled(dataDir, jobID string, recs []installedRecord) error {
	if len(recs) == 0 {
		return nil
	}
	path, err := installedPath(dataDir, jobID)
	if err != nil {
		return err
	}
	all, err := loadInstalled(dataDir, jobID)
	if err != nil {
		return err
	}
	for _, r := range recs {
		r.Dst = filepath.Clean(r.Dst)
		all[r.Dst] = r
	}
	return writeInstalled(path, all)
}

// writeInstalled replaces installed.json with all (temp + rename, 0600)
// and then drops the journal, whose lines all already holds.
func writeInstalled(path string, all map[string]installedRecord) error {
	f := installedFile{Version: 1}
	for _, r := range all {
		f.Entries = append(f.Entries, r)
	}
	sort.Slice(f.Entries, func(i, j int) bool { return f.Entries[i].Dst < f.Entries[j].Dst })
	blob, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("record installed: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, blob, 0o600); err != nil {
		return fmt.Errorf("record installed: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("record installed: %w", err)
	}
	if err := os.Remove(path + journalSuffix); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("record installed: %w", err)
	}
	return nil
}

// recordOf describes what placing e writes. The record is open: only a
// job in progress places anything.
func recordOf(e Entry) installedRecord {
	r := installedRecord{Dst: filepath.Clean(e.Dst), Category: e.Category, Kind: kindFile, SHA256: e.SHA256, Open: true,
		Mode: uint32(os.FileMode(e.Mode).Perm())}
	switch {
	case e.IsDir():
		r.Kind, r.SHA256, r.Mode = kindDir, "", 0
	case e.IsSymlink():
		r.Kind, r.SHA256, r.Symlink, r.Mode = kindSymlink, "", e.Symlink, 0
	}
	return r
}

// absentAncestors lists the directories from dir upward that do not exist
// yet — exactly the ones the MkdirAll of the next placement is about to
// create, deepest first. They carry no manifest entry of their own (a
// sidecar tree like projects/<munged>/<sid>/subagents/ is implied by the
// files under it), but this job DID create them, so they are recorded and
// may later be removed when they end up empty.
func absentAncestors(dir string) []string {
	var out []string
	for d := filepath.Clean(dir); ; {
		if _, err := os.Lstat(d); err == nil {
			break
		}
		out = append(out, d)
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return out
}

// recordPlaced notes what a successful placement of e wrote, plus every
// directory that placement had to create.
func (v *validator) recordPlaced(e Entry, createdDirs []string) {
	for _, d := range createdDirs {
		v.placed = append(v.placed, installedRecord{Dst: d, Category: e.Category, Kind: kindDir})
	}
	v.placed = append(v.placed, recordOf(e))
}

// flushInstalled writes the accumulated record. Install calls it on EVERY
// exit path, success or failure: a partially-succeeded install's
// placements must still be deletable by abandon (ruling R-P3-23j's
// reasoning, applied to the deletion record).
func (v *validator) flushInstalled() error {
	if len(v.placed) == 0 {
		return nil
	}
	if err := saveInstalled(v.p.DataDir, v.jobID, v.placed); err != nil {
		return err
	}
	v.placed = nil
	return nil
}
