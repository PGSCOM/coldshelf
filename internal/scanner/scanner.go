package scanner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/throttle"
)

type HashMode string

const (
	HashNone  HashMode = "none"
	HashQuick HashMode = "quick"
	HashFull  HashMode = "full"
)

type Options struct {
	HashMode HashMode
	Exclude  []string
	// MaxRate limits hashing reads to this many bytes per second across the
	// whole scan; zero means unlimited.
	MaxRate int64
	// Skip, when set, reports paths a resumed scan already stored. A skipped
	// file is neither read nor yielded; a skipped directory is not yielded but
	// is still walked, since its children may not all be stored yet.
	Skip func(catalogPath string) (bool, error)
}

type Progress struct {
	CurrentPath    string    `json:"current_path"`
	Files          int64     `json:"files"`
	Directories    int64     `json:"directories"`
	Bytes          int64     `json:"bytes"`
	Errors         int64     `json:"errors"`
	Skipped        int64     `json:"skipped,omitempty"`
	StartedAt      time.Time `json:"started_at"`
	LastReportedAt time.Time `json:"last_reported_at"`
}

type Result struct {
	Root        string
	Files       int64
	Directories int64
	Bytes       int64
	Errors      int64
	Duration    time.Duration
}

// ErrRootUnavailable reports that the scan root disappeared or was replaced
// during a scan (for example, the drive was unplugged). A scan that returns it
// is partial and must not be recorded as a complete snapshot.
var ErrRootUnavailable = errors.New("scan root is no longer available")

type YieldFunc func(catalog.Entry) error
type ProgressFunc func(Progress)

// ErrorFunc receives a per-path read error. path is catalog-relative with '/'
// separators, empty for the scan root itself; op is "walk" (listing a
// directory), "stat" (reading metadata) or "hash" (reading contents).
type ErrorFunc func(path, op string, err error)

