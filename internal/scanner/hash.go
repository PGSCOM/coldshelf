package scanner

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"

	"github.com/CAOShurong/coldshelf/internal/throttle"
)

const quickSampleSize int64 = 64 * 1024

// FullHash reads r to the end and returns its full SHA-256 as
// "sha256:<hex>" plus the bytes read. A cancelled ctx stops it between reads
// and returns ctx.Err() unwrapped.
func FullHash(ctx context.Context, r io.Reader) (string, int64, error) {
	hasher := sha256.New()
	buffer := make([]byte, 256*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return "", total, err
		}
		n, readErr := r.Read(buffer)
		if n > 0 {
			_, _ = hasher.Write(buffer[:n])
			total += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", total, fmt.Errorf("hash file: %w", readErr)
		}
	}
	return "sha256:" + hex.EncodeToString(hasher.Sum(nil)), total, nil
}

func hashFile(ctx context.Context, path string, size int64, mode HashMode, limiter *throttle.Limiter) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open for hashing: %w", err)
	}
	defer file.Close()
	reader := throttle.Reader(ctx, file, limiter)

	if mode == HashFull {
		hash, _, err := FullHash(ctx, reader)
		return hash, err
	}

	hasher := sha256.New()
	var sizeBytes [8]byte
	binary.LittleEndian.PutUint64(sizeBytes[:], uint64(size))
	_, _ = hasher.Write(sizeBytes[:])
	firstBytes := quickSampleSize
	if size < firstBytes {
		firstBytes = size
	}
	if _, err := io.CopyN(hasher, reader, firstBytes); err != nil && err != io.EOF {
		return "", fmt.Errorf("hash first sample: %w", err)
	}
	if size > quickSampleSize {
		start := size - quickSampleSize
		if start < quickSampleSize {
			start = quickSampleSize
		}
		if _, err := file.Seek(start, io.SeekStart); err != nil {
			return "", fmt.Errorf("seek last sample: %w", err)
		}
		if _, err := io.Copy(hasher, reader); err != nil {
			return "", fmt.Errorf("hash last sample: %w", err)
		}
	}
	return "quick:" + hex.EncodeToString(hasher.Sum(nil)), nil
}
