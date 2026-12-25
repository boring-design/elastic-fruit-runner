package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	defaultRunnerReleaseURL     = "https://api.github.com/repos/actions/runner/releases/latest"
	runnerVersionRequestTimeout = 15 * time.Second
	defaultRunnerVersionTTL     = 6 * time.Hour
)

var (
	runnerReleaseURL = defaultRunnerReleaseURL
	runnerVersionTTL = defaultRunnerVersionTTL
	runnerVersionNow = time.Now
	runnerHTTPClient = &http.Client{Timeout: runnerVersionRequestTimeout}
	runnerVersionRe  = regexp.MustCompile(`^\d+\.\d+\.\d+([.-][0-9A-Za-z.-]+)?$`)

	versionMu       sync.Mutex
	resolvedVersion string
	resolvedAt      time.Time
)

// ResolveRunnerVersion fetches the latest actions/runner release tag from
// GitHub and caches it for runnerVersionTTL. Failed refreshes do not poison
// an empty cache, and fall back to the last known version if one is cached.
func ResolveRunnerVersion(ctx context.Context) (string, error) {
	versionMu.Lock()
	defer versionMu.Unlock()

	if resolvedVersion != "" && runnerVersionNow().Sub(resolvedAt) < runnerVersionTTL {
		return resolvedVersion, nil
	}

	reqCtx, cancel := context.WithTimeout(ctx, runnerVersionRequestTimeout)
	defer cancel()

	version, err := fetchLatestRunnerVersion(reqCtx, runnerHTTPClient, runnerReleaseURL)
	if err != nil {
		if resolvedVersion != "" {
			slog.Warn("failed to refresh latest actions/runner version, using cached version",
				"cached_version", resolvedVersion, "err", err)
			return resolvedVersion, nil
		}
		return "", err
	}

	resolvedVersion = version
	resolvedAt = runnerVersionNow()
	return resolvedVersion, nil
}

func fetchLatestRunnerVersion(ctx context.Context, client *http.Client, endpoint string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return "", fmt.Errorf("build latest runner release request %s: %w", endpoint, err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch latest runner release %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch latest runner release %s: GitHub API returned %s", endpoint, resp.Status)
	}

	var release struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return "", fmt.Errorf("decode latest runner release response from %s: %w", endpoint, err)
	}

	version := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(release.TagName), "v"))
	if !runnerVersionRe.MatchString(version) {
		return "", fmt.Errorf("invalid actions/runner release tag %q from %s", release.TagName, endpoint)
	}
	return version, nil
}
