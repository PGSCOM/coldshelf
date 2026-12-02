package importer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"strings"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

// RcloneResult counts what an lsjson listing produced.
type RcloneResult struct {
	Files       int64
	Directories int64
	Bytes       int64
	Hashed      int64
}

// ValidateRemote refuses anything that rclone could read as a flag or that is
// not a plain REMOTE:path argument.
func ValidateRemote(remote string) error {
	switch {
	case strings.TrimSpace(remote) == "":
		return errors.New("remote is empty")
	case strings.HasPrefix(remote, "-"):
		return fmt.Errorf("remote %q must not start with '-'", remote)
	case strings.ContainsAny(remote, "\x00\r\n"):
		return errors.New("remote contains control characters")
	}
	return nil
}

// RcloneList runs `rclone lsjson -R --hash --files-only REMOTE` (the only
// rclone invocation ColdShelf ever makes, no shell) and feeds the listing to
// RcloneJSON. A failing rclone returns an error; the caller must discard the
// partial snapshot.
func RcloneList(ctx context.Context, remote string, trustHashes bool, yield func(catalog.Entry) error) (RcloneResult, error) {
	if err := ValidateRemote(remote); err != nil {
		return RcloneResult{}, err
	}
	bin, err := exec.LookPath("rclone")
	if err != nil {
		return RcloneResult{}, fmt.Errorf("rclone not found in PATH: %w", err)
	}
	// "--" ends rclone's flags, so the remote can never be taken as one.
	cmd := exec.CommandContext(ctx, bin, "lsjson", "-R", "--hash", "--files-only", "--", remote)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return RcloneResult{}, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, n: 4096}
	if err := cmd.Start(); err != nil {
		return RcloneResult{}, err
	}
	result, parseErr := RcloneJSON(stdout, trustHashes, yield)
	if parseErr != nil {
		_ = cmd.Process.Kill()
		_, _ = io.Copy(io.Discard, stdout)
	}
	waitErr := cmd.Wait()
	if waitErr != nil {
		return result, fmt.Errorf("rclone lsjson failed: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	return result, parseErr
}

type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		chunk := p
		if len(chunk) > l.n {
			chunk = chunk[:l.n]
		}
		l.n -= len(chunk)
		_, _ = l.w.Write(chunk)
	}
	return len(p), nil
}

type lsjsonItem struct {
	Path    string            `json:"Path"`
	Name    string            `json:"Name"`
	Size    int64             `json:"Size"`
	ModTime string            `json:"ModTime"`
	IsDir   bool              `json:"IsDir"`
	Hashes  map[string]string `json:"Hashes"`
}

// RcloneJSON streams `rclone lsjson` output as catalog entries. A sha256: hash
// is stored only when trustHashes is set and the provider reported a SHA-256
// (ColdShelf did not compute it). Parent directories missing from a
// --files-only listing are synthesized once each.
func RcloneJSON(reader io.Reader, trustHashes bool, yield func(catalog.Entry) error) (RcloneResult, error) {
	var result RcloneResult
	decoder := json.NewDecoder(reader)
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return result, errors.New("invalid lsjson: expected a JSON array")
	}
	seenDirs := map[string]bool{}
	emitDir := func(p string) error {
		for p != "" && !seenDirs[p] {
			seenDirs[p] = true
			result.Directories++
			if err := yield(catalog.Entry{Path: p, ParentPath: parentOf(p), Name: path.Base(p), Kind: "directory", Hidden: strings.HasPrefix(path.Base(p), ".")}); err != nil {
				return err
			}
			p = parentOf(p)
		}
		return nil
	}
	for decoder.More() {
		var item lsjsonItem
		if err := decoder.Decode(&item); err != nil {
			return result, fmt.Errorf("invalid lsjson entry: %w", err)
		}
		p := strings.Trim(item.Path, "/")
		if p == "" {
			p = strings.Trim(item.Name, "/")
		}
		if p == "" {
			continue
		}
		for _, part := range strings.Split(p, "/") {
			if part == ".." || part == "." || part == "" {
				return result, fmt.Errorf("refusing path %q from the listing", item.Path)
			}
		}
		if item.IsDir {
			if err := emitDir(p); err != nil {
				return result, err
			}
			continue
		}
		if err := emitDir(parentOf(p)); err != nil {
			return result, err
		}
		entry := catalog.Entry{Path: p, ParentPath: parentOf(p), Name: path.Base(p), Kind: "file",
			Extension: strings.ToLower(strings.TrimPrefix(path.Ext(path.Base(p)), ".")), Hidden: strings.HasPrefix(path.Base(p), ".")}
		if item.Size > 0 {
			entry.Size = item.Size
		}
		if t, err := time.Parse(time.RFC3339Nano, item.ModTime); err == nil {
			entry.ModifiedAt = t
		}
		if sum := strings.ToLower(item.Hashes["sha256"]); trustHashes && len(sum) == 64 && isHex(sum) {
			entry.Hash = "sha256:" + sum
			result.Hashed++
		}
		result.Files++
		result.Bytes += entry.Size
		if err := yield(entry); err != nil {
			return result, err
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
		return result, errors.New("invalid lsjson: truncated array")
	}
	return result, nil
}

func parentOf(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

func isHex(s string) bool {
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}
