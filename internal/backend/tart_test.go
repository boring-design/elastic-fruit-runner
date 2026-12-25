package backend

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartRunnerScriptUpgradesOutdatedPreinstalledRunner(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name             string
		installedVersion string // empty means no preinstalled runner
		targetVersion    string
		wantDownload     bool
	}{
		{
			name:             "missing runner downloads",
			installedVersion: "",
			targetVersion:    "2.339.1",
			wantDownload:     true,
		},
		{
			name:             "outdated preinstalled runner upgrades",
			installedVersion: "2.337.0",
			targetVersion:    "2.339.1",
			wantDownload:     true,
		},
		{
			name:             "numeric version comparison handles multi-digit minor",
			installedVersion: "2.9.0",
			targetVersion:    "2.10.0",
			wantDownload:     true,
		},
		{
			name:             "matching preinstalled runner skips download",
			installedVersion: "2.339.1",
			targetVersion:    "2.339.1",
			wantDownload:     false,
		},
		{
			name:             "newer preinstalled runner skips download",
			installedVersion: "2.340.0",
			targetVersion:    "2.339.1",
			wantDownload:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			home := t.TempDir()
			binDir := t.TempDir()
			tarball := filepath.Join(t.TempDir(), "runner.tar.gz")
			writeFakeRunnerTarball(t, tarball, tc.targetVersion)

			runnerDir := filepath.Join(home, "actions-runner")
			if tc.installedVersion != "" {
				if err := os.MkdirAll(filepath.Join(runnerDir, "bin"), 0o755); err != nil {
					t.Fatalf("mkdir runner dir: %v", err)
				}
				if err := os.WriteFile(filepath.Join(runnerDir, "bin", "stale.dll"), []byte("old"), 0o644); err != nil {
					t.Fatalf("write stale file: %v", err)
				}
				writeFakeRunnerScripts(t, runnerDir, tc.installedVersion)
			}

			curlMarker := filepath.Join(home, "curl-called")
			curlPath := filepath.Join(binDir, "curl")
			curlScript := "#!/bin/sh\nset -e\ntouch \"" + curlMarker + "\"\nout=\"\"\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = \"-o\" ]; then out=\"$2\"; shift 2; else shift; fi\ndone\ncp \"" + tarball + "\" \"$out\"\n"
			if err := os.WriteFile(curlPath, []byte(curlScript), 0o755); err != nil {
				t.Fatalf("write fake curl: %v", err)
			}

			script := startRunnerScript(tc.targetVersion, "https://example.invalid/runner.tar.gz", "test-jit-token")
			// Replace background nohup with foreground execution so the test reads /tmp/runner.log deterministically,
			// and write the runner log inside temp home instead of shared /tmp.
			runnerLog := filepath.Join(home, "runner.log")
			script = strings.ReplaceAll(script, "nohup ./run.sh", "./run.sh")
			script = strings.ReplaceAll(script, "/tmp/runner.log 2>&1 &", runnerLog+" 2>&1")

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = []string{
				"HOME=" + home,
				"PATH=" + binDir + ":/usr/bin:/bin",
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("script failed: %v\noutput:\n%s", err, out)
			}

			_, markerErr := os.Stat(curlMarker)
			downloaded := markerErr == nil
			if downloaded != tc.wantDownload {
				t.Fatalf("downloaded = %v, want %v\nscript output:\n%s", downloaded, tc.wantDownload, out)
			}

			logBytes, err := os.ReadFile(runnerLog)
			if err != nil {
				t.Fatalf("read runner log: %v", err)
			}
			wantVersion := tc.installedVersion
			if tc.wantDownload {
				wantVersion = tc.targetVersion
			}
			wantLine := "ran " + wantVersion + " --jitconfig test-jit-token"
			if !strings.Contains(string(logBytes), wantLine) {
				t.Fatalf("runner log = %q, want substring %q", string(logBytes), wantLine)
			}

			if tc.wantDownload && tc.installedVersion != "" {
				if _, err := os.Stat(filepath.Join(runnerDir, "bin", "stale.dll")); !os.IsNotExist(err) {
					t.Fatalf("stale.dll still exists after upgrade (err=%v)", err)
				}
			}
		})
	}
}

func writeFakeRunnerScripts(t *testing.T, dir, version string) {
	t.Helper()
	cfg := "#!/bin/sh\necho \"" + version + "\"\n"
	run := "#!/bin/sh\necho \"ran " + version + " $*\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config.sh"), []byte(cfg), 0o755); err != nil {
		t.Fatalf("write config.sh: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte(run), 0o755); err != nil {
		t.Fatalf("write run.sh: %v", err)
	}
}

func writeFakeRunnerTarball(t *testing.T, path, version string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create tarball: %v", err)
	}
	defer f.Close()

	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	files := map[string]string{
		"config.sh":   "#!/bin/sh\necho \"" + version + "\"\n",
		"run.sh":      "#!/bin/sh\necho \"ran " + version + " $*\"\n",
		"bin/new.dll": "new",
	}
	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o755,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("write tar content %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
}
