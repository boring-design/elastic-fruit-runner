package backend

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	runnerTarballPrefix          = "actions-runner-osx-arm64-"
	runnerTarballSuffix          = ".tar.gz"
	runnerDownloadMaxAttempts    = 3
	runnerDownloadAttemptTimeout = 2 * time.Minute
	runnerDownloadTotalTimeout   = 6 * time.Minute
	runnerDownloadInitialBackoff = 2 * time.Second
)

type tarballDownload struct {
	done chan struct{}
	err  error
}

var (
	runnerCacheBaseDir     = ""
	runnerDownloadClient   = &http.Client{Timeout: runnerDownloadAttemptTimeout}
	runnerDownloadBackoff  = runnerDownloadInitialBackoff
	runnerCacheMu          sync.Mutex
	activeTarballDownloads = map[string]*tarballDownload{}
)

// openRunnerTarball returns an open handle to a validated cached copy of
// actions/runner for version, downloading it once per version on the host so
// ephemeral VMs never contend over GitHub downloads on startup. Opening the
// file under runnerCacheMu keeps the handle valid even if a newer version later
// prunes the old cache entry on disk.
func openRunnerTarball(ctx context.Context, version, downloadURL string) (*os.File, error) {
	if !runnerVersionRe.MatchString(version) {
		return nil, fmt.Errorf("invalid actions/runner version %q for tarball cache", version)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("check actions/runner %s tarball cache: %w", version, err)
	}

	dir, err := runnerCacheDir()
	if err != nil {
		return nil, err
	}
	targetName := runnerTarballPrefix + version + runnerTarballSuffix
	targetPath := filepath.Join(dir, targetName)

	for {
		runnerCacheMu.Lock()
		if f, ok := openReadyTarballLocked(targetPath); ok {
			runnerCacheMu.Unlock()
			return f, nil
		}
		call := getOrStartTarballDownloadLocked(version, dir, targetName, targetPath, downloadURL)
		runnerCacheMu.Unlock()

		select {
		case <-call.done:
			if call.err != nil {
				return nil, call.err
			}
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for actions/runner %s tarball cache: %w", version, ctx.Err())
		}
	}
}

func openReadyTarballLocked(path string) (*os.File, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() == 0 {
		_ = f.Close()
		return nil, false
	}
	return f, true
}

func getOrStartTarballDownloadLocked(version, dir, targetName, targetPath, downloadURL string) *tarballDownload {
	if existing, ok := activeTarballDownloads[version]; ok {
		return existing
	}

	call := &tarballDownload{done: make(chan struct{})}
	activeTarballDownloads[version] = call
	go func() {
		defer func() {
			runnerCacheMu.Lock()
			delete(activeTarballDownloads, version)
			runnerCacheMu.Unlock()
			close(call.done)
		}()

		dlCtx, cancel := context.WithTimeout(context.Background(), runnerDownloadTotalTimeout)
		defer cancel()

		if err := downloadAndCacheTarball(dlCtx, version, dir, targetName, targetPath, downloadURL); err != nil {
			call.err = err
			return
		}
	}()
	return call
}

func runnerCacheDir() (string, error) {
	base := runnerCacheBaseDir
	if base == "" {
		var err error
		base, err = os.UserCacheDir()
		if err != nil {
			base = os.TempDir()
		}
	}
	dir := filepath.Join(base, "elastic-fruit-runner", "runner-tarballs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create actions/runner cache dir %s: %w", dir, err)
	}
	return dir, nil
}

func downloadAndCacheTarball(ctx context.Context, version, dir, targetName, targetPath, downloadURL string) error {
	slog.Info("downloading actions/runner tarball to host cache", "version", version, "url", downloadURL, "path", targetPath)
	backoff := runnerDownloadBackoff
	var lastErr error

	for attempt := 1; attempt <= runnerDownloadMaxAttempts; attempt++ {
		lastErr = downloadTarballOnce(ctx, version, dir, targetPath, downloadURL)
		if lastErr == nil {
			slog.Info("cached actions/runner tarball on host", "version", version, "path", targetPath)
			runnerCacheMu.Lock()
			if len(activeTarballDownloads) <= 1 {
				pruneOldRunnerTarballsLocked(dir, targetName)
			}
			runnerCacheMu.Unlock()
			return nil
		}
		if attempt == runnerDownloadMaxAttempts || ctx.Err() != nil {
			break
		}
		slog.Warn("actions/runner tarball download failed, retrying",
			"version", version, "attempt", attempt, "retry_in", backoff, "err", lastErr)
		if !sleepContext(ctx, backoff) {
			return fmt.Errorf("download actions/runner %s tarball: %w", version, ctx.Err())
		}
		backoff *= 2
	}
	return fmt.Errorf("download actions/runner %s tarball from %s after %d attempts: %w",
		version, downloadURL, runnerDownloadMaxAttempts, lastErr)
}

func downloadTarballOnce(ctx context.Context, version, dir, targetPath, downloadURL string) error {
	reqCtx, cancel := context.WithTimeout(ctx, runnerDownloadAttemptTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, downloadURL, http.NoBody)
	if err != nil {
		return fmt.Errorf("build download request for actions/runner %s (%s): %w", version, downloadURL, err)
	}

	resp, err := runnerDownloadClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch actions/runner %s (%s): %w", version, downloadURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch actions/runner %s (%s): HTTP %s", version, downloadURL, resp.Status)
	}

	tmp, err := os.CreateTemp(dir, "runner-*.tar.gz.tmp")
	if err != nil {
		return fmt.Errorf("create temp tarball in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmp, resp.Body); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write actions/runner %s tarball %s: %w", version, tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close actions/runner %s tarball %s: %w", version, tmpPath, err)
	}

	if err := validateRunnerTarball(tmpPath); err != nil {
		return fmt.Errorf("validate actions/runner %s tarball %s: %w", version, tmpPath, err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("move actions/runner %s tarball to %s: %w", version, targetPath, err)
	}
	cleanupTmp = false
	return nil
}

func validateRunnerTarball(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open tarball %s: %w", path, err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("read gzip header of %s: %w", path, err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	hasRunScript := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar entry in %s: %w", path, err)
		}
		if strings.TrimPrefix(hdr.Name, "./") == "run.sh" {
			hasRunScript = true
		}
	}
	if !hasRunScript {
		return fmt.Errorf("tarball %s does not contain run.sh", path)
	}
	// Drain any trailing bytes after tar's end-of-archive marker so gzip
	// verifies its CRC32/ISIZE trailer.
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return fmt.Errorf("verify gzip checksum of %s: %w", path, err)
	}
	return nil
}

func pruneOldRunnerTarballsLocked(dir, keepName string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		slog.Warn("list actions/runner cache dir for cleanup", "dir", dir, "err", err)
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == keepName {
			continue
		}
		if strings.HasPrefix(name, runnerTarballPrefix) && strings.HasSuffix(name, runnerTarballSuffix) {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				slog.Warn("remove stale actions/runner tarball", "path", filepath.Join(dir, name), "err", err)
			}
		}
	}
}

func sleepContext(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
