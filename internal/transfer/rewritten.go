package transfer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/go-git/go-git/v5/plumbing/format/index"
)

// Two kinds of file that this job installs stop hashing to what was
// installed without anybody having changed anything of theirs:
//
//   - the two path files of a linked worktree, which this job's OWN
//     git-attach rewrites for the destination's paths (NoteRewritten);
//
//   - a git index, which git rewrites on any status query to refresh the
//     file times it caches (indexDigest).
//
// `abandon --delete-destination-files` removes only what is still as the
// job left it. Judged by their bytes alone these files never are, and what
// stayed behind — a .git holding nothing but an index — made the next
// teleport fail. So the record keeps, for each, what "as the job left it"
// means.

// NoteRewritten records that this job itself has since written content to
// files it installed (path -> the content now there), so that they still
// count as the job's. A path the job has no record of installing is not
// noted: this adds no licence, it only keeps one.
func NoteRewritten(dataDir, jobID string, files map[string]string) error {
	if len(files) == 0 {
		return nil
	}
	path, err := installedPath(dataDir, jobID)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Dir(path)); err != nil {
		return nil // nothing was installed by this job
	}
	return amendInstalled(dataDir, jobID, func(all map[string]installedRecord) bool {
		changed := false
		for dst, content := range files {
			dst = filepath.Clean(dst)
			rec, ok := all[dst]
			if !ok || rec.Kind != kindFile {
				continue
			}
			sum := sha256.Sum256([]byte(content))
			if h := hex.EncodeToString(sum[:]); rec.Rewritten != h {
				rec.Rewritten = h
				all[dst], changed = rec, true
			}
		}
		return changed
	})
}

// indexDigest is a hash of what a git index SAYS — for each entry its path,
// object, mode, stage and the two flags that change what git does with it
// — and of nothing that git refreshes on its own (file times, sizes,
// device and inode numbers, the cached-tree and untracked extensions). Two
// index files with the same digest stage exactly the same thing. "" when
// the file cannot be read as an index.
func indexDigest(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var idx index.Index
	if err := index.NewDecoder(f).Decode(&idx); err != nil {
		return ""
	}
	lines := make([]string, 0, len(idx.Entries))
	for _, e := range idx.Entries {
		lines = append(lines, fmt.Sprintf("%q %s %o %d %v %v\n", e.Name, e.Hash, uint32(e.Mode), e.Stage, e.IntentToAdd, e.SkipWorktree))
	}
	sort.Strings(lines)
	h := sha256.New()
	for _, l := range lines {
		h.Write([]byte(l))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// asLeft reports whether the regular file at dst, whose content hashes to
// sum, is still what this job left there: content it placed, content it
// wrote there itself afterwards, or — for a git index — the same staged
// state under refreshed file times. It is the test for DELETING the file;
// replacing one asks for more (stillAsPlaced).
func (r installedRecord) asLeft(dst, sum string) bool {
	if r.holds(sum) || (r.Rewritten != "" && sum == r.Rewritten) {
		return true
	}
	return r.IndexSum != "" && indexDigest(dst) == r.IndexSum
}
