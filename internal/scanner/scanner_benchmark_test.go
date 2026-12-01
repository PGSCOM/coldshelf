package scanner_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/scanner"
)

func BenchmarkScanMetadata1000Files(b *testing.B) {
	root := b.TempDir()
	for index := 0; index < 1000; index++ {
		directory := filepath.Join(root, fmt.Sprintf("group-%02d", index%20))
		if err := os.MkdirAll(directory, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, fmt.Sprintf("entry-%05d.txt", index)), []byte("fixture"), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		_, err := scanner.Scan(context.Background(), root, scanner.Options{}, func(catalog.Entry) error { return nil }, nil, nil)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkFullHash measures the CPU side of verification (SHA-256 through
// FullHash, no disk) in MB/s. Run it on a Raspberry Pi before trusting it as
// a verifier: see docs/AUTOMATION.md.
func BenchmarkFullHash(b *testing.B) {
	data := bytes.Repeat([]byte("coldshelf"), 8<<20/9)
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		if _, _, err := scanner.FullHash(context.Background(), bytes.NewReader(data)); err != nil {
			b.Fatal(err)
		}
	}
}
