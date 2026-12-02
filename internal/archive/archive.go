// Package archive lists the members of .zip, .tar and .tar.gz files for the
// catalog. It only reads: member names are data and are never turned into
// filesystem paths, and nested archives are not opened. .7z is not supported.
package archive

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// Limits bound the work done for one archive.
type Limits struct {
	// MaxMembers is the most members listed from one archive.
	MaxMembers int
	// MaxBytes is the most bytes read while streaming a .tar.gz (the
	// decompressed size); it stops a decompression bomb. Plain .tar skips
	// data with Seek and zip reads only its central directory.
	MaxBytes int64
}

// DefaultLimits are used when a field is zero.
var DefaultLimits = Limits{MaxMembers: 1_000_000, MaxBytes: 16 << 30}

// Member is one regular file inside an archive. Path is verbatim from the
// archive. CRC32 is set for zip only.
type Member struct {
	Path       string
	Size       int64
	ModifiedAt time.Time
	CRC32      uint32
}

// Kind returns "zip", "tar" or "tgz" for a file name, or "" for anything else.
func Kind(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return "zip"
	case strings.HasSuffix(lower, ".tar"):
		return "tar"
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return "tgz"
	}
	return ""
}

// List returns the regular-file members of the archive at file. Any error
// (corrupt archive, limit reached) returns no members: a partial listing
// would look complete.
func List(ctx context.Context, file, kind string, limits Limits) ([]Member, error) {
	if limits.MaxMembers <= 0 {
		limits.MaxMembers = DefaultLimits.MaxMembers
	}
	if limits.MaxBytes <= 0 {
		limits.MaxBytes = DefaultLimits.MaxBytes
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if kind == "zip" {
		return listZip(ctx, f, limits)
	}
	return listTar(ctx, f, kind == "tgz", limits)
}

func listZip(ctx context.Context, f *os.File, limits Limits) ([]Member, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	r, err := zip.NewReader(f, info.Size())
	if err != nil {
		return nil, fmt.Errorf("read zip directory: %w", err)
	}
	// ponytail: archive/zip loads the whole central directory before this
	// check; its size is bounded by the file, not by MaxMembers.
	if len(r.File) > limits.MaxMembers {
		return nil, fmt.Errorf("more than %d members", limits.MaxMembers)
	}
	out := make([]Member, 0, len(r.File))
	for _, item := range r.File {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if item.FileInfo().IsDir() || strings.HasSuffix(item.Name, "/") {
			continue
		}
		// Encrypted members are listed by name too; their data is never read.
		out = append(out, Member{Path: item.Name, Size: int64(item.UncompressedSize64),
			ModifiedAt: item.Modified, CRC32: item.CRC32})
	}
	return out, nil
}

var errTooBig = errors.New("archive stream is larger than the byte limit")

type limitReader struct {
	r io.Reader
	n int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		return 0, errTooBig
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}

func listTar(ctx context.Context, f *os.File, gz bool, limits Limits) ([]Member, error) {
	var source io.Reader = f
	if gz {
		zr, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("open gzip: %w", err)
		}
		defer zr.Close()
		source = &limitReader{zr, limits.MaxBytes}
	}
	tr := tar.NewReader(source)
	var out []Member
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read tar header: %w", err)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		if len(out) >= limits.MaxMembers {
			return nil, fmt.Errorf("more than %d members", limits.MaxMembers)
		}
		out = append(out, Member{Path: header.Name, Size: header.Size, ModifiedAt: header.ModTime})
	}
}
