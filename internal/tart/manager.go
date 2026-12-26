package tart

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/boring-design/elastic-fruit-runner/internal/binpath"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("github.com/boring-design/elastic-fruit-runner/internal/tart")

const ipAddressWaitSeconds = "180"

// Login of the Cirrus Labs macOS base images.
const (
	vmUser     = "admin"
	vmPassword = "admin"
)

// capacityMessage is what `tart run` prints when the host already runs
// as many macOS VMs as the system allows.
const capacityMessage = "The number of VMs exceeds the system limit"

// ErrNoCapacity reports that a VM exited because the host had no free VM slot.
var ErrNoCapacity = errors.New("tart VM limit reached")

var (
	sshReadyMaxWait        = 120 * time.Second
	sshReadyInitialBackoff = 1 * time.Second
	sshReadyMaxBackoff     = 16 * time.Second
	sshReadyAttemptTimeout = 5 * time.Second
)

// Manager wraps the tart CLI for VM lifecycle operations.
// All operations call `tart` which must be installed on the host.
type Manager struct {
	mu        sync.Mutex
	processes map[string]*vmProcess
}

type vmProcess struct {
	done   chan struct{}
	stderr bytes.Buffer
	err    error
}

func NewManager() *Manager {
	return &Manager{}
}

// List returns the names of all local VMs.
func (m *Manager) List(ctx context.Context) ([]string, error) {
	cmd := exec.CommandContext(ctx, binpath.Lookup("tart"), "list", "--source", "local", "--quiet")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("tart list: %w", err)
	}
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			names = append(names, line)
		}
	}
	return names, nil
}

// Pull fetches a remote VM image (e.g. from a registry like ghcr.io).
func (m *Manager) Pull(ctx context.Context, image string) error {
	ctx, span := tracer.Start(ctx, "tart.pull",
		trace.WithAttributes(attribute.String("vm.image", image)),
	)
	defer span.End()

	slog.Info("pulling VM image", "image", image)
	if err := m.run(ctx, "pull", image); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	return nil
}

// ImageExists checks whether a VM image is available locally or as a pulled OCI
// image. Tart reports pulled registry images with source OCI, so restricting the
// query to source=local would make every remote image look missing.
func (m *Manager) ImageExists(ctx context.Context, image string) (bool, error) {
	ctx, span := tracer.Start(ctx, "tart.image_exists",
		trace.WithAttributes(attribute.String("vm.image", image)),
	)
	defer span.End()

	cmd := exec.CommandContext(ctx, binpath.Lookup("tart"), "list", "--quiet")
	out, err := cmd.Output()
	if err != nil {
		span.RecordError(err)
		return false, fmt.Errorf("tart list: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) == image {
			return true, nil
		}
	}
	return false, nil
}

// Clone creates a new VM by cloning an existing image.
func (m *Manager) Clone(ctx context.Context, image, name string) error {
	ctx, span := tracer.Start(ctx, "tart.clone",
		trace.WithAttributes(
			attribute.String("vm.image", image),
			attribute.String("vm.name", name),
		),
	)
	defer span.End()

	slog.Info("cloning VM", "image", image, "name", name)
	if err := m.run(ctx, "clone", image, name); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	return nil
}

