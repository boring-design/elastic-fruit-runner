package tart

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/boring-design/elastic-fruit-runner/internal/binpath"
)

func TestWaitReadyUsesSSHTransport(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	writeFakeSSH(t, dir, `
printf '%s\n' "$@" > "`+argsFile+`"
[ "$SSH_ASKPASS_REQUIRE" = "force" ] && [ "$("$SSH_ASKPASS")" = "admin" ]
`)
	writeFakeTart(t, dir, "echo 192.168.64.3\n")
	resetBinpath(t, dir)

	m := NewManager()
	if _, err := m.WaitReady(context.Background(), "vm-1"); err != nil {
		t.Fatalf("WaitReady() error = %v", err)
	}

	argsBytes, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read ssh args: %v", err)
	}
	args := string(argsBytes)
	for _, want := range []string{
		"PubkeyAuthentication=no\n",
		"PreferredAuthentications=password,keyboard-interactive\n",
		"ConnectTimeout=5\n",
		"ConnectionAttempts=1\n",
		"admin@192.168.64.3\n",
		"true\n",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("ssh args missing %q:\n%s", want, args)
		}
	}
}

func TestWaitReadyReportsLastReadinessError(t *testing.T) {
	dir := t.TempDir()
	writeFakeSSH(t, dir, `
echo "connect: no route to host" >&2
exit 255
`)
	writeFakeTart(t, dir, "echo 192.168.64.3\n")
	resetBinpath(t, dir)
	// The attempt timeout must leave time to start the fake sshpass on a slow runner,
	// or the attempt is killed before it prints its error.
	restore := setSSHReadyTimings(15*time.Millisecond, time.Millisecond, time.Millisecond, 5*time.Second)
	t.Cleanup(restore)

	m := NewManager()
	_, err := m.WaitReady(context.Background(), "vm-1")
	if err == nil {
		t.Fatal("WaitReady() error = nil, want failure")
	}
	for _, want := range []string{
		"SSH not reachable on vm-1 (192.168.64.3:22)",
		"last error",
		"connect: no route to host",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("WaitReady() error missing %q:\n%v", want, err)
		}
	}
}

func TestWaitReadyReportsNoCapacityWhenIPIsFromEarlierVM(t *testing.T) {
	dir := t.TempDir()
	writeFakeTart(t, dir, `
if [ "$1" = "run" ]; then
  /bin/sleep 0.2
  echo "The number of VMs exceeds the system limit" >&2
  exit 1
fi
echo 192.168.64.4
`)
	writeFakeSSH(t, dir, "exit 255\n")
	resetBinpath(t, dir)
	t.Cleanup(setSSHReadyTimings(10*time.Second, 10*time.Millisecond, 50*time.Millisecond, 5*time.Second))

	m := NewManager()
	if err := m.Start(context.Background(), "vm-1"); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if _, err := m.WaitReady(context.Background(), "vm-1"); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("WaitReady() error = %v, want ErrNoCapacity", err)
	}
}

func TestWaitReadyUsesNewAddressWhenItChanges(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "asked")
	writeFakeTart(t, dir, `
if [ -f "`+marker+`" ]; then echo 192.168.64.8; else : > "`+marker+`"; echo 192.168.64.3; fi
`)
	writeFakeSSH(t, dir, `
case "$*" in *admin@192.168.64.8*) exit 0 ;; esac
exit 255
`)
	resetBinpath(t, dir)
	t.Cleanup(setSSHReadyTimings(10*time.Second, 10*time.Millisecond, 50*time.Millisecond, 5*time.Second))

	ip, err := NewManager().WaitReady(context.Background(), "vm-1")
	if err != nil {
		t.Fatalf("WaitReady() error = %v", err)
	}
	if ip != "192.168.64.8" {
		t.Fatalf("WaitReady() = %q, want 192.168.64.8", ip)
	}
}

