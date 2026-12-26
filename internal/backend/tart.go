package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/boring-design/elastic-fruit-runner/internal/binpath"
	"github.com/boring-design/elastic-fruit-runner/internal/tart"
)

type tartInfo struct {
	CPU    int   `json:"CPU"`
	Memory int64 `json:"Memory"`
	Disk   int64 `json:"Disk"`
}

// isRemoteImage returns true if the image looks like a registry reference
// (e.g. "ghcr.io/cirruslabs/macos-tahoe-xcode:26.3") rather than a local
// VM name (e.g. "gha-runner-sequoia-xcode-16").
func isRemoteImage(image string) bool {
	return strings.Contains(image, "/")
}

var tartTracer = otel.Tracer("github.com/boring-design/elastic-fruit-runner/internal/backend/tart")

// A job waits this long for a free VM slot before it fails. It stays
// well under the cloud's 10 minute runner start timeout
// (runnerStartTimeout in elastic-fruit-cloud), leaving time to boot the
// VM and download the runner after a slot frees up.
var (
	capacityMaxWait        = 6 * time.Minute
	capacityInitialBackoff = 15 * time.Second
	capacityMaxBackoff     = time.Minute
)

const (
	runnerDownloadURL = "https://github.com/actions/runner/releases/download/v%s/actions-runner-osx-arm64-%s.tar.gz"
)

// TartBackend runs each job inside an ephemeral Tart VM.
type TartBackend struct {
	tart    *tart.Manager
	vmImage string
	logger  *slog.Logger
}

func NewTartBackend(vmImage string) *TartBackend {
	return &TartBackend{
		tart:    tart.NewManager(),
		vmImage: vmImage,
		logger:  slog.Default().With("image", vmImage),
	}
}

