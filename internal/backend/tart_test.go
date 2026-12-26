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

func TestCheckAndLaunchRunnerScripts(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name             string
		installedVersion string // empty means no preinstalled runner
		targetVersion    string
		wantUpgrade      bool
	}{
		{
			name:             "missing runner upgrades",
			installedVersion: "",
			targetVersion:    "2.339.1",
			wantUpgrade:      true,
		},
		{
			name:             "outdated preinstalled runner upgrades",
			installedVersion: "2.337.0",
			targetVersion:    "2.339.1",
			wantUpgrade:      true,
		},
		{
			name:             "numeric version comparison handles multi-digit minor",
			installedVersion: "2.9.0",
			targetVersion:    "2.10.0",
			wantUpgrade:      true,
		},
		{
			name:             "matching preinstalled runner skips upgrade",
			installedVersion: "2.339.1",
			targetVersion:    "2.339.1",
			wantUpgrade:      false,
		},
		{
			name:             "newer preinstalled runner skips upgrade",
			installedVersion: "2.340.0",
			targetVersion:    "2.339.1",
			wantUpgrade:      false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			home := t.TempDir()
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

			// Step 1: checkRunnerScript passed via bash -s stdin.
			checkCmd := exec.CommandContext(t.Context(), "bash", "-s")
			checkCmd.Stdin = strings.NewReader(checkRunnerScript(tc.targetVersion))
			checkCmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
			checkOut, err := checkCmd.CombinedOutput()
			if err != nil {
				t.Fatalf("checkRunnerScript failed: %v\noutput:\n%s", err, checkOut)
			}

			gotUpgrade := strings.Contains(string(checkOut), runnerUpgradeNeededMarker)
			if gotUpgrade != tc.wantUpgrade {
				t.Fatalf("upgradeNeeded = %v, want %v\noutput:\n%s", gotUpgrade, tc.wantUpgrade, checkOut)
			}

			// Step 2: when upgrade is needed, stream tarball into tar xzf - -C "$HOME/actions-runner".
			if gotUpgrade {
				if tc.installedVersion != "" {
					if _, err := os.Stat(filepath.Join(runnerDir, "bin", "stale.dll")); !os.IsNotExist(err) {
						t.Fatalf("stale.dll still exists before extract (err=%v)", err)
					}
				}
				f, err := os.Open(tarball)
				if err != nil {
					t.Fatalf("open tarball: %v", err)
				}
				extractCmd := exec.CommandContext(t.Context(), "tar", "xzf", "-", "-C", runnerDir)
				extractCmd.Stdin = f
				extractOut, err := extractCmd.CombinedOutput()
				_ = f.Close()
				if err != nil {
					t.Fatalf("tar extract failed: %v\noutput:\n%s", err, extractOut)
				}
			}

			// Step 3: launchRunnerScript passed via bash -s stdin.
			runnerLog := filepath.Join(home, "runner.log")
			launch := launchRunnerScript("test-jit-token")
			launch = strings.ReplaceAll(launch, "nohup ./run.sh", "./run.sh")
			launch = strings.ReplaceAll(launch, "< /dev/null > /tmp/runner.log 2>&1 &", "< /dev/null > "+runnerLog+" 2>&1")

			launchCmd := exec.CommandContext(t.Context(), "bash", "-s")
			launchCmd.Stdin = strings.NewReader(launch)
			launchCmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
			if out, err := launchCmd.CombinedOutput(); err != nil {
				t.Fatalf("launchRunnerScript failed: %v\noutput:\n%s", err, out)
			}

			logBytes, err := os.ReadFile(runnerLog)
			if err != nil {
				t.Fatalf("read runner log: %v", err)
			}
			wantVersion := tc.installedVersion
			if tc.wantUpgrade {
				wantVersion = tc.targetVersion
			}
			wantLine := "ran " + wantVersion + " --jitconfig test-jit-token"
			if !strings.Contains(string(logBytes), wantLine) {
				t.Fatalf("runner log = %q, want substring %q", string(logBytes), wantLine)
			}
		})
	}
}

func TestShellSingleQuote(t *testing.T) {
	t.Parallel()
	if got := shellSingleQuote("abc'def"); got != `'abc'\''def'` {
		t.Fatalf("shellSingleQuote() = %q, want %q", got, `'abc'\''def'`)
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
