package core

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestBuildSpawnCommandDockerShape(t *testing.T) {
	ctx := context.Background()
	opts := SpawnOptions{
		Docker: DockerSpawnSpec{
			Container: "cc-proj-plat-1234",
			ExecUser:  DefaultDockerExecUser,
			WorkDir:  "/workspace",
			EnvAllowlist: []string{
				"CC_PROJECT", "CC_SESSION_KEY", "PATH",
			},
		},
		WorkDir: "/workspace",
	}
	cmd := BuildSpawnCommand(ctx, opts, "claude", "--output-format", "stream-json")
	want := []string{
		"docker", "exec",
		"-u", DefaultDockerExecUser,
		"-i",
		"-w", "/workspace",
		"cc-proj-plat-1234",
		"claude", "--output-format", "stream-json",
	}
	if len(cmd.Args) != len(want) {
		t.Fatalf("argv length = %d, want %d: %v", len(cmd.Args), len(want), cmd.Args)
	}
	for i := range want {
		if cmd.Args[i] != want[i] {
			t.Fatalf("argv[%d] = %q, want %q (full: %v)", i, cmd.Args[i], want[i], cmd.Args)
		}
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Logf("docker CLI not installed; argv-only checks still valid")
	}
}

func TestDockerExecEnvAllowlistScoped(t *testing.T) {
	// docker 模式附加项不得泄漏进 sudo 模式 allowlist（mergedAllowlist
	// 守护）——supervisor 值穿过 sudo 是泄漏。
	docker := SpawnOptions{
		Docker: DockerSpawnSpec{
			Container:    "c1",
			EnvAllowlist: []string{"CC_PROJECT", "CC_SESSION_KEY"},
		},
	}
	dockerGot := docker.mergedAllowlist()
	if !containsAll(dockerGot, DefaultEnvAllowlist) {
		t.Fatalf("docker merged allowlist missing defaults: %v", dockerGot)
	}
	if !containsAll(dockerGot, []string{"CC_PROJECT", "CC_SESSION_KEY"}) {
		t.Fatalf("docker merged allowlist missing docker extras: %v", dockerGot)
	}

	// 运维自己的 EnvAllowlist 条目确实穿过 sudo（那是文档化的 run_as_env
	// 机制）；不该发生的是 docker 专属附加项泄漏进纯 sudo 模式 spawn。
	sudoDocker := SpawnOptions{
		RunAsUser: "coder",
		Docker: DockerSpawnSpec{
			EnvAllowlist: []string{"CC_PROJECT", "CC_SESSION_KEY"},
		},
	}
	if containsAll(sudoDocker.mergedAllowlist(), []string{"CC_PROJECT", "CC_SESSION_KEY"}) {
		t.Fatalf("docker-only extras leaked into sudo allowlist: %v", sudoDocker.mergedAllowlist())
	}

	// docker 启用时，相同 env 列表两种方式合并一致。
	both := SpawnOptions{
		RunAsUser:    "coder",
		Docker:       DockerSpawnSpec{Container: "c1"},
		EnvAllowlist: []string{"CC_PROJECT"},
	}
	bothGot := both.mergedAllowlist()
	if !containsAll(bothGot, []string{"CC_PROJECT"}) {
		t.Fatalf("both-mode allowlist missing extra: %v", bothGot)
	}
}

func containsAll(haystack []string, needles []string) bool {
	set := make(map[string]struct{}, len(haystack))
	for _, s := range haystack {
		set[s] = struct{}{}
	}
	for _, n := range needles {
		if _, ok := set[n]; !ok {
			return false
		}
	}
	return true
}

func TestApplyDockerExecEnvInsertsBeforeContainer(t *testing.T) {
	opts := SpawnOptions{Docker: DockerSpawnSpec{
		Container:    "c1",
		EnvAllowlist: []string{"CC_PROJECT", "CC_SESSION_KEY"},
	}}
	// session.go 在 ApplyDockerExecEnv 之前跑 FilterEnvForSpawn，故 helper
	// 收到的是已 allowlist 的 env：必须原样以 -e 标志转发，插到 -i 分隔符前。
	filtered := FilterEnvForSpawn([]string{
		"CC_PROJECT=proj-a", "CC_SESSION_KEY=feishu:c:u", "HOME=/root",
	}, opts)
	cmd := buildDockerExecCommand(context.Background(), opts, "claude", "--model", "m")
	ApplyDockerExecEnv(cmd, filtered, opts)

	s := strings.Join(cmd.Args, " ")
	if !strings.Contains(s, "-e CC_PROJECT=proj-a") {
		t.Errorf("CC_PROJECT not forwarded: %s", s)
	}
	if !strings.Contains(s, "-e CC_SESSION_KEY=feishu:c:u") {
		t.Errorf("CC_SESSION_KEY not forwarded: %s", s)
	}
	// HOME 不在默认 allowlist → helper 之前已被过滤。
	if strings.Contains(s, "HOME=/root") {
		t.Errorf("unfiltered HOME leaked into argv: %s", s)
	}
	// 规范顺序：标志，然后 -i，然后容器，最后命令。
	i := indexOf(cmd.Args, "-i")
	c := indexOf(cmd.Args, "c1")
	if i < 0 || c < 0 || i > c {
		t.Errorf("flag/container order broken: %v", cmd.Args)
	}
	if cmd.Args[c+1] != "claude" {
		t.Errorf("command displaced: %v", cmd.Args)
	}
}

func TestFilterEnvForSpawnDockerKeepsAllowlisted(t *testing.T) {
	opts := SpawnOptions{
		Docker: DockerSpawnSpec{
			Container:    "c1",
			EnvAllowlist: []string{"CC_PROJECT", "CC_SESSION_KEY"},
		},
	}
	env := []string{
		"CC_PROJECT=proj-a",
		"CC_SESSION_KEY=feishu:c:u",
		"ANTHROPIC_API_KEY=sk-secret",
		"LD_PRELOAD=/evil.so",
		"HOME=/root",
		"LANG=C.UTF-8",
	}
	got := FilterEnvForSpawn(env, opts)
	for _, want := range []string{"CC_PROJECT=proj-a", "CC_SESSION_KEY=feishu:c:u", "LANG=C.UTF-8"} {
		if !containsStr(got, want) {
			t.Errorf("filtered env missing %q: %v", want, got)
		}
	}
	for _, bad := range []string{"ANTHROPIC_API_KEY", "LD_PRELOAD", "HOME=/root"} {
		if containsStr(got, bad) {
			t.Errorf("filtered env leaked %q: %v", bad, got)
		}
	}
}

func indexOf(slice []string, v string) int {
	for i, s := range slice {
		if s == v {
			return i
		}
	}
	return -1
}

func containsStr(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

func TestApplyDockerExecEnvLeavesForeignArgv(t *testing.T) {
	// 本包未构建的 docker exec 命令（-i 分隔符不在规范位置）必须原样通过。
	cmd := exec.CommandContext(context.Background(), "docker", "exec", "c1", "sh", "-c", "echo hi")
	ApplyDockerExecEnv(cmd, []string{"X=1"}, SpawnOptions{Docker: DockerSpawnSpec{Container: "c1"}})
	if len(cmd.Args) != 6 {
		t.Fatalf("foreign argv was rewritten: %v", cmd.Args)
	}
}
