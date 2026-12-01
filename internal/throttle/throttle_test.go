package throttle

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

func TestParseRate(t *testing.T) {
	t.Parallel()
	for input, want := range map[string]int64{
		"": 0, "0": 0, "off": 0, "4096": 4096, "50M": 50_000_000, "50MB/s": 50_000_000, "1G": 1_000_000_000,
		"1.5g": 1_500_000_000, "800Ki": 800 * 1024, "2MiB/s": 2 << 20, " 10 MiB ": 10 << 20, "1T": 1e12,
	} {
		if got, err := ParseRate(input); err != nil || got != want {
			t.Errorf("ParseRate(%q) = %d, %v; want %d", input, got, err, want)
		}
	}
	for _, input := range []string{"fast", "-1M", "10X", "M", "100", "1e30", "NaN", "Inf"} {
		if got, err := ParseRate(input); err == nil {
			t.Errorf("ParseRate(%q) = %d, want an error", input, got)
		}
	}
}

// fakeClock advances only when the limiter sleeps.
type fakeClock struct {
	now   time.Time
	slept time.Duration
}

func newFakeLimiter(rate int64) (*Limiter, *fakeClock) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	l := New(rate)
	l.now = func() time.Time { return clock.now }
	l.sleep = func(_ context.Context, d time.Duration) error {
		clock.slept += d
		clock.now = clock.now.Add(d)
		return nil
	}
	return l, clock
}

func TestLimiterHoldsTheRate(t *testing.T) {
	t.Parallel()
	l, clock := newFakeLimiter(1000)
	// One second of burst, then nine more seconds for 9000 bytes.
	for range 100 {
		if err := l.Wait(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	if clock.slept != 9*time.Second {
		t.Fatalf("10000 bytes at 1000 B/s with a 1 s burst slept %v, want 9s", clock.slept)
	}
	// Idle time refills at most one second of tokens.
	clock.now = clock.now.Add(time.Hour)
	clock.slept = 0
	if err := l.Wait(context.Background(), 3000); err != nil {
		t.Fatal(err)
	}
	if clock.slept != 2*time.Second {
		t.Fatalf("after an idle hour, 3000 bytes slept %v, want 2s", clock.slept)
	}
}

func TestNilLimiterNeverWaits(t *testing.T) {
	t.Parallel()
	if New(0) != nil || New(-5) != nil {
		t.Fatal("non-positive rates must be unlimited")
	}
	var l *Limiter
	if err := l.Wait(context.Background(), 1<<30); err != nil {
		t.Fatal(err)
	}
	r := bytes.NewReader([]byte("x"))
	if Reader(context.Background(), r, nil) != io.Reader(r) {
		t.Fatal("a nil limiter must not wrap the reader")
	}
}

func TestReaderKeepsEachWaitShort(t *testing.T) {
	t.Parallel()
	// A 256 KiB buffer at the minimum rate would sleep 256 s per read; the
	// reader splits it into 1 KiB reads (1 s each) instead.
	l, clock := newFakeLimiter(1024)
	r := Reader(context.Background(), bytes.NewReader(make([]byte, 1<<20)), l)
	buffer := make([]byte, 256<<10)
	for range 5 {
		before := clock.slept
		n, err := r.Read(buffer)
		if err != nil || n != 1024 || clock.slept-before > time.Second {
			t.Fatalf("read %d bytes, slept %v, %v", n, clock.slept-before, err)
		}
	}
	// Fast rates keep the caller's buffer.
	r = Reader(context.Background(), bytes.NewReader(make([]byte, 1<<20)), New(1e9))
	if n, err := r.Read(buffer); err != nil || n != len(buffer) {
		t.Fatalf("fast read: %d, %v", n, err)
	}
}

func TestReaderStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Real sleeping limiter: four 1 KiB reads empty the one-second burst,
	// the fifth must wait and returns the cancellation instead of sleeping.
	r := Reader(ctx, bytes.NewReader(make([]byte, 8192)), New(4096))
	buffer := make([]byte, 4096)
	for range 4 {
		if _, err := r.Read(buffer); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := r.Read(buffer); n != 1024 || !errors.Is(err, context.Canceled) {
		t.Fatalf("fifth read: %d, %v", n, err)
	}
}
