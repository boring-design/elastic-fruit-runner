package backend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func resetRunnerTarballCache(t *testing.T) {
	t.Helper()
	oldBase := runnerCacheBaseDir
	oldClient := runnerDownloadClient
	oldBackoff := runnerDownloadBackoff

	runnerCacheBaseDir = t.TempDir()
	runnerDownloadBackoff = time.Millisecond

	t.Cleanup(func() {
		runnerCacheBaseDir = oldBase
		runnerDownloadClient = oldClient
		runnerDownloadBackoff = oldBackoff
	})
}

func TestEnsureRunnerTarballCachesAndDeduplicates(t *testing.T) {
	resetRunnerTarballCache(t)

	tarball := filepath.Join(t.TempDir(), "runner.tar.gz")
	writeFakeRunnerTarball(t, tarball, "2.339.1")
	tarballBytes, err := os.ReadFile(tarball)
	if err != nil {
		t.Fatalf("read fake tarball: %v", err)
	}

	var calls atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-gate
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(tarballBytes)
	}))
	defer srv.Close()
	runnerDownloadClient = srv.Client()

	// Pre-create an older cached version to verify pruning.
	cacheDir, err := runnerCacheDir()
	if err != nil {
		t.Fatalf("runnerCacheDir: %v", err)
	}
	stalePath := filepath.Join(cacheDir, "actions-runner-osx-arm64-2.338.0.tar.gz")
	if err := os.WriteFile(stalePath, []byte("old"), 0o644); err != nil {
		t.Fatalf("write stale tarball: %v", err)
	}

	// Start two concurrent callers; only one HTTP download should happen.
	var wg sync.WaitGroup
	paths := make([]string, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			paths[idx], errs[idx] = ensureRunnerTarball(context.Background(), "2.339.1", srv.URL)
		}(i)
	}
	<-started
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d error = %v", i, err)
		}
	}
	if paths[0] != paths[1] {
		t.Fatalf("paths mismatch: %q vs %q", paths[0], paths[1])
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("HTTP calls for concurrent download = %d, want 1", got)
	}

	// Second call hits disk cache with zero HTTP calls.
	cachedPath, err := ensureRunnerTarball(context.Background(), "2.339.1", srv.URL)
	if err != nil {
		t.Fatalf("cached ensureRunnerTarball error = %v", err)
	}
	if cachedPath != paths[0] {
		t.Fatalf("cached path = %q, want %q", cachedPath, paths[0])
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("HTTP calls after cache hit = %d, want 1", got)
	}

	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Fatalf("stale cached tarball %s still exists (err=%v)", stalePath, err)
	}
}

func TestEnsureRunnerTarballRetriesTransientFailure(t *testing.T) {
	resetRunnerTarballCache(t)

	tarball := filepath.Join(t.TempDir(), "runner.tar.gz")
	writeFakeRunnerTarball(t, tarball, "2.339.1")
	tarballBytes, err := os.ReadFile(tarball)
	if err != nil {
		t.Fatalf("read fake tarball: %v", err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(tarballBytes)
	}))
	defer srv.Close()
	runnerDownloadClient = srv.Client()

	path, err := ensureRunnerTarball(context.Background(), "2.339.1", srv.URL)
	if err != nil {
		t.Fatalf("ensureRunnerTarball() error = %v", err)
	}
	if !isCachedTarballReady(path) {
		t.Fatalf("cached tarball %s is not ready", path)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("HTTP calls = %d, want 2", got)
	}
}

func TestEnsureRunnerTarballRejectsCorruptArchiveAndInvalidVersion(t *testing.T) {
	resetRunnerTarballCache(t)

	if _, err := ensureRunnerTarball(context.Background(), "../bad", "https://example.invalid/r.tar.gz"); err == nil {
		t.Fatal("expected error for invalid version")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not a valid gzip archive"))
	}))
	defer srv.Close()
	runnerDownloadClient = srv.Client()

	_, err := ensureRunnerTarball(context.Background(), "2.339.1", srv.URL)
	if err == nil || !strings.Contains(err.Error(), "validate actions/runner 2.339.1 tarball") {
		t.Fatalf("ensureRunnerTarball() error = %v, want validation error", err)
	}

	cacheDir, err := runnerCacheDir()
	if err != nil {
		t.Fatalf("runnerCacheDir: %v", err)
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("cache dir should be empty after failed download, got %d files", len(entries))
	}
}
