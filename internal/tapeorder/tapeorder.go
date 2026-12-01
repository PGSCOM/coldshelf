// Package tapeorder reads a snapshot's files in the order they sit on an LTFS
// tape (LTO), so the drive streams instead of seeking back and forth. LTFS
// exposes each file's position as the extended attributes ltfs.partition and
// ltfs.startblock; files without them go last, in path order.
package tapeorder

import (
	"cmp"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

// Read orders a run can use. Path is BINARY path order, the default.
const (
	Path = "path"
	Tape = "tape"
)

// Check validates an order name and refuses tape where this platform cannot
// read extended attributes.
func Check(order string) error {
	switch order {
	case Path:
		return nil
	case Tape:
		return supported()
	}
	return fmt.Errorf("unknown read order %q: use path or tape", order)
}

type position struct {
	entry     catalog.Entry
	partition string
	block     uint64
	onTape    bool
}

// Sort orders entries by (partition, start block, path), reading each file's
// LTFS attributes under mount. It never opens a file.
func Sort(mount string, entries []catalog.Entry) {
	items := make([]position, len(entries))
	for i, entry := range entries {
		items[i].entry = entry
		if name := filepath.FromSlash(entry.Path); filepath.IsLocal(name) {
			items[i].partition, items[i].block, items[i].onTape = locate(filepath.Join(mount, name))
		}
	}
	slices.SortFunc(items, func(a, b position) int {
		if a.onTape != b.onTape {
			if a.onTape {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.partition, b.partition), cmp.Compare(a.block, b.block), cmp.Compare(a.entry.Path, b.entry.Path))
	})
	for i := range items {
		entries[i] = items[i].entry
	}
}

// Pager returns a function that yields the run's remaining files a page at a
// time, then an empty page. page reads the catalog in BINARY path order after
// a path. In path order it resumes after last by comparison and ignores
// keep. In tape order keep (nil = all) drops entries before sorting. In tape order it loads every kept entry,
// sorts it and resumes after last's position: the snapshot is immutable and a
// read-only LTFS mount keeps each file's start block, so the order a resume
// rebuilds is the one the run committed against.
func Pager(order, mount, last string, keep func(string) bool, page func(after string, limit int) ([]catalog.Entry, error)) func() ([]catalog.Entry, error) {
	const limit = 256
	if order != Tape {
		after := last
		return func() ([]catalog.Entry, error) {
			entries, err := page(after, limit)
			if len(entries) > 0 {
				after = entries[len(entries)-1].Path
			}
			return entries, err
		}
	}
	var rest []catalog.Entry
	loaded := false
	return func() ([]catalog.Entry, error) {
		if !loaded {
			// ponytail: holds every selected entry in memory (a few hundred
			// bytes each, ~1 GB for 4M files); spill to a temp table if
			// tapes with more files show up.
			var all []catalog.Entry
			for after := ""; ; {
				entries, err := page(after, 4096)
				if err != nil {
					return nil, err
				}
				if len(entries) == 0 {
					break
				}
				after = entries[len(entries)-1].Path
				for _, entry := range entries {
					if keep == nil || keep(entry.Path) {
						entry.Name, entry.ParentPath, entry.Extension = "", "", ""
						all = append(all, entry)
					}
				}
			}
			Sort(mount, all)
			if last != "" {
				i := slices.IndexFunc(all, func(entry catalog.Entry) bool { return entry.Path == last })
				if i < 0 {
					return nil, errors.New("the run's last committed file is not in its tape-order selection; start a new run")
				}
				all = all[i+1:]
			}
			rest, loaded = all, true
		}
		out := rest[:min(len(rest), limit)]
		rest = rest[len(out):]
		return out, nil
	}
}
