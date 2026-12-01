// Package throttle limits read throughput with a token bucket, so a long scan
// or verification can leave bandwidth for other work on the same disk or bus.
package throttle

import (
	"context"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// Limiter is a token bucket refilled at a fixed rate in bytes per second,
// holding at most one second of tokens. A nil Limiter never waits. A Limiter
// is used by one job at a time; it is not safe for concurrent use.
type Limiter struct {
	rate   float64
	tokens float64
	last   time.Time
	now    func() time.Time
	sleep  func(context.Context, time.Duration) error
}

// New returns a Limiter for bytesPerSecond, or nil (unlimited) when it is not
// positive.
func New(bytesPerSecond int64) *Limiter {
	if bytesPerSecond <= 0 {
		return nil
	}
	return &Limiter{rate: float64(bytesPerSecond), tokens: float64(bytesPerSecond), now: time.Now, sleep: sleepContext}
}

// Wait accounts for n bytes already read and sleeps as long as the bucket is
// in debt. It returns ctx.Err() unwrapped if ctx ends while sleeping.
func (l *Limiter) Wait(ctx context.Context, n int) error {
	if l == nil || n <= 0 {
		return nil
	}
	now := l.now()
	if !l.last.IsZero() {
		l.tokens = math.Min(l.rate, l.tokens+now.Sub(l.last).Seconds()*l.rate)
	}
	l.last = now
	l.tokens -= float64(n)
	if l.tokens >= 0 {
		return nil
	}
	// The sleep refills exactly the debt: the next call adds the elapsed time.
	return l.sleep(ctx, time.Duration(-l.tokens/l.rate*float64(time.Second)))
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Reader returns r throttled by l, or r itself when l is nil.
func Reader(ctx context.Context, r io.Reader, l *Limiter) io.Reader {
	if l == nil {
		return r
	}
	return &reader{ctx: ctx, r: r, l: l}
}

type reader struct {
	ctx context.Context
	r   io.Reader
	l   *Limiter
}

// Read reads at most a quarter second of the rate (at least 1 KiB) at a
// time, so each wait stays short whatever the caller's buffer: a slow rate
// never stalls progress reports or heartbeats for minutes.
func (r *reader) Read(p []byte) (int, error) {
	if chunk := max(int(r.l.rate/4), 1024); len(p) > chunk {
		p = p[:chunk]
	}
	n, err := r.r.Read(p)
	if waitErr := r.l.Wait(r.ctx, n); waitErr != nil {
		return n, waitErr
	}
	return n, err
}

// ParseRate parses a rate in bytes per second: a plain number, or a number
// with a decimal (K, M, G, T = 1000^n) or binary (Ki, Mi, Gi, Ti = 1024^n)
// suffix, optionally followed by "B" and "/s": "50M", "1G", "800KiB/s".
// An empty string, "0" or "off" means unlimited and returns 0.
func ParseRate(value string) (int64, error) {
	text := strings.TrimSpace(value)
	if text == "" || strings.EqualFold(text, "off") {
		return 0, nil
	}
	unit := strings.TrimSuffix(strings.ToLower(text), "/s")
	unit = strings.TrimSuffix(unit, "b")
	multiplier := 1.0
	for _, suffix := range []struct {
		text  string
		value float64
	}{
		{"ki", 1 << 10}, {"mi", 1 << 20}, {"gi", 1 << 30}, {"ti", 1 << 40},
		{"k", 1e3}, {"m", 1e6}, {"g", 1e9}, {"t", 1e12},
	} {
		if strings.HasSuffix(unit, suffix.text) {
			unit, multiplier = strings.TrimSuffix(unit, suffix.text), suffix.value
			break
		}
	}
	number, err := strconv.ParseFloat(strings.TrimSpace(unit), 64)
	if err != nil || number < 0 || math.IsInf(number, 0) || math.IsNaN(number) {
		return 0, fmt.Errorf("invalid rate %q: use bytes per second such as 50M, 1G or 800Ki", value)
	}
	rate := number * multiplier
	if rate > math.MaxInt64/2 {
		return 0, fmt.Errorf("invalid rate %q: too large", value)
	}
	if rate > 0 && rate < 1024 {
		return 0, fmt.Errorf("invalid rate %q: the minimum is 1Ki (1024 bytes per second)", value)
	}
	return int64(rate), nil
}