func TestImageExistsIncludesPulledOCIImages(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "tart.args")
	writeFakeTart(t, dir, `
printf '%s\n' "$@" > "`+argsFile+`"
if [ "$1" = "list" ] && [ "$2" = "--quiet" ]; then
  printf '%s\n' "ghcr.io/cirruslabs/macos-tahoe-xcode:latest"
  printf '%s\n' "local-template"
  exit 0
fi
exit 64
`)
	resetBinpath(t, dir)

	m := NewManager()
	exists, err := m.ImageExists(context.Background(), "ghcr.io/cirruslabs/macos-tahoe-xcode:latest")
	if err != nil {
		t.Fatalf("ImageExists() error = %v", err)
	}
	if !exists {
		t.Fatal("ImageExists() = false, want true for pulled OCI image")
	}

	argsBytes, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read tart args: %v", err)
	}
	args := string(argsBytes)
	if strings.Contains(args, "--source") {
		t.Fatalf("ImageExists() should not restrict tart list source:\n%s", args)
	}
}

func TestExecWithInputStreamsStdinToSSH(t *testing.T) {
	dir := t.TempDir()
	writeFakeSSH(t, dir, `
while IFS= read -r line; do
  printf '%s\n' "$line"
done
`)
	writeFakeTart(t, dir, "echo 192.168.64.3\n")
	resetBinpath(t, dir)

	m := NewManager()
	got, err := m.ExecWithInput(context.Background(), "vm-1", strings.NewReader("hello-from-stdin\n"), "bash", "-s")
	if err != nil {
		t.Fatalf("ExecWithInput() error = %v", err)
	}
	if got != "hello-from-stdin\n" {
		t.Fatalf("ExecWithInput() = %q, want %q", got, "hello-from-stdin\n")
	}
}

func TestWaitReadyTracksItsOwnProcessAfterDelete(t *testing.T) {
	dir := t.TempDir()
	writeFakeTart(t, dir, `
if [ "$1" = "run" ]; then
  /bin/sleep 0.2
  echo "The number of VMs exceeds the system limit" >&2
  exit 1
fi
if [ "$1" = "delete" ]; then
  exit 0
fi
echo 192.168.64.4
`)
	writeFakeSSH(t, dir, "exit 255\n")
	resetBinpath(t, dir)
	t.Cleanup(setSSHReadyTimings(10*time.Second, 20*time.Millisecond, 50*time.Millisecond, 2*time.Second))

	m := NewManager()
	if err := m.Start(context.Background(), "vm-1"); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := m.WaitReady(context.Background(), "vm-1")
		errCh <- err
	}()

	time.Sleep(50 * time.Millisecond)
	if err := m.Delete(context.Background(), "vm-1"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}

	if err := <-errCh; !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("WaitReady() error = %v, want ErrNoCapacity even after Delete removed map entry", err)
	}
}

func writeFakeSSH(t *testing.T, dir, body string) {
	t.Helper()
	path := filepath.Join(dir, "ssh")
	script := "#!/bin/sh\n" + body
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ssh: %v", err)
	}
}

func writeFakeTart(t *testing.T, dir, body string) {
	t.Helper()
	path := filepath.Join(dir, "tart")
	script := "#!/bin/sh\n" + body
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake tart: %v", err)
	}
}

func resetBinpath(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("PATH", dir)
	oldDirs := binpath.ResetForTesting([]string{dir})
	t.Cleanup(func() {
		binpath.ResetForTesting(oldDirs)
	})
}

func setSSHReadyTimings(maxWait, initialBackoff, maxBackoff, attemptTimeout time.Duration) func() {
	oldMaxWait := sshReadyMaxWait
	oldInitialBackoff := sshReadyInitialBackoff
	oldMaxBackoff := sshReadyMaxBackoff
	oldAttemptTimeout := sshReadyAttemptTimeout

	sshReadyMaxWait = maxWait
	sshReadyInitialBackoff = initialBackoff
	sshReadyMaxBackoff = maxBackoff
	sshReadyAttemptTimeout = attemptTimeout

	return func() {
		sshReadyMaxWait = oldMaxWait
		sshReadyInitialBackoff = oldInitialBackoff
		sshReadyMaxBackoff = oldMaxBackoff
		sshReadyAttemptTimeout = oldAttemptTimeout
	}
}