// Start launches a VM in the background (no graphics).
// Returns after the VM process has started; the VM runs asynchronously.
func (m *Manager) Start(ctx context.Context, name string) error {
	ctx, span := tracer.Start(ctx, "tart.start",
		trace.WithAttributes(attribute.String("vm.name", name)),
	)
	defer span.End()

	slog.Info("starting VM", "name", name)
	cmd := exec.CommandContext(ctx, binpath.Lookup("tart"), "run", name, "--no-graphics")
	cmd.Stdout = os.Stdout
	process := &vmProcess{done: make(chan struct{})}
	cmd.Stderr = io.MultiWriter(os.Stderr, &process.stderr)
	if err := cmd.Start(); err != nil {
		err = fmt.Errorf("start VM %s: %w", name, err)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	m.mu.Lock()
	if m.processes == nil {
		m.processes = make(map[string]*vmProcess)
	}
	m.processes[name] = process
	m.mu.Unlock()
	go func() {
		process.err = cmd.Wait()
		close(process.done)
	}()
	return nil
}

// IPAddress waits for the VM to get a DHCP address and returns it.
func (m *Manager) IPAddress(ctx context.Context, name string) (string, error) {
	return m.ipAddress(ctx, name, m.processFor(name))
}

func (m *Manager) ipAddress(ctx context.Context, name string, process *vmProcess) (string, error) {
	ctx, span := tracer.Start(ctx, "tart.ip_address",
		trace.WithAttributes(attribute.String("vm.name", name)),
	)
	defer span.End()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if process != nil {
		go func() {
			select {
			case <-process.done:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	slog.Debug("waiting for VM IP", "name", name)
	cmd := exec.CommandContext(ctx, binpath.Lookup("tart"), "ip", name, "--wait", ipAddressWaitSeconds)
	out, err := cmd.CombinedOutput()
	if exitErr := m.exitError(name, process); exitErr != nil {
		return "", exitErr
	}
	if err != nil {
		err = fmt.Errorf("tart ip %s: %w\n%s", name, err, out)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return "", err
	}
	ip := strings.TrimSpace(string(out))
	span.SetAttributes(attribute.String("vm.ip", ip))
	return ip, nil
}

func (m *Manager) processFor(name string) *vmProcess {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.processes[name]
}

// exitError returns an error when process has ended, and nil while it runs.
// It wraps ErrNoCapacity when the host had no free VM slot.
func (m *Manager) exitError(name string, process *vmProcess) error {
	if process == nil {
		return nil
	}
	select {
	case <-process.done:
	default:
		return nil
	}
	stderr := process.stderr.String()
	if strings.Contains(stderr, capacityMessage) {
		return fmt.Errorf("VM %s exited before it was ready: %w: %w\n%s", name, ErrNoCapacity, process.err, stderr)
	}
	return fmt.Errorf("VM %s exited before it was ready: %w\n%s", name, process.err, stderr)
}

// Exec runs a command inside the VM via SSH (using `tart ip` to discover the address).
// The default Cirrus Labs macos base images use admin:admin credentials.
// It waits for SSH to become reachable with exponential backoff before executing.
func (m *Manager) Exec(ctx context.Context, name string, args ...string) error {
	_, err := m.ExecOutput(ctx, name, args...)
	return err
}

// ExecOutput runs a command inside the VM and returns its output.
func (m *Manager) ExecOutput(ctx context.Context, name string, args ...string) (string, error) {
	return m.ExecWithInput(ctx, name, nil, args...)
}

// ExecWithInput runs a command inside the VM with stdin streamed over SSH
// and returns its combined output.
func (m *Manager) ExecWithInput(ctx context.Context, name string, stdin io.Reader, args ...string) (string, error) {
	ctx, span := tracer.Start(ctx, "tart.ssh_exec",
		trace.WithAttributes(attribute.String("vm.name", name)),
	)
	defer span.End()

	ip, err := m.WaitReady(ctx, name)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return "", err
	}

	slog.Debug("ssh exec in VM", "name", name, "ip", ip)
	output, err := m.runSSH(ctx, ip, stdin, args...)
	if err != nil {
		err = fmt.Errorf("ssh exec %s (%s): %w\n%s", name, ip, err, output)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return "", err
	}
	return output, nil
}

// WaitReady waits until the VM accepts SSH logins and returns its IP address.
// It logs in with the same SSH command as Exec instead of only probing TCP
// port 22: on macOS launchd services, raw Go TCP dials can fail against Tart
// bridge addresses even when ssh can connect successfully.
// Tart can return the address of an earlier VM, so it reads the address again
// after every failed attempt and checks that this VM still runs.
func (m *Manager) WaitReady(ctx context.Context, name string) (string, error) {
	process := m.processFor(name)
	ip, err := m.ipAddress(ctx, name, process)
	if err != nil {
		return "", err
	}
	// The time to get the first address does not count as SSH wait time.
	deadline := time.Now().Add(sshReadyMaxWait)
	backoff := sshReadyInitialBackoff

	for {
		probeErr := m.probeSSH(ctx, name, ip)
		if exitErr := m.exitError(name, process); exitErr != nil {
			return "", exitErr
		}
		if probeErr == nil {
			return ip, nil
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return "", fmt.Errorf("SSH not reachable on %s (%s:22) after %s: last error: %w", name, ip, sshReadyMaxWait, probeErr)
		}

		wait := min(backoff, remaining)
		slog.Info("waiting for SSH", "name", name, "ip", ip, "retry_in", wait, "err", probeErr)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return "", ctx.Err()
		}
		backoff = min(backoff*2, sshReadyMaxBackoff)

		// A failed lookup keeps the last address, the next attempt tries again.
		lookupCtx, cancel := context.WithTimeout(ctx, sshReadyAttemptTimeout)
		newIP, err := m.ipAddress(lookupCtx, name, process)
		cancel()
		if err != nil {
			if exitErr := m.exitError(name, process); exitErr != nil {
				return "", exitErr
			}
			slog.Warn("could not read the VM address again, using the last one", "name", name, "ip", ip, "err", err)
			continue
		}
		ip = newIP
	}
}

func (m *Manager) probeSSH(ctx context.Context, name, ip string) error {
	attemptCtx, cancel := context.WithTimeout(ctx, sshReadyAttemptTimeout)
	defer cancel()

	output, err := m.runSSH(attemptCtx, ip, nil, "true")
	if err != nil {
		output = strings.TrimSpace(output)
		if output != "" {
			return fmt.Errorf("ssh readiness probe %s (%s): %w: %s", name, ip, err, output)
		}
		return fmt.Errorf("ssh readiness probe %s (%s): %w", name, ip, err)
	}
	return nil
}

// Stop halts a running VM.
func (m *Manager) Stop(ctx context.Context, name string) error {
	ctx, span := tracer.Start(ctx, "tart.stop",
		trace.WithAttributes(attribute.String("vm.name", name)),
	)
	defer span.End()

	slog.Info("stopping VM", "name", name)
	if err := m.run(ctx, "stop", name); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	return nil
}

// Delete removes a stopped VM and its disk image.
func (m *Manager) Delete(ctx context.Context, name string) error {
	ctx, span := tracer.Start(ctx, "tart.delete",
		trace.WithAttributes(attribute.String("vm.name", name)),
	)
	defer span.End()

	slog.Info("deleting VM", "name", name)
	if err := m.run(ctx, "delete", name); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	m.mu.Lock()
	delete(m.processes, name)
	m.mu.Unlock()
	return nil
}

// runSSH runs a command in the VM and returns stdout and stderr together.
// ssh gets the password from a small script (SSH_ASKPASS) and not from a
// terminal. Tools that fake a terminal, like sshpass, sometimes fail on macOS,
// and then ssh sends an empty password.
func (m *Manager) runSSH(ctx context.Context, ip string, stdin io.Reader, args ...string) (string, error) {
	dir, err := os.MkdirTemp("", "efr-ssh-")
	if err != nil {
		return "", fmt.Errorf("create folder for the ssh password script of VM %s: %w", ip, err)
	}
	defer func() {
		_ = os.RemoveAll(dir)
	}()
	passwordScript := filepath.Join(dir, "password.sh")
	if err := os.WriteFile(passwordScript, []byte("#!/bin/sh\necho "+vmPassword+"\n"), 0o700); err != nil {
		return "", fmt.Errorf("write ssh password script %s for VM %s: %w", passwordScript, ip, err)
	}

	var buf bytes.Buffer
	cmd := exec.CommandContext(ctx, binpath.Lookup("ssh"), m.buildSSHArgs(ip, args...)...)
	cmd.Env = append(os.Environ(), "SSH_ASKPASS="+passwordScript, "SSH_ASKPASS_REQUIRE=force")
	if stdin != nil {
		cmd.Stdin = stdin
	}
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err = cmd.Run()
	return buf.String(), err
}

// buildSSHArgs constructs the ssh arguments for executing a command in the VM.
func (m *Manager) buildSSHArgs(ip string, args ...string) []string {
	sshArgs := []string{
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR",
		"-o", "PubkeyAuthentication=no",
		"-o", "PreferredAuthentications=password,keyboard-interactive",
		"-o", "ConnectTimeout=5",
		"-o", "ConnectionAttempts=1",
		vmUser + "@" + ip,
	}
	return append(sshArgs, args...)
}

func (m *Manager) run(ctx context.Context, args ...string) error {
	var buf bytes.Buffer
	cmd := exec.CommandContext(ctx, binpath.Lookup("tart"), args...)
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("tart %v: %w\n%s", args, err, buf.Bytes())
	}
	return nil
}
