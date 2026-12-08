package transfer

import (
	"errors"
	"os"
	"sort"
	"strings"
)

// A replacement (update.go) that is KILLED part-way leaves a copy under one
// of its two names next to the file: the newer copy it had made ready, or
// the destination's copy it had displaced. Both are content this job
// itself placed or was about to place — the journal line written before
// anything moved says so — so the next thing this job does on the
// destination clears them away.

// IsReplacementLeftover reports whether path has one of the names a
// replacement uses next to the file it replaces. The driver warns about
// such files in a tree it is about to transfer: they would travel as
// ordinary files.
func IsReplacementLeftover(path string) bool {
	return strings.HasSuffix(path, newSuffix) || strings.HasSuffix(path, asideSuffix)
}

// clearLeftovers removes what an interrupted replacement of this job left
// next to the files in placed, and returns the names it dealt with.
//
// Only a record with Prev can have a leftover: that field is written, with
// the journal line, before a replacement moves anything, and dropped when
// it has completed. A leftover is touched only when it is a regular file
// whose content is one of the two the record names; anything else under
// such a name is not this job's and stays (replacePlaced then refuses to
// work next to it).
//
// If the file itself is missing — the kill came, on a filesystem without
// exchange, while the copy was aside — the leftover is put back at the
// path, without replacing anything that has appeared there.
func clearLeftovers(placed map[string]installedRecord) []string {
	var dsts []string
	for dst, rec := range placed {
		if rec.Kind == kindFile && rec.Prev != "" {
			dsts = append(dsts, dst)
		}
	}
	sort.Strings(dsts)
	var cleared []string
	for _, dst := range dsts {
		rec := placed[dst]
		// The displaced copy first: if the path is empty it is the one
		// that goes back, being what was there.
		for _, name := range []string{dst + asideSuffix, dst + newSuffix} {
			got, err := regularAt(name)
			if err != nil || !rec.holds(got.sum) {
				continue
			}
			if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
				if placeNoReplace(name, dst) != nil {
					continue
				}
			}
			if os.Remove(name) == nil {
				cleared = append(cleared, name)
			}
		}
	}
	return cleared
}
