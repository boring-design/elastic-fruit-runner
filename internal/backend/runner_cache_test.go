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

func TestOpenRunnerTarballCachesAndDeduplicates(t *testing.T) {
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
	files := make([]*os.File, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			files[idx], errs[idx] = openRunnerTarball(context.Background(), "2.339.1", srv.URL)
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
		f := files[i]
		t.Cleanup(func() { _ = f.Close() })
	}
	if files[0].Name() != files[1].Name() {
		t.Fatalf("paths mismatch: %q vs %q", files[0].Name(), files[1].Name())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("HTTP calls for concurrent download = %d, want 1", got)
	}

	// Second call hits disk cache with zero HTTP calls.
	cachedFile, err := openRunnerTarball(context.Background(), "2.339.1", srv.URL)
	if err != nil {
		t.Fatalf("cached openRunnerTarball error = %v", err)
	}
	defer cachedFile.Close()
	if cachedFile.Name() != files[0].Name() {
		t.Fatalf("cached path = %q, want %q", cachedFile.Name(), files[0].Name())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("HTTP calls after cache hit = %d, want 1", got)
	}

	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Fatalf("stale cached tarball %s still exists (err=%v)", stalePath, err)
	}
}

func TestOpenRunnerTarballRetriesTransientFailure(t *testing.T) {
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

	f, err := openRunnerTarball(context.Background(), "2.339.1", srv.URL)
	if err != nil {
		t.Fatalf("openRunnerTarball() error = %v", err)
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || info.Size() == 0 {
		t.Fatalf("cached tarball %s is not ready (err=%v)", f.Name(), err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("HTTP calls = %d, want 2", got)
	}
}

func TestOpenRunnerTarballRejectsCorruptArchiveAndTrailer(t *testing.T) {
	resetRunnerTarballCache(t)

	if _, err := openRunnerTarball(context.Background(), "../bad", "https://example.invalid/r.tar.gz"); err == nil {
		t.Fatal("expected error for invalid version")
	}

	// Valid tar.gz with a corrupted gzip CRC32 trailer (last 8 bytes).
	validTarball := filepath.Join(t.TempDir(), "runner.tar.gz")
	writeFakeRunnerTarball(t, validTarball, "2.339.1")
	corruptTrailer, err := os.ReadFile(validTarball)
	if err != nil {
		t.Fatalf("read fake tarball: %v", err)
	}
	corruptTrailer[len(corruptTrailer)-6] ^= 0xff

	for _, tc := range []struct {
		name string
		body []byte
	}{
		{name: "invalid gzip header", body: []byte("not a valid gzip archive")},
		{name: "corrupt gzip trailer", body: corruptTrailer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()
			runnerDownloadClient = srv.Client()

			_, err := openRunnerTarball(context.Background(), "2.339.1", srv.URL)
			if err == nil || !strings.Contains(err.Error(), "validate actions/runner 2.339.1 tarball") {
				t.Fatalf("openRunnerTarball() error = %v, want validation error", err)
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
		})
	}
}
