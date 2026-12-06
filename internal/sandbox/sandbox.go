package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	image           = "mcr.microsoft.com/powershell:7.5-ubuntu-24.04"
	maxCommandBytes = 8 * 1024
	maxOutputBytes  = 16 * 1024
	runTimeout      = 20 * time.Second
	cleanupTimeout  = 5 * time.Second
	containerRoot   = "/workspace"
)

type Request struct {
	Command string `json:"command"`
	Shell   string `json:"shell,omitempty"`
	WorkDir string `json:"workdir,omitempty"`
}

type Result struct {
	ExitCode  *int   `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated,omitempty"`
	TimedOut  bool   `json:"timed_out,omitempty"`
}

type Runner struct {
	mount   string
	user    string
	timeout time.Duration
	docker  func(context.Context, io.Writer, io.Writer, ...string) error
}

func NewRunner(workspace string) (*Runner, error) {
	source, err := filepath.Abs(workspace)
	if err != nil {
		return nil, err
	}
	source, err = filepath.EvalSymlinks(source)
	if err != nil {
		return nil, err
	}
	var mount strings.Builder
	if err := csv.NewWriter(&mount).WriteAll([][]string{
		{"type=bind", "source=" + source, "target=" + containerRoot, "readonly", "bind-nonrecursive", "bind-propagation=rprivate"},
	}); err != nil {
		return nil, err
	}
	uid, gid := os.Geteuid(), os.Getegid()
	if uid <= 0 || gid < 0 {
		uid, gid = 65534, 65534
	}
	return &Runner{
		mount: strings.TrimSuffix(mount.String(), "\n"), user: fmt.Sprintf("%d:%d", uid, gid),
		timeout: runTimeout, docker: runDocker,
	}, nil
}

func (r *Runner) Run(ctx context.Context, request Request) (result Result, err error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if strings.TrimSpace(request.Command) == "" || len(request.Command) > maxCommandBytes ||
		strings.ContainsRune(request.Command, '\x00') {
		return result, fmt.Errorf("command must contain 1 to %d bytes of shell text", maxCommandBytes)
	}
	shell, flags, err := shellCommand(request.Shell)
	if err != nil {
		return result, err
	}
	if request.WorkDir == "" {
		request.WorkDir = "."
	}
	if !filepath.IsLocal(request.WorkDir) {
		return result, fmt.Errorf("workdir must be relative to the workspace")
	}
	workdir := path.Join(containerRoot, filepath.ToSlash(filepath.Clean(request.WorkDir)))
	name := "lab1-shell-" + strings.ToLower(rand.Text())
	runCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	var createOutput outputBuffer
	if err := r.docker(runCtx, &createOutput, &createOutput, r.createArgs(name, workdir, shell, flags, request.Command)...); err != nil {
		if runCtx.Err() != nil {
			return result, errors.Join(fmt.Errorf("create sandbox: %w", runCtx.Err()), r.remove(name))
		}
		return result, fmt.Errorf("create sandbox: %w: %s", err, strings.TrimSpace(createOutput.String()))
	}
	defer func() {
		err = errors.Join(err, r.remove(name))
	}()

	var stdout, stderr outputBuffer
	runErr := r.docker(runCtx, &stdout, &stderr, "container", "start", "--attach", name)
	result.Stdout, result.Stderr = stdout.String(), stderr.String()
	result.Truncated = stdout.truncated || stderr.truncated
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		result.TimedOut = true
		return result, nil
	}
	exitCode := 0
	if runErr != nil {
		var exitError *exec.ExitError
		if !errors.As(runErr, &exitError) {
			return result, fmt.Errorf("start sandbox: %w", runErr)
		}
		exitCode = exitError.ExitCode()
	}
	result.ExitCode = &exitCode
	return result, nil
}

func (r *Runner) createArgs(name, workdir, shell string, flags []string, command string) []string {
	args := []string{
		"container", "create", "--name", name,
		"--pull=never", "--platform=linux/amd64",
		"--network=none", "--read-only",
		"--cap-drop=ALL", "--security-opt=no-new-privileges=true",
		"--cpus=1", "--memory=256m", "--memory-swap=256m", "--pids-limit=64",
		"--log-driver=none",
		"--user", r.user,
		"--env", "HOME=/tmp", "--env", "POWERSHELL_TELEMETRY_OPTOUT=1",
		"--mount", r.mount,
		"--tmpfs", "/tmp:rw,nosuid,nodev,size=64m,mode=1777",
		"--workdir", workdir, "--entrypoint", shell,
		image,
	}
	args = append(args, flags...)
	return append(args, command)
}

func (r *Runner) remove(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	var output outputBuffer
	if err := r.docker(ctx, &output, &output, "container", "rm", "--force", name); err != nil {
		if strings.Contains(output.String(), "No such container: "+name) {
			return nil
		}
		return fmt.Errorf("remove sandbox %s: %w: %s", name, err, strings.TrimSpace(output.String()))
	}
	return nil
}

func shellCommand(shell string) (string, []string, error) {
	switch shell {
	case "", "bash":
		return "/bin/bash", []string{"--noprofile", "--norc", "-c"}, nil
	case "pwsh":
		return "/usr/bin/pwsh", []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command"}, nil
	default:
		return "", nil, fmt.Errorf("unsupported shell %q: use bash or pwsh", shell)
	}
}

func runDocker(ctx context.Context, stdout, stderr io.Writer, args ...string) error {
	command := exec.CommandContext(ctx, "docker", args...)
	command.WaitDelay = time.Second
	command.Stdout, command.Stderr = stdout, stderr
	command.Env = slices.DeleteFunc(command.Environ(), func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		return strings.EqualFold(name, "LITELLM_MASTER_KEY") || strings.EqualFold(name, "LITELLM_API_KEY") ||
			strings.EqualFold(name, "TELEGRAM_BOT_TOKEN")
	})
	return command.Run()
}

type outputBuffer struct {
	buffer    bytes.Buffer
	truncated bool
}

func (b *outputBuffer) Write(value []byte) (int, error) {
	size := min(len(value), maxOutputBytes-b.buffer.Len())
	b.buffer.Write(value[:size])
	b.truncated = b.truncated || size < len(value)
	return len(value), nil
}

func (b *outputBuffer) String() string {
	return b.buffer.String()
}
