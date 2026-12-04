package server_test

import (
	"net/http"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

func TestSpaceOverTimeRoute(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	var month []catalog.SpaceBucket
	if code, body := f.do(http.MethodGet, "/api/space-over-time", nil, &month); code != http.StatusOK || len(month) != 30 {
		t.Fatalf("default period: %d %s", code, body)
	}
	var week []catalog.SpaceBucket
	if code, body := f.do(http.MethodGet, "/api/space-over-time?period=7d", nil, &week); code != http.StatusOK || len(week) != 7 {
		t.Fatalf("7d: %d %s", code, body)
	}
	if code, body := f.do(http.MethodGet, "/api/space-over-time?period=1w", nil, nil); code != http.StatusBadRequest {
		t.Fatalf("unknown period: %d %s", code, body)
	}
}
