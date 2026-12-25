package backend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func resetRunnerVersionCache(t *testing.T) {
	t.Helper()
	oldURL := runnerReleaseURL
	oldTTL := runnerVersionTTL
	oldNow := runnerVersionNow
	oldClient := runnerHTTPClient

	versionMu.Lock()
	resolvedVersion = ""
	resolvedAt = time.Time{}
	versionMu.Unlock()

	t.Cleanup(func() {
		versionMu.Lock()
		resolvedVersion = ""
		resolvedAt = time.Time{}
		versionMu.Unlock()
		runnerReleaseURL = oldURL
		runnerVersionTTL = oldTTL
		runnerVersionNow = oldNow
		runnerHTTPClient = oldClient
	})
}

func TestResolveRunnerVersionCachesAndRefreshesAfterTTL(t *testing.T) {
	resetRunnerVersionCache(t)

	var calls atomic.Int32
	var currentTag atomic.Value
	currentTag.Store("v2.339.0")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"` + currentTag.Load().(string) + `"}`))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	runnerReleaseURL = srv.URL
	runnerVersionTTL = time.Hour
	runnerVersionNow = func() time.Time { return now }
	runnerHTTPClient = srv.Client()

	v, err := ResolveRunnerVersion(context.Background())
	if err != nil {
		t.Fatalf("first ResolveRunnerVersion() error = %v", err)
	}
	if v != "2.339.0" {
		t.Fatalf("first ResolveRunnerVersion() = %q, want %q", v, "2.339.0")
	}

	// Within TTL: returns cached version without hitting the server again.
	now = now.Add(30 * time.Minute)
	currentTag.Store("v2.339.1")
	v, err = ResolveRunnerVersion(context.Background())
	if err != nil {
		t.Fatalf("cached ResolveRunnerVersion() error = %v", err)
	}
	if v != "2.339.0" {
		t.Fatalf("cached ResolveRunnerVersion() = %q, want %q", v, "2.339.0")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("server calls within TTL = %d, want 1", got)
	}

	// After TTL: refreshes and returns the newer release.
	now = now.Add(31 * time.Minute)
	v, err = ResolveRunnerVersion(context.Background())
	if err != nil {
		t.Fatalf("refreshed ResolveRunnerVersion() error = %v", err)
	}
	if v != "2.339.1" {
		t.Fatalf("refreshed ResolveRunnerVersion() = %q, want %q", v, "2.339.1")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("server calls after TTL = %d, want 2", got)
	}
}

func TestResolveRunnerVersionErrorRecoveryAndFallback(t *testing.T) {
	resetRunnerVersionCache(t)

	var status atomic.Int32
	var body atomic.Value
	status.Store(http.StatusInternalServerError)
	body.Store(`{"message":"server error"}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	runnerReleaseURL = srv.URL
	runnerVersionTTL = time.Hour
	runnerVersionNow = func() time.Time { return now }
	runnerHTTPClient = srv.Client()

	// Initial failure must not poison the cache.
	if _, err := ResolveRunnerVersion(context.Background()); err == nil {
		t.Fatal("initial failed ResolveRunnerVersion() error = nil, want error")
	}

	// Invalid tag must also fail without poisoning the cache.
	status.Store(http.StatusOK)
	body.Store(`{"tag_name":"not-a-version"}`)
	if _, err := ResolveRunnerVersion(context.Background()); err == nil {
		t.Fatal("invalid tag ResolveRunnerVersion() error = nil, want error")
	}

	// Next call succeeds once endpoint recovers.
	body.Store(`{"tag_name":"v2.339.1"}`)
	v, err := ResolveRunnerVersion(context.Background())
	if err != nil {
		t.Fatalf("recovered ResolveRunnerVersion() error = %v", err)
	}
	if v != "2.339.1" {
		t.Fatalf("recovered ResolveRunnerVersion() = %q, want %q", v, "2.339.1")
	}

	// Transient failure after TTL expiry falls back to last known good version.
	now = now.Add(2 * time.Hour)
	status.Store(http.StatusTooManyRequests)
	body.Store(`{"message":"rate limited"}`)
	v, err = ResolveRunnerVersion(context.Background())
	if err != nil {
		t.Fatalf("fallback ResolveRunnerVersion() error = %v", err)
	}
	if v != "2.339.1" {
		t.Fatalf("fallback ResolveRunnerVersion() = %q, want %q", v, "2.339.1")
	}
}
