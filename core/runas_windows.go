//go:build windows

package core

import (
	"context"
	"errors"
	"os/exec"
)

// RunAsChdirEnv is unused on Windows (run_as_user is not supported) but is
// defined so cross-platform callers referencing core.RunAsChdirEnv compile.
const RunAsChdirEnv = "CC_RUNAS_CHDIR"

// DefaultEnvAllowlist is a stub on Windows — run_as_user is not supported.
var DefaultEnvAllowlist = []string{}

// SpawnOptions on Windows keeps the Docker field: docker exec works through
// Docker Desktop there, and DockerSpawnSpec lives in the untagged
// container_runtime.go so the type is shared across build targets.
type SpawnOptions struct {
	RunAsUser    string
	EnvAllowlist []string
	WorkDir      string
	Docker       DockerSpawnSpec
}

// IsolationMode reports Docker isolation (RunAsUser/sudo is rejected by
// config validation on Windows before reaching here).
func (o SpawnOptions) IsolationMode() bool { return o.Docker.Container != "" }

// BuildSpawnCommand on Windows ignores RunAsUser and runs docker exec for
// Docker isolation, plain spawn otherwise.
func BuildSpawnCommand(ctx context.Context, opts SpawnOptions, name string, args ...string) *exec.Cmd {
	if opts.Docker.Container != "" {
		return buildDockerExecCommand(ctx, opts, name, args...)
	}
	return exec.CommandContext(ctx, name, args...)
}

// FilterEnvForSpawn on Windows is a no-op pass-through.
func FilterEnvForSpawn(env []string, _ SpawnOptions) []string { return env }

// SudoRunner is a stub interface on Windows for API compatibility.
type SudoRunner interface {
	Run(ctx context.Context, args ...string) ([]byte, error)
}

// ExecSudoRunner is a stub on Windows.
type ExecSudoRunner struct{}

// Run always fails on Windows.
func (ExecSudoRunner) Run(ctx context.Context, args ...string) ([]byte, error) {
	return nil, errors.New("sudo is not supported on Windows")
}

// VerifyRunAsUserCheap always fails on Windows.
func VerifyRunAsUserCheap(_ context.Context, _ SudoRunner, runAsUser string) error {
	if runAsUser == "" {
		return nil
	}
	return errors.New("run_as_user is not supported on Windows")
}
