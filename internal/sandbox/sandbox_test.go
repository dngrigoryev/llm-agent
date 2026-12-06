package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTimeoutRemovesSandboxAndLimitsOutput(t *testing.T) {
	runner, err := NewRunner(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner.timeout = 100 * time.Millisecond
	command := `printf '%s' '--privileged'`
	var created string
	var actions []string
	runner.docker = func(ctx context.Context, stdout, stderr io.Writer, args ...string) error {
		actions = append(actions, args[1])
		switch args[1] {
		case "create":
			created = args[3]
			for _, flag := range []string{"--pull=never", "--network=none", "--read-only", "--cap-drop=ALL"} {
				if !slices.Contains(args, flag) {
					t.Errorf("missing Docker option %s", flag)
				}
			}
			if !strings.HasSuffix(args[slices.Index(args, "--mount")+1], ",readonly,bind-nonrecursive,bind-propagation=rprivate") {
				t.Error("workspace bind is not read-only and non-recursive")
			}
			if args[len(args)-1] != command {
				t.Error("shell command was not preserved as a single argument")
			}
		case "start":
			io.WriteString(stdout, strings.Repeat("x", maxOutputBytes+1))
			io.WriteString(stderr, "partial error")
			<-ctx.Done()
			return ctx.Err()
		case "rm":
			if ctx.Err() != nil || args[3] != created {
				t.Errorf("cleanup used an expired context or the wrong container: %v", args)
			}
		}
		return nil
	}

	result, err := runner.Run(context.Background(), Request{Command: command})
	if err != nil || !result.TimedOut || !result.Truncated || result.ExitCode != nil ||
		len(result.Stdout) != maxOutputBytes || result.Stderr != "partial error" {
		t.Fatalf("unexpected timeout result: timed out=%t, truncated=%t, stdout bytes=%d, stderr=%q, exit=%v, error=%v",
			result.TimedOut, result.Truncated, len(result.Stdout), result.Stderr, result.ExitCode, err)
	}
	if !slices.Equal(actions, []string{"create", "start", "rm"}) {
		t.Fatalf("unexpected Docker actions: %v", actions)
	}
}

func TestDockerSandbox(t *testing.T) {
	if os.Getenv("LAB1_TEST_DOCKER") != "1" {
		t.Skip("set LAB1_TEST_DOCKER=1 to run against Docker")
	}
	project := filepath.Join(t.TempDir(), "project, demo")
	subdir := filepath.Join(project, "docs")
	if err := os.MkdirAll(subdir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subdir, "sample.txt"), []byte("workspace data\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(project)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	bashResult, err := runner.Run(ctx, Request{WorkDir: "docs", Command: `
set -e
test "$(id -u)" -ne 0
test -z "${LITELLM_MASTER_KEY+x}"
test -z "${LITELLM_API_KEY+x}"
test ! -S /var/run/docker.sock
test "$(ls /sys/class/net)" = lo
if touch workspace-write-probe 2>/tmp/write-error; then exit 90; fi
grep -q 'Read-only file system' /tmp/write-error
printf 'temporary data' > /tmp/sample
cat sample.txt
printf 'stderr probe' >&2
exit 7
`})
	if err != nil || bashResult.ExitCode == nil || *bashResult.ExitCode != 7 ||
		bashResult.Stdout != "workspace data\n" || bashResult.Stderr != "stderr probe" {
		t.Fatalf("Bash result: %+v, %v", bashResult, err)
	}
	if _, err := os.Stat(filepath.Join(subdir, "workspace-write-probe")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected workspace write: %v", err)
	}

	powershell, err := runner.Run(ctx, Request{Shell: "pwsh", Command: "Write-Output $PSVersionTable.PSVersion.Major"})
	if err != nil || powershell.ExitCode == nil || *powershell.ExitCode != 0 || strings.TrimSpace(powershell.Stdout) != "7" {
		t.Fatalf("PowerShell result: %+v, %v", powershell, err)
	}

	var container string
	runner.timeout = 3 * time.Second
	runner.docker = func(ctx context.Context, stdout, stderr io.Writer, args ...string) error {
		if args[1] == "create" {
			container = args[3]
		}
		return runDocker(ctx, stdout, stderr, args...)
	}
	hung, err := runner.Run(ctx, Request{Command: "echo started; exec sleep 60"})
	if err != nil || !hung.TimedOut || hung.Stdout != "started\n" || container == "" {
		t.Fatalf("timeout result: %+v, %v", hung, err)
	}
	output, err := exec.Command("docker", "container", "ls", "--all", "--filter",
		fmt.Sprintf("name=^/%s$", container), "--format", "{{.Names}}").CombinedOutput()
	if err != nil || len(output) != 0 {
		t.Fatalf("container remained after timeout: %s, %v", output, err)
	}
}
