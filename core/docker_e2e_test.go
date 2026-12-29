package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// DockerE2E 对真实 docker daemon 驱动容器运行时。由 CC_DOCKER_E2E=1 守护，
// 普通 `go test ./...` 不会碰 docker：
//
//	CC_DOCKER_E2E=1 go test ./core -run TestDockerE2E -count=1 -v
func TestDockerE2E(t *testing.T) {
	if os.Getenv("CC_DOCKER_E2E") != "1" {
		t.Skip("set CC_DOCKER_E2E=1 to run the real-docker end-to-end test")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not available")
	}
	out, err := exec.Command("docker", "image", "inspect", "cc-connect-runtime:local").CombinedOutput()
	if err != nil {
		t.Skipf("runtime image cc-connect-runtime:local not built; build deploy/docker/Dockerfile first: %s", strings.TrimSpace(string(out)))
	}

	root := t.TempDir()
	rt := NewContainerRuntime(DockerConfig{
		Enabled:      true,
		Image:        "cc-connect-runtime:local",
		DataRoot:     filepath.Join(root, "docker"),
		IdleStopMins: 0, // idle-stop is covered by unit tests with a fake runner
		Memory:       "512m",
		CPUs:         "0.5",
	}, root, nil)

	scopeA, _ := ScopeFromSessionKey("e2e-bot", "feishu:chat_a:ou_alice")
	scopeB, _ := ScopeFromSessionKey("e2e-bot", "feishu:chat_a:ou_bob")

	// Prior partial runs leave deterministically-named containers behind;
	// clean them so the test is rerunnable.
	for _, scope := range []DockerScope{scopeA, scopeB} {
		name := scope.ContainerName("e2e-bot", "feishu")
		_ = exec.Command("docker", "rm", "-f", name).Run()
	}

	// Two users of the same chat → two separate containers.
	nameA, err := rt.EnsureRunning(context.Background(), scopeA)
	if err != nil {
		t.Fatalf("ensure A: %v", err)
	}
	nameB, err := rt.EnsureRunning(context.Background(), scopeB)
	if err != nil {
		t.Fatalf("ensure B: %v", err)
	}
	if nameA == nameB {
		t.Fatalf("per-user identity collapsed: %s", nameA)
	}
	for _, name := range []string{nameA, nameB} {
		running, err := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", name).CombinedOutput()
		if err != nil || strings.TrimSpace(string(running)) != "true" {
			t.Errorf("container %s not running: %v %s", name, err, running)
		}
	}

	// The agent CLI actually runs inside the container as the non-root exec user.
	verOut, err := exec.Command("docker", "exec", "-u", DefaultDockerExecUser, nameA,
		"claude", "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("claude exec inside container: %v\n%s", err, verOut)
	}
	if !strings.Contains(string(verOut), "Claude Code") {
		t.Errorf("unexpected claude version output: %s", verOut)
	}

	// Workspaces are separate: a file written in A's workspace must NOT
	// appear in B's workspace (the actual isolation guarantee).
	wsA, _, _ := scopeA.HostPaths(rt.cfg.DataRoot, "")
	if err := os.WriteFile(filepath.Join(wsA, "alice-secret.txt"), []byte("alice\n"), 0o600); err != nil {
		t.Fatalf("write A workspace: %v", err)
	}
	listB, err := exec.Command("docker", "exec", "-u", DefaultDockerExecUser, nameB,
		"sh", "-c", "ls /workspace").CombinedOutput()
	if err != nil {
		t.Fatalf("list B workspace: %v", err)
	}
	if strings.Contains(string(listB), "alice-secret.txt") {
		t.Fatalf("user B sees user A's workspace: %s", listB)
	}

	// HOME is per-user: ~/.claude lives under the mounted home.
	homeA, _, _ := scopeA.HostPaths(rt.cfg.DataRoot, "")
	if err := os.MkdirAll(filepath.Join(homeA, ".claude"), 0o755); err != nil {
		t.Fatalf("mkdir A home: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeA, ".claude", "BOT.md"), []byte("# alice bot config\n"), 0o644); err != nil {
		t.Fatalf("write A home: %v", err)
	}
	seen, err := exec.Command("docker", "exec", "-u", DefaultDockerExecUser, nameA,
		"sh", "-c", "cat /home/agent/.claude/BOT.md").CombinedOutput()
	if err != nil || !strings.Contains(string(seen), "alice bot config") {
		t.Fatalf("A cannot read its own mounted home config: %v %s", err, seen)
	}

	// Idle-stop + restart: stop != delete, and data survives.
	rt.StopAll(context.Background())
	for _, name := range []string{nameA, nameB} {
		running, _ := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", name).CombinedOutput()
		if strings.TrimSpace(string(running)) != "false" {
			t.Errorf("container %s still running after StopAll", name)
		}
	}
	if _, err := rt.EnsureRunning(context.Background(), scopeA); err != nil {
		t.Fatalf("ensure after StopAll: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wsA, "alice-secret.txt")); err != nil {
		t.Fatalf("user data did not survive stop/start: %v", err)
	}

	// Containers are labeled for operator visibility.
	label, err := exec.Command("docker", "inspect", "-f", "{{index .Config.Labels \"cc-connect.scope\"}}", nameA).CombinedOutput()
	if err != nil || !strings.Contains(string(label), "feishu:chat_a:ou_alice") {
		t.Errorf("scope label missing: %v %s", err, label)
	}
}
