// Package tapeorder reads a snapshot's files in the order they sit on an LTFS
// tape (LTO), so the drive streams instead of seeking back and forth. LTFS
// exposes each file's position as the extended attributes ltfs.partition and
// ltfs.startblock; files without them go last, in path order.
package tapeorder

import (
	"cmp"
	"context"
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

// ErrOrderChanged reports that a tape-order run no longer finds its files
// where it committed them; resuming it could skip files.
var ErrOrderChanged = errors.New("tape order changed since the run started (files moved, or their LTFS positions are no longer readable); start a new run")

type position struct {
	entry     catalog.Entry
	partition string
	block     uint64
	onTape    bool
}

// Sort orders entries by (partition, start block, path), reading each file's
// LTFS attributes under mount. It never opens a file. A file without the
// attributes (or a missing file) has no position; any other read error is
// returned, so a transient error never moves a file in the order.
func Sort(mount string, entries []catalog.Entry) error {
	items := make([]position, len(entries))
	for i, entry := range entries {
		items[i].entry = entry
		if name := filepath.FromSlash(entry.Path); filepath.IsLocal(name) {
			var err error
			items[i].partition, items[i].block, items[i].onTape, err = locate(filepath.Join(mount, name))
			if err != nil {
				return fmt.Errorf("read LTFS position of %s: %w", entry.Path, err)
			}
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
	return nil
}

// Pager yields a run's remaining files a page at a time, then an empty page.
type Pager struct {
	order, mount, last string
	done               int64
	keep               func(string) bool
	page               func(after string, limit int) ([]catalog.Entry, error)
	beat               func() error
	after              string
	rest               []catalog.Entry
	loaded             bool
	// Total is the number of kept entries of a tape-order run once loaded,
	// -1 otherwise.
	Total int64
}

// NewPager reads a run's files. page reads the catalog in BINARY path order
// after a path. last is the run's last committed path and done how many
// files it committed. In path order it resumes after last by comparison and
// ignores keep, done and beat. In tape order it loads every kept (nil = all)
// entry, sorts it and resumes after last's position, which must be exactly
// done: otherwise the order changed and Next returns ErrOrderChanged. beat
// (may be nil) runs between catalog pages of that load, to keep the run's
// heartbeat alive.
func NewPager(order, mount, last string, done int64, keep func(string) bool, beat func() error,
	page func(after string, limit int) ([]catalog.Entry, error)) *Pager {
	return &Pager{order: order, mount: mount, last: last, after: last, done: done, keep: keep, beat: beat, page: page, Total: -1}
}

// Next returns the next page; empty means done. ctx cancels the tape-order load.
func (p *Pager) Next(ctx context.Context) ([]catalog.Entry, error) {
	const limit = 256
	if p.order != Tape {
		entries, err := p.page(p.after, limit)
		if len(entries) > 0 {
			p.after = entries[len(entries)-1].Path
		}
		return entries, err
	}
	if !p.loaded {
		if err := p.load(ctx); err != nil {
			return nil, err
		}
	}
	out := p.rest[:min(len(p.rest), limit)]
	p.rest = p.rest[len(out):]
	return out, nil
}

func (p *Pager) load(ctx context.Context) error {
	// ponytail: holds every selected entry in memory (a few hundred bytes
	// each, ~1 GB for 4M files); spill to a temp table if tapes with more
	// files show up.
	var all []catalog.Entry
	for after := ""; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		if p.beat != nil {
			if err := p.beat(); err != nil {
				return err
			}
		}
		entries, err := p.page(after, 4096)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			break
		}
		after = entries[len(entries)-1].Path
		for _, entry := range entries {
			if p.keep == nil || p.keep(entry.Path) {
				entry.Name, entry.ParentPath, entry.Extension = "", "", ""
				all = append(all, entry)
			}
		}
	}
	if err := Sort(p.mount, all); err != nil {
		return err
	}
	start := 0
	if p.last != "" {
		start = slices.IndexFunc(all, func(entry catalog.Entry) bool { return entry.Path == p.last }) + 1
	}
	if int64(start) != p.done {
		return ErrOrderChanged
	}
	p.rest, p.Total, p.loaded = all[start:], int64(len(all)), true
	return nil
}