func Scan(ctx context.Context, root string, options Options, yield YieldFunc, onProgress ProgressFunc, onError ErrorFunc) (Result, error) {
	if yield == nil {
		return Result{}, errors.New("scanner requires a yield function")
	}
	if options.HashMode == "" {
		options.HashMode = HashNone
	}
	if options.HashMode != HashNone && options.HashMode != HashQuick && options.HashMode != HashFull {
		return Result{}, fmt.Errorf("unsupported hash mode %q", options.HashMode)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return Result{}, fmt.Errorf("resolve scan root: %w", err)
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return Result{}, fmt.Errorf("open scan root: %w", err)
	}
	if !info.IsDir() {
		return Result{}, errors.New("scan root must be a directory or mounted volume")
	}
	// Windows loads file IDs lazily from the path; load the original root's ID
	// now so a directory later mounted at the same path cannot match it. If
	// loading an ID fails, os.SameFile returns false, which fails safe: the scan
	// ends failed instead of publishing a partial snapshot.
	os.SameFile(info, info)
	// checkRoot verifies the root is still the same directory and still
	// readable. Stat alone is not enough: a drive pulled from a mount point that
	// stays in place can keep answering Stat from the cached inode while every
	// read fails, so list one entry as well.
	checkRoot := func() error {
		current, err := os.Stat(absRoot)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrRootUnavailable, err)
		}
		if !os.SameFile(info, current) {
			return fmt.Errorf("%w: %s now refers to a different directory", ErrRootUnavailable, absRoot)
		}
		dir, err := os.Open(absRoot)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrRootUnavailable, err)
		}
		_, err = dir.ReadDir(1)
		dir.Close()
		if err != nil && err != io.EOF {
			return fmt.Errorf("%w: %w", ErrRootUnavailable, err)
		}
		return nil
	}

	limiter := throttle.New(options.MaxRate)
	started := time.Now()
	progress := Progress{StartedAt: started, LastReportedAt: started}
	result := Result{Root: absRoot}
	lastReport := started
	// reportError counts a per-path error and aborts the walk if the root itself
	// is gone; isolated errors under an intact root are only counted.
	reportError := func(fullPath, op string, err error) error {
		progress.Errors++
		result.Errors++
		if onError != nil {
			catalogPath := fullPath
			if relative, relErr := filepath.Rel(absRoot, fullPath); relErr == nil {
				catalogPath = filepath.ToSlash(relative)
			}
			if catalogPath == "." {
				catalogPath = ""
			}
			onError(catalogPath, op, err)
		}
		return checkRoot()
	}

	err = filepath.WalkDir(absRoot, func(fullPath string, item fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			err := reportError(fullPath, "walk", walkErr)
			if err == nil && fullPath == absRoot {
				// The root itself could not be listed: nothing was cataloged.
				err = fmt.Errorf("%w: %w", ErrRootUnavailable, walkErr)
			}
			return err
		}
		if fullPath == absRoot {
			return nil
		}

		relative, err := filepath.Rel(absRoot, fullPath)
		if err != nil {
			return err
		}
		catalogPath := filepath.ToSlash(relative)
		if excluded(catalogPath, item.Name(), options.Exclude) {
			if item.IsDir() {
				return fs.SkipDir
			}
			return nil
		}

		if options.Skip != nil {
			stored, err := options.Skip(catalogPath)
			if err != nil {
				return err
			}
			if stored {
				progress.Skipped++
				progress.CurrentPath = catalogPath
				return nil
			}
		}

		entry := catalog.Entry{
			Path:       catalogPath,
			ParentPath: parentCatalogPath(catalogPath),
			Name:       item.Name(),
		}
		if item.Type()&os.ModeSymlink != 0 {
			entry.Kind = "symlink"
		} else if item.IsDir() {
			entry.Kind = "directory"
		} else {
			entry.Kind = "file"
		}

		itemInfo, err := item.Info()
		if err != nil {
			return reportError(fullPath, "stat", err)
		}
		entry.ModifiedAt = itemInfo.ModTime().UTC()
		entry.Hidden = fileIsHidden(item.Name(), itemInfo)
		if entry.Kind == "file" {
			entry.Size = itemInfo.Size()
			entry.Extension = strings.ToLower(strings.TrimPrefix(filepath.Ext(item.Name()), "."))
			// Never open pipes, sockets or devices: opening a FIFO blocks
			// forever and devices can be endless; they keep an empty hash.
			// Not IsRegular: Windows reports some data files (compressed,
			// cloud placeholders) as ModeIrregular, and those must be hashed.
			special := os.ModeNamedPipe | os.ModeSocket | os.ModeDevice | os.ModeCharDevice
			if options.HashMode != HashNone && itemInfo.Mode()&special == 0 {
				entry.Hash, err = hashFile(ctx, fullPath, itemInfo.Size(), options.HashMode, limiter)
				if err != nil {
					// A cancelled scan is not a read error of this file.
					if ctxErr := ctx.Err(); ctxErr != nil {
						return ctxErr
					}
					if err := reportError(fullPath, "hash", err); err != nil {
						return err
					}
				}
			}
			progress.Files++
			progress.Bytes += entry.Size
			result.Files++
			result.Bytes += entry.Size
		} else if entry.Kind == "directory" {
			progress.Directories++
			result.Directories++
		}
		progress.CurrentPath = catalogPath

		if err := yield(entry); err != nil {
			return err
		}
		now := time.Now()
		if onProgress != nil && (progress.Files+progress.Directories)%250 == 0 && now.Sub(lastReport) >= 100*time.Millisecond {
			progress.LastReportedAt = now
			onProgress(progress)
			lastReport = now
		}
		return nil
	})
	if err == nil {
		// The root may vanish after the last entry without causing an error.
		err = checkRoot()
	}
	result.Duration = time.Since(started)
	if onProgress != nil {
		progress.LastReportedAt = time.Now()
		onProgress(progress)
	}
	if err != nil {
		return result, fmt.Errorf("scan %s: %w", absRoot, err)
	}
	return result, nil
}

func excluded(catalogPath, name string, patterns []string) bool {
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(filepath.ToSlash(pattern))
		if pattern == "" {
			continue
		}
		matchedPath, _ := path.Match(pattern, catalogPath)
		matchedName, _ := path.Match(pattern, name)
		directoryPattern := strings.TrimSuffix(pattern, "/**")
		matchesDirectoryTree := strings.HasSuffix(pattern, "/**") &&
			(catalogPath == directoryPattern || strings.HasPrefix(catalogPath, directoryPattern+"/"))
		if matchedPath || matchedName || matchesDirectoryTree {
			return true
		}
		if runtime.GOOS == "windows" {
			lowerPattern := strings.ToLower(pattern)
			lowerPath := strings.ToLower(catalogPath)
			lowerName := strings.ToLower(name)
			matchedPath, _ = path.Match(lowerPattern, lowerPath)
			matchedName, _ = path.Match(lowerPattern, lowerName)
			if matchedPath || matchedName {
				return true
			}
		}
	}
	return false
}

func parentCatalogPath(catalogPath string) string {
	parent := path.Dir(catalogPath)
	if parent == "." || parent == "/" {
		return ""
	}
	return parent
}