// Run sets up a Tart VM and starts the GitHub Actions runner inside it.
// It pulls the image if needed, clones, starts the VM, waits for IP,
// downloads the runner binary, and launches it with the JIT config.
func (b *TartBackend) Run(ctx context.Context, name, jitConfig string) error {
	ctx, span := tartTracer.Start(ctx, "backend.tart.run",
		trace.WithAttributes(attribute.String("vm.name", name)),
	)
	defer span.End()

	exists, err := b.tart.ImageExists(ctx, b.vmImage)
	if err != nil {
		b.logger.Warn("failed to check image existence, proceeding with clone", "err", err)
	}
	if !exists && isRemoteImage(b.vmImage) {
		b.logger.Info("VM image not found locally, pulling", "image", b.vmImage)
		if pullErr := b.tart.Pull(ctx, b.vmImage); pullErr != nil {
			pullErr = fmt.Errorf("pull VM image: %w", pullErr)
			span.RecordError(pullErr)
			span.SetStatus(codes.Error, pullErr.Error())
			return pullErr
		}
	}

	if err := b.tart.Clone(ctx, b.vmImage, name); err != nil {
		err = fmt.Errorf("clone VM: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	if err := b.startVM(ctx, name); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}

	version, err := ResolveRunnerVersion(ctx)
	if err != nil {
		err = fmt.Errorf("resolve runner version: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	span.SetAttributes(attribute.String("runner.version", version))

	url := fmt.Sprintf(runnerDownloadURL, version, version)

	if err := b.installAndLaunchRunner(ctx, name, version, url, jitConfig); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	return nil
}

const runnerUpgradeNeededMarker = "EFR_RUNNER_UPGRADE_NEEDED"

// installAndLaunchRunner ensures actions/runner inside the VM is at least
// version (streaming the host-cached tarball over local SSH when an upgrade is
// needed) and starts run.sh in the background with jitConfig.
func (b *TartBackend) installAndLaunchRunner(ctx context.Context, name, version, url, jitConfig string) error {
	checkOut, err := b.tart.ExecWithInput(ctx, name, strings.NewReader(checkRunnerScript(version)), "bash", "-s")
	if err != nil {
		return fmt.Errorf("check actions/runner in VM %s: %w", name, err)
	}

	if strings.Contains(checkOut, runnerUpgradeNeededMarker) {
		tarballPath, err := ensureRunnerTarball(ctx, version, url)
		if err != nil {
			return fmt.Errorf("prepare cached actions/runner %s for VM %s: %w", version, name, err)
		}
		if err := b.streamRunnerTarball(ctx, name, version, tarballPath); err != nil {
			return err
		}
	}

	if _, err := b.tart.ExecWithInput(ctx, name, strings.NewReader(launchRunnerScript(jitConfig)), "bash", "-s"); err != nil {
		return fmt.Errorf("start runner in VM %s: %w", name, err)
	}
	return nil
}

func (b *TartBackend) streamRunnerTarball(ctx context.Context, name, version, tarballPath string) error {
	f, err := os.Open(tarballPath)
	if err != nil {
		return fmt.Errorf("open cached actions/runner %s tarball %s for VM %s: %w", version, tarballPath, name, err)
	}
	defer f.Close()

	b.logger.Info("streaming cached actions/runner tarball into VM", "vm", name, "version", version)
	if _, err := b.tart.ExecWithInput(ctx, name, f, "tar", "xzf", "-", "-C", `"$HOME/actions-runner"`); err != nil {
		return fmt.Errorf("extract actions/runner %s in VM %s: %w", version, name, err)
	}
	return nil
}

// checkRunnerScript checks whether actions/runner is present and at least
// version. When an upgrade is required it removes stale bin/ and externals/
// directories and prints runnerUpgradeNeededMarker so the host streams the
// cached tarball over SSH.
func checkRunnerScript(version string) string {
	return fmt.Sprintf(`set -euo pipefail
mkdir -p "$HOME/actions-runner"
cd "$HOME/actions-runner"

installed=""
if [ -x ./config.sh ]; then
  installed=$(./config.sh --version 2>/dev/null | tr -d '[:space:]' || true)
fi

need_upgrade=0
if [ ! -f ./run.sh ] || ! printf '%%s\n' "$installed" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$'; then
  need_upgrade=1
elif awk -v a="$installed" -v b="%s" 'BEGIN {
  na = split(a, pa, "."); nb = split(b, pb, ".");
  n = (na > nb ? na : nb);
  for (i = 1; i <= n; i++) {
    va = (i <= na ? pa[i] + 0 : 0);
    vb = (i <= nb ? pb[i] + 0 : 0);
    if (va < vb) exit 0;
    if (va > vb) exit 1;
  }
  exit 1;
}'; then
  need_upgrade=1
fi

if [ "$need_upgrade" -eq 1 ]; then
  rm -rf "$HOME/actions-runner/bin" "$HOME/actions-runner/externals"
  echo "%s ${installed:-none}"
else
  echo "EFR_RUNNER_UP_TO_DATE ${installed}"
fi
`, version, runnerUpgradeNeededMarker)
}

// launchRunnerScript starts the GitHub Actions runner in the background with
// jitConfig, detaching stdin/stdout/stderr so the SSH session exits promptly.
func launchRunnerScript(jitConfig string) string {
	return fmt.Sprintf(`set -euo pipefail
cd "$HOME/actions-runner"
nohup ./run.sh --jitconfig %s < /dev/null > /tmp/runner.log 2>&1 &
`, shellSingleQuote(jitConfig))
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// startVM boots a cloned VM and waits until it accepts SSH logins. When the host already
// runs as many VMs as macOS allows, it waits for a slot to free up and
// boots the same clone again, instead of failing the job.
func (b *TartBackend) startVM(ctx context.Context, name string) error {
	deadline := time.Now().Add(capacityMaxWait)
	backoff := capacityInitialBackoff
	for {
		if err := b.tart.Start(ctx, name); err != nil {
			return fmt.Errorf("start VM: %w", err)
		}
		_, err := b.tart.WaitReady(ctx, name)
		if err == nil {
			return nil
		}
		if !errors.Is(err, tart.ErrNoCapacity) {
			return fmt.Errorf("VM not ready: %w", err)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("wait for Tart capacity for VM %s after %s: %w", name, capacityMaxWait, err)
		}
		wait := min(backoff, remaining)
		b.logger.Info("Tart capacity is full, waiting to start VM again", "vm", name, "retry_in", wait)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return fmt.Errorf("wait for Tart capacity for VM %s: %w", name, ctx.Err())
		}
		if time.Until(deadline) <= 0 {
			return fmt.Errorf("wait for Tart capacity for VM %s after %s: %w", name, capacityMaxWait, err)
		}
		backoff = min(backoff*2, capacityMaxBackoff)
	}
}

func (b *TartBackend) Cleanup(ctx context.Context, name string) {
	ctx, span := tartTracer.Start(ctx, "backend.tart.cleanup",
		trace.WithAttributes(attribute.String("vm.name", name)),
	)
	defer span.End()

	if err := b.tart.Stop(ctx, name); err != nil {
		b.logger.Warn("stop VM", "vm", name, "err", err)
		span.RecordError(err)
	}
	if err := b.tart.Delete(ctx, name); err != nil {
		b.logger.Warn("delete VM", "vm", name, "err", err)
		span.RecordError(err)
	}
}

func (b *TartBackend) CleanupAll(ctx context.Context, prefix string) {
	_, span := tartTracer.Start(ctx, "backend.tart.cleanup_all",
		trace.WithAttributes(attribute.String("prefix", prefix)),
	)
	defer span.End()

	vms, err := b.tart.List(ctx)
	if err != nil {
		b.logger.Warn("list VMs for cleanup", "prefix", prefix, "err", err)
		return
	}

	for _, name := range vms {
		if strings.HasPrefix(name, prefix+"-") {
			b.logger.Info("removing orphaned VM", "vm", name)
			b.Cleanup(ctx, name)
		}
	}
}

func (b *TartBackend) ReadLogs(ctx context.Context, name string) (string, error) {
	out, err := b.tart.ExecOutput(ctx, name, "tail", "-n", "5000", "/tmp/runner.log")
	if err != nil {
		return "", fmt.Errorf("read Tart runner log for %s: %w", name, err)
	}
	return out, nil
}

func (b *TartBackend) ReadResource(ctx context.Context, name string) (ResourceSample, error) {
	cmd := exec.CommandContext(ctx, binpath.Lookup("tart"), "get", name, "--format", "json")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ResourceSample{}, fmt.Errorf("read Tart allocation for %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	var info tartInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return ResourceSample{}, fmt.Errorf("parse Tart allocation for %s: %w", name, err)
	}
	return ResourceSample{
		RecordedAt:           time.Now(),
		Source:               "tart",
		Accuracy:             "estimate",
		MemoryAvailableBytes: info.Memory * 1024 * 1024,
		DiskAvailableBytes:   info.Disk * 1000 * 1000 * 1000,
	}, nil
}
