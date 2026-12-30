package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// DockerConfig 为项目配置基于 Docker 的按作用域容器隔离。启用后，每个会话作用域
// （Bot + Platform + User，见多租户设计文档）都在自己的长驻容器内运行 agent：
// 容器首次使用时创建，空闲 idle_stop_mins 分钟后停止，绝不删除——全部状态
// 存放在宿主机 bind mount 中，容器被删除后可完整重建。
type DockerConfig struct {
	Enabled      bool   `toml:"enabled,omitempty"`
	Image        string `toml:"image,omitempty"`          // required when enabled
	DataRoot     string `toml:"data_root,omitempty"`      // empty = <ccDataDir>/docker
	IdleStopMins int    `toml:"idle_stop_mins,omitempty"` // 0 = never auto-stop
	Memory       string `toml:"memory,omitempty"`         // e.g. "1g"
	CPUs         string `toml:"cpus,omitempty"`           // e.g. "0.5"
	Network      string `toml:"network,omitempty"`        // empty = default bridge
	ExecUser     string `toml:"exec_user,omitempty"`      // empty = "10000:10000"
	// Name 是运维可见的机器人名，用于 bots/<name> 目录与容器名前缀。
	Name string `toml:"name,omitempty"`
}

// DefaultDockerExecUser 与运行时镜像（deploy/docker/Dockerfile）中创建的
// `agent` 用户匹配。daemon 总是以该 UID 通过 `docker exec -u` 执行，容器内
// 无密码 sudo。
const DefaultDockerExecUser = "10000:10000"

// DockerScope 标识一个隔离容器。
//
// 身份规则（多租户设计文档）：一个 Bot + 一个 Platform + 一个 User =
// 一个容器。cc-connect 已用的会话 key（"platform:chatID:userID"）正好编码
// 该三元组，作用域由它推导。在跨用户共享会话的频道
// （share_session_in_channel / thread 模式），作用域回退到 chat 级身份——
// 仍然隔离，只是按会话共享而非按用户。
type DockerScope struct {
	Project    string
	Platform   string
	BaseChat   string // "platform:chatID" or same-derived base
	User       string // platform user id, "" when the session is chat-shared
	SessionKey string // raw session key (sanitized into the container name)
}

// HostPaths 返回作用域的宿主机侧目录：
//
//	home      每用户 HOME（Claude 会话 / ~/.claude 在此）        — rw
//	workspace 每用户工作区                                          — rw
//	botConfig 每 Bot 公共配置（CLAUDE.md、skills、MCP）        — ro
//
// 布局与设计文档一致：
//
//	<dataRoot>/bots/<project>/users/<userOpenID>/{home,workspace}
//	<dataRoot>/bots/<project>/claude
//
// botDirName 返回 bots/ 下运维可见的目录名：配置了 bot 名用它，否则用净化后的
// 项目名。
func (s DockerScope) botDirName(botName string) string {
	if bn := strings.TrimSpace(botName); bn != "" {
		return sanitizePathSegment(bn)
	}
	return sanitizePathSegment(s.Project)
}

func (s DockerScope) HostPaths(dataRoot, botName string) (home, workspace, botConfig string) {
	projectDir := filepath.Join(dataRoot, "bots", s.botDirName(botName))
	// 每用户目录直接用平台 openid（目录名允许 unicode/下划线，运维友好）；openid
	// 的危险字符（:、空格等）净化，安全 id（ou_…）原样。chat 级共享会话
	// （share_session_in_channel / thread 根，User 为空）回退到 chat 身份的
	// 确定性哈希 —— 与 ContainerName 的回退同一派生，目录名与容器名保持对齐。
	// 绝不对可达的 chat 级作用域 panic：那是可归因会话，按设计必须运行，
	// 而不是崩掉 daemon。
	userDirName := directorySafeSegment(s.User)
	if userDirName == "" {
		h := sha256.Sum256([]byte(s.Platform + ":" + s.BaseChat))
		userDirName = "chat-" + hex.EncodeToString(h[:])[:10]
	}
	userDir := filepath.Join(projectDir, "users", userDirName)
	home = filepath.Join(userDir, "home")
	workspace = filepath.Join(userDir, "workspace")
	botConfig = filepath.Join(projectDir, "claude")
	return
}

// ContainerName 派生作用域的容器名（确定性）。确定性命名很关键：daemon 重启后
// 无需任何注册表状态即可找回同一容器。
func (s DockerScope) ContainerName(project, platform string) string {
	safeBot := sanitizeContainerSegment(strings.TrimSpace(project))
	if safeBot == "" {
		safeBot = "bot"
	}
	safePlatform := sanitizeContainerSegment(platform)
	// 用户 openid 直接进容器名（运维友好：docker ps 一眼看出是哪个用户）；openid 的下划线
	// 转连字符（docker 名只允许 [a-z0-9-]）。chat 级共享会话 user 为空 → 回退哈希保唯一。
	safeUser := dockerNameSegment(s.User)
	if safeUser == "" {
		h := sha256.Sum256([]byte(safePlatform + ":" + s.BaseChat))
		safeUser = hex.EncodeToString(h[:])[:10]
	}
	return fmt.Sprintf("cc-%s-%s-%s", safeBot, safePlatform, safeUser)
}

// sanitizePathSegment 保持名字可用于文件系统路径段：unicode 字母/数字/下划线
// 保留（bot 名允许中文等），仅文件系统危险字符变为 '-'。
// directorySafeSegment 保持字符串可用于文件系统目录段：unicode/下划线/数字
// 保留（openid 的 ou_… 形式完全合法），仅文件系统危险字符（冒号、斜杠、
// 控制字符）变为 '-'。
func directorySafeSegment(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9', r >= 0x80, r == '_', r == '.':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

func sanitizePathSegment(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.TrimSpace(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9', r >= 0x80, r == '_', r == '.':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// dockerNameSegment 保持字符串可用于 docker 容器名段：docker 名允许
// [a-zA-Z0-9_.-]；仅真正非法的字符（冒号、斜杠、unicode）折叠为 '-'。
// 用户 openid 原样保留（下划线/数字合法），运维在 `docker ps` 就能看出容器
// 属于哪个用户。
func dockerNameSegment(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '_', r == '.', r == '-':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// sanitizeContainerSegment 是 docker 合法形式：容器名必须 DNS-1123
// （仅小写 ascii）。非 ascii 输入（如中文 bot 名）折叠为连字符保证名字
// 可解析；净化结果为空的调用方必须回退到纯哈希名。
func sanitizeContainerSegment(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// DockerSpawnSpec 标识一次容器执行。容器必须在运行；ExecUser 必须是数值
// "uid" 或 "uid:gid"（name / ":gid" 形式由 PreflightDocker 拒绝——宿主机
// 侧 chown 需要数值 uid）。放在本（无平台
// 标签）文件中供各构建目标的 agent 引用；仅 sudo 的 spawn 助手留在 runas.go
// 的构建标签后。
type DockerSpawnSpec struct {
	Container string
	ExecUser  string
	// WorkDir 是 agent 的容器内工作目录。每用户工作区挂载在 /workspace，
	// 故通常为 "/workspace"，与宿主机 work_dir 配置无关。
	WorkDir string
	// WorkspaceHostDir 是每用户工作区 bind mount 的宿主机侧目录（容器内为
	// /workspace）。docker 模式下用作附件暂存根目录，使到达的文件落在挂载
	// 内部（agent 可见）而非无关的宿主机路径。
	WorkspaceHostDir string
	// MapPath 把宿主机路径（磁盘 work_dir、ccDataDir prompt 文件、
	// 暂存附件）翻译成容器内挂载对应路径。nil = 原样。
	MapPath func(host string) string
	// BotSystemPrompt 是 <bot>/claude/CLAUDE.md 的内容（spec 构建时宿主机
	// 读取，文件缺失则为空）。追加进 agent 系统提示词，使 bot 级配置（身份、
	// 强制行为）真正到达容器内 agent——只挂载而没有读取方是死的。
	BotSystemPrompt string
	// BotConfigDir 是 <bot>/claude 的容器内路径（MapPath 翻译）。bot 级
	// skills/ 与 plugins/ 在此加载 —— 容器内 claude 以 --plugin-dir 与
	// skill 发现路径看到它们；只挂载而没有加载方是死的。
	BotConfigDir string
	// EnvAllowlist 为容器边界扩展 DefaultEnvForSpawn：docker exec 不继承
	// 客户端进程环境，故 agent 需要的每个变量（CC_PROJECT、CC_SESSION_KEY、
	// PATH……）必须在 FilterEnvForSpawn 运行前被 allowlist。放在这（而非
	// SpawnOptions.EnvAllowlist）让引擎能按会话加运行时变量，无需触碰
	// agent 工厂构建期的 opts。
	EnvAllowlist []string
}

// buildDockerExecCommand 构建 `docker exec [-u user] [-e K=V]... -i
// [-w dir] <container> <name> <args...>`。`-i` 保持 stdin 常开，调用方的
// StdinPipe/StdoutPipe 管道（Claude stream-json 协议）跨容器边界原样工作。
func buildDockerExecCommand(ctx context.Context, opts SpawnOptions, name string, args ...string) *exec.Cmd {
	dArgs := []string{"exec"}
	if opts.Docker.ExecUser != "" {
		dArgs = append(dArgs, "-u", opts.Docker.ExecUser)
	}
	dArgs = append(dArgs, "-i")
	if opts.WorkDir != "" {
		dArgs = append(dArgs, "-w", opts.WorkDir)
	}
	dArgs = append(dArgs, opts.Docker.Container, name)
	dArgs = append(dArgs, args...)
	return exec.CommandContext(ctx, "docker", dArgs...)
}

// ApplyDockerExecEnv 重写已构建的 docker exec 命令，把给定过滤后的 env 以
// `-e` 标志带上（在构建命令之后才发现 env 的调用方用此）。只重写
// buildDockerExecCommand 构建的命令（规范形状：docker exec [-u u] -i
// [-w d] container name args...）；外来 docker argv 原样通过。
func ApplyDockerExecEnv(cmd *exec.Cmd, env []string, opts SpawnOptions) {
	if cmd == nil || opts.Docker.Container == "" {
		return
	}
	if len(cmd.Args) < 2 || cmd.Args[0] != "docker" || cmd.Args[1] != "exec" {
		return
	}
	i := 2
	for i < len(cmd.Args) && cmd.Args[i] != "-i" {
		if cmd.Args[i] == "-u" || cmd.Args[i] == "-e" {
			i += 2
			continue
		}
		i++
	}
	if i >= len(cmd.Args) {
		return // not our canonical shape
	}
	var extra []string
	for _, e := range env {
		if e == "" {
			continue
		}
		extra = append(extra, "-e", e)
	}
	if len(extra) == 0 {
		return
	}
	rest := append([]string(nil), cmd.Args[i:]...)
	cmd.Args = append(append(cmd.Args[:i], extra...), rest...)
}

// DockerScopeSetter 由支持 Docker exec 隔离的 agent 实现。引擎在 StartSession
// 之前（持引擎会话锁）下发 per-session exec spec（容器名、exec 用户、路径
// 映射器、env allowlist），交接无竞态——即使一个 Agent 实例服务多用户。
// 零值 spec 对该会话的 spawn 禁用隔离。
type DockerScopeSetter interface {
	SetDockerScope(spec DockerSpawnSpec)
}

// DockerRunner 执行 docker CLI 命令。测试注入 fake；生产用 ExecDockerRunner
// （仿 runas.go 的 SudoRunner 模式）。
type DockerRunner interface {
	Run(ctx context.Context, args ...string) ([]byte, error)
}

// ExecDockerRunner 运行 docker CLI。cc-connect 刻意经 CLI socket 与 Docker
// Engine 通信（正如经 socket 与 sudo 通信）而非链接 SDK：CLI 与 daemon
// 版本配套、无 Go 依赖、spawn 面可审计。
type ExecDockerRunner struct{}

func (ExecDockerRunner) Run(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "docker", args...).CombinedOutput()
}

// scopeState 跟踪一个容器的生命周期，由独立互斥锁保护，reaper 与新消息处理
// 永不竞态（设计文档第 5 节：
// "回收和新消息处理必须使用同一把用户级生命周期锁").
type scopeState struct {
	mu           sync.Mutex
	lastActivity time.Time
	container    string
	ensured      bool // container create+start attempted at least once
	busy         bool // engine holds an active session on this scope
}

// ContainerRuntime 管理长驻的按作用域容器。一个 runtime 存活于 Engine
// （每项目一个）；scopeState 是进程内缓存：最后已知的容器名与活跃度。
type ContainerRuntime struct {
	cfg DockerConfig
	r   DockerRunner
	mu  sync.Mutex
	// scopeKey -> *scopeState。作用域键为 "<project>|<sessionKey>"。
	states map[string]*scopeState

	// ccDataDir 是引擎数据目录（agent prompt、per-spawn 临时文件……）只读挂载
	// 于 /cc-connect-data，供容器内路径翻译（DockerSpawnSpec.MapPath）解析
	// prompt 文件。
	ccDataDir string

	// busyChecker 由引擎设置，报告该作用域是否有存活的交互会话——强于
	// runtime 本地 busy 标志，因为它还覆盖引擎尚未告知 runtime 的状态。
	// nil 回退到 st.busy。
	busyChecker func(project, sessionKey string) bool

	reaperOnce sync.Once
}

// NewContainerRuntime 从项目配置构建 runtime。DataRoot 默认为
// <ccDataDir>/docker，容器与 cc-connect 其余状态放在一起。
func NewContainerRuntime(cfg DockerConfig, ccDataDir string, runner DockerRunner) *ContainerRuntime {
	if runner == nil {
		runner = ExecDockerRunner{}
	}
	if cfg.DataRoot == "" {
		cfg.DataRoot = filepath.Join(ccDataDir, "docker")
	}
	if cfg.ExecUser == "" {
		cfg.ExecUser = DefaultDockerExecUser
	}
	return &ContainerRuntime{
		cfg:       cfg,
		r:         runner,
		states:    make(map[string]*scopeState),
		ccDataDir: ccDataDir,
	}
}

func (rt *ContainerRuntime) scopeKey(project, sessionKey string) string {
	return project + "|" + sessionKey
}

func (rt *ContainerRuntime) stateFor(project, sessionKey string) *scopeState {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	k := rt.scopeKey(project, sessionKey)
	st, ok := rt.states[k]
	if !ok {
		st = &scopeState{}
		rt.states[k] = st
	}
	return st
}

// ScopeFromSessionKey 从 cc-connect 会话 key（"platform:chatID:userID"）
// 派生隔离作用域。引擎无法归因到 platform+chat+user 三元组的 key 返回
// ok=false。
func ScopeFromSessionKey(project, sessionKey string) (DockerScope, bool) {
	platform, baseChat, userOrThread := ParseSessionKey(sessionKey)
	if platform == "" || baseChat == "" {
		return DockerScope{}, false
	}
	// userOrThread 是平台用户 id 或 thread 根标记（thread_isolation）。
	// 两者都标识一个对话参与者——容器按对话计，两种情况一致。
	return DockerScope{
		Project:    project,
		Platform:   platform,
		BaseChat:   baseChat,
		User:       userOrThread,
		SessionKey: sessionKey,
	}, true
}

// EnsureRunning 确保作用域的容器存在且在运行，从未被创建则（带 bind mount）
// 创建。幂等。
//
// 活动语义（设计文档第 5 节）：只有真实用户消息调用它；agent 输出、
// 心跳与工具执行不得刷新空闲计时器。
func (rt *ContainerRuntime) EnsureRunning(ctx context.Context, scope DockerScope) (string, error) {
	st := rt.stateFor(scope.Project, scope.SessionKey)
	st.mu.Lock()
	defer st.mu.Unlock()

	name := scope.ContainerName(scope.Project, scope.Platform)
	st.container = name
	st.lastActivity = time.Now()
	// (重新)确认宿主机目录存在且 exec UID 可写，即使旧构建创建的
	// 作用域——mkdir 幂等，chown 自愈旧的 root 属主目录。
	if err := rt.ensureHostDirs(scope); err != nil {
		slog.Error("docker: host dirs unavailable", "err", err)
		return "", err
	}

	// Unified liveness check — used whether or not this process previously
	// ensured the scope. A daemon restart empties the states map while
	// containers keep existing; skipping the check would send createContainer
	// straight into a deterministic-name conflict and silently fall back
	// to unisolated execution.
	if out, err := rt.run(ctx, "inspect", "-f", "{{.State.Running}}", name); err == nil {
		switch strings.TrimSpace(string(out)) {
		case "true":
			st.ensured = true
			return name, nil
		default: // exists but stopped
			st.ensured = true
			slog.Info("docker: scope container stopped; restarting", "container", name)
			if _, err := rt.run(ctx, "start", name); err == nil {
				return name, nil
			}
			slog.Warn("docker: container start failed; recreating", "container", name, "err", err)
			if _, err := rt.run(ctx, "rm", "-f", name); err != nil {
				slog.Warn("docker: could not clear leftover before recreate", "container", name, "err", err)
			}
		}
	} else {
		// 瞬时 inspect 失败（宿主机负载、docker daemon 波动）：容器很可能还在
		// —— `docker run` 会撞名字冲突。先试 start；对运行中的容器是空操作成功，
		// 对已停的复活它。
		slog.Warn("docker: container inspect failed; attempting start before any recreate",
			"container", name, "err", err)
		if _, err := rt.run(ctx, "start", name); err == nil {
			st.ensured = true
			return name, nil
		}
	}

	if err := rt.createContainer(ctx, scope, name); err != nil {
		return "", err
	}
	st.ensured = true
	return name, nil
}

// ensureHostDirs 创建 bind mount 源目录并把可写的用户目录（home、workspace）交给
// 容器 exec UID。没有 chown 的话，root 属主的 0755 目录可穿越但不可写——
// claude 无法 mkdir ~/.claude，会话持久化静默失败，--resume 丢上下文。
func (rt *ContainerRuntime) ensureHostDirs(scope DockerScope) error {
	home, workspace, botConfig := scope.HostPaths(rt.cfg.DataRoot, rt.cfg.Name)
	uid, gid := parseExecUser(rt.cfg.ExecUser)
	for _, dir := range []string{home, workspace, botConfig, filepath.Dir(botConfig)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("docker: mkdir %s: %w", dir, err)
		}
	}
	// 用户属主目录：不仅顶层，递归 chown —— 旧的 root 属主子树（如旧构建
	// exec 以 root 跑出来的 ~/.claude）会让容器内 claude 读不了自己的配置。
	// 递归 chown 便宜且幂等（几十个小文件），每次 ensure 自愈。
	// 共享配置目录保持 root 属主（只读挂载）。
	for _, dir := range []string{home, workspace} {
		if err := chownTree(dir, uid, gid); err != nil {
			slog.Warn("docker: chown user tree failed; agent may be unable to write", "dir", dir, "err", err)
		}
	}
	return nil
}

// chownTree 把目录树递归交给 uid:gid。个别文件的失败容忍（尽力而为）；仅当
// 顶层目录本身无法 chown 时才返回错误。
func chownTree(dir string, uid, gid int) error {
	if err := os.Chown(dir, uid, gid); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil // not readable yet — nothing to recurse
	}
	for _, ent := range entries {
		if ent.IsDir() {
			if err := chownTree(filepath.Join(dir, ent.Name()), uid, gid); err != nil {
				slog.Debug("docker: chownTree subdir failed", "dir", filepath.Join(dir, ent.Name()), "err", err)
			}
			continue
		}
		_ = os.Chown(filepath.Join(dir, ent.Name()), uid, gid)
	}
	return nil
}

// parseExecUser 把 "uid:gid" / "uid" 拆成数字 uid/gid（无法解析 = -1）。
// ":gid"/"name" 形式在 PreflightDocker 已被拒绝，不会到达 chown 路径；
// 保留 -1 回退仅为防御旧配置。
func parseExecUser(spec string) (int, int) {
	if spec == "" {
		return -1, -1
	}
	uid, gid := -1, -1
	if i := strings.IndexByte(spec, ':'); i >= 0 {
		uid = atoiOr(spec[:i], -1)
		gid = atoiOr(spec[i+1:], -1)
	} else {
		uid = atoiOr(spec, -1)
	}
	return uid, gid
}

func atoiOr(s string, def int) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return def
		}
		n = n*10 + int(r-'0')
	}
	if s == "" {
		return def
	}
	return n
}

// createContainer 跑 `docker run -d ... image sleep infinity`。容器在消息
// 之间长驻，daemon exec 进它。
func (rt *ContainerRuntime) createContainer(ctx context.Context, scope DockerScope, name string) error {
	home, workspace, botConfig := scope.HostPaths(rt.cfg.DataRoot, rt.cfg.Name)

	args := []string{
		"run", "-d",
		"--name", name,
		"--label", "cc-connect.scope=" + scope.Project + "|" + scope.SessionKey,
		"--restart", "no",
	}
	if rt.cfg.Memory != "" {
		args = append(args, "--memory", rt.cfg.Memory)
	}
	if rt.cfg.CPUs != "" {
		args = append(args, "--cpus", rt.cfg.CPUs)
	}
	if rt.cfg.Network != "" {
		args = append(args, "--network", rt.cfg.Network)
	}
	args = append(args,
		"-v", home+":/home/agent",
		"-v", workspace+":/workspace",
		"-v", botConfig+":/bot/claude:ro",
	)
	// Daemon API socket：容器内 cc-connect CLI（agent 用它发附件，见
	// cc-connect-system.md）经 bind mount 达 daemon。挂载点固定为
	// /tmp/cc-connect：容器 /root 是镜像自己的（0700），穿不到宿主机 bind
	// mount；/tmp 可被非 root agent UID 穿越。挂载目标在各自容器的
	// mount namespace 内，互不冲突。会话层注入 CC_DATA_DIR=/tmp/cc-connect
	// （agent/claudecode/session.go，同步）；CLI 默认解析
	// （CC_DATA_DIR/run/api.sock）命中。
	socketMounted := false
	if rt.ccDataDir != "" {
		sock := filepath.Join(rt.ccDataDir, "run", "api.sock")
		if _, err := os.Stat(sock); err == nil {
			// 固定挂载点而非哈希派生：挂载目标活在各自容器的 mount namespace
			// 私有空间内，不同引擎/项目的容器互不冲突。CLI 仍按
			// /tmp/cc-connect/run/api.sock 解析（CC_DATA_DIR=/tmp/cc-connect，
			// agent/claudecode/session.go，同步）。
			//
			// 注意：必须挂 socket 文件而非其父目录 —— macOS Docker Desktop
			// 的 virtiofs 对目录挂载的 unix socket 重解析会断连（实测容器内
			// dial 直接 connection refused，即使 root、即使权限 0666）；
			// 文件挂载钉住 inode，连通性正常（配合下方 chmod）。
			// 代价：docker run -v <file> 绑定的是文件 inode，daemon 重启会在
			// 同路径重建 socket（新 inode），存量容器 bind mount 变死链 ——
			// 重启后需删容器重建（EnsureRunning 的 inspect 路径只 start 不
			// recreate）。data_dir 绝对路径化已保证重建后挂载与 daemon 对齐。
			args = append(args, "-v", sock+":/tmp/cc-connect/run/api.sock")
			socketMounted = true
		}
	}
	// 全局认证挂载（/auth/claude）刻意不挂：Claude 凭据经转发的
	// -e 环境变量（ANTHROPIC_API_KEY / ANTHROPIC_BASE_URL 经 extraEnv
	// allowlist）跨容器边界。挂共享认证目录只对运维管理的 OAuth token
	// 文件有意义，当前部署用不到——保持挂载面最小。
	// 只挂 agent-prompts 子目录（MapPath 把
	// <ccDataDir>/agent-prompts/... 翻成 /cc-connect-data/agent-prompts/...），
	// 其余引擎数据目录——通常位于 0700 运维 home 下——完全不进容器。
	if rt.ccDataDir != "" {
		promptsDir := filepath.Join(rt.ccDataDir, "agent-prompts")
		if _, err := os.Stat(promptsDir); err == nil {
			args = append(args, "-v", promptsDir+":/cc-connect-data/agent-prompts:ro")
		}
	}
	args = append(args, rt.cfg.Image, "sleep", "infinity")

	out, err := rt.run(ctx, args...)
	if err != nil {
		return fmt.Errorf("docker: create container %s: %w (docker output: %s)", name, err, strings.TrimSpace(string(out)))
	}
	if socketMounted {
		// macOS Docker Desktop 的 virtiofs 层可能把 bind mount 的 socket inode
		// 显示为 root:root 0640（宿主侧明明已是 0666）——容器内非 root agent UID
		// 连接 EACCES，cc-connect send 全线失败。root exec chmod 写穿 virtiofs
		// 归一化（实测有效）；尽力而为，失败不阻断容器可用性。
		if _, err := rt.run(ctx, "exec", name, "chmod", "0666", "/tmp/cc-connect/run/api.sock"); err != nil {
			slog.Warn("docker: in-container socket chmod failed; agent send may hit permission denied",
				"container", name, "err", err)
		}
	}
	slog.Info("docker: created scope container", "container", name, "image", rt.cfg.Image)
	return nil
}

func (rt *ContainerRuntime) run(ctx context.Context, args ...string) ([]byte, error) {
	out, err := rt.r.Run(ctx, args...)
	if err != nil {
		return out, err
	}
	// docker CLI exits non-zero for most failures; CombinedOutput already
	// captures stderr. Treat empty non-error output as success.
	return out, nil
}

// Touch refreshes lastActivity without (re)starting the container. Called
// on real user messages after EnsureRunning established the container, or
// by code paths that only refresh activity (e.g. markers written by the
// engine — but per the design doc only genuine messages count, so engine
// callers should prefer EnsureRunning).
func (rt *ContainerRuntime) Touch(project, sessionKey string) {
	st := rt.stateFor(project, sessionKey)
	st.mu.Lock()
	st.lastActivity = time.Now()
	st.mu.Unlock()
}

// SetBusyChecker installs the engine's liveness callback used by the
// reaper (see busyChecker field). The engine reports whether a live
// interactive session exists per scope.
func (rt *ContainerRuntime) SetBusyChecker(fn func(project, sessionKey string) bool) {
	rt.mu.Lock()
	rt.busyChecker = fn
	rt.mu.Unlock()
}

// StartReaper launches the idle-stop loop. Stops (never removes) scopes
// idle for longer than IdleStopMins with no active session. Stops itself
// when ctx ends.
func (rt *ContainerRuntime) StartReaper(ctx context.Context) {
	if rt.cfg.IdleStopMins <= 0 {
		return
	}
	rt.reaperOnce.Do(func() {
		go rt.reapLoop(ctx)
	})
}

func (rt *ContainerRuntime) reapLoop(ctx context.Context) {
	interval := func() time.Duration {
		mins := rt.cfg.IdleStopMins
		if mins < 5 {
			mins = 5
		}
		// Check a few times per idle window so a stale entry stops
		// reasonably soon after its window elapses without hammering the
		// docker CLI.
		return time.Duration(mins/3+1) * time.Minute
	}()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			rt.reapOnce(ctx)
		}
	}
}

func (rt *ContainerRuntime) reapOnce(ctx context.Context) {
	now := time.Now()
	deadline := now.Add(-time.Duration(rt.cfg.IdleStopMins) * time.Minute)

	rt.mu.Lock()
	keys := make([]string, 0, len(rt.states))
	for k := range rt.states {
		keys = append(keys, k)
	}
	rt.mu.Unlock()
	sort.Strings(keys)

	for _, k := range keys {
		project, sessionKey, ok := strings.Cut(k, "|")
		if !ok {
			continue
		}
		if _, ok := ScopeFromSessionKey(project, sessionKey); !ok {
			continue
		}
		st := rt.stateFor(project, sessionKey)
		st.mu.Lock()
		busy := st.busy
		if rt.busyChecker != nil {
			busy = rt.busyChecker(project, sessionKey)
		}
		idle := !busy && st.lastActivity.Before(deadline)
		name := st.container
		st.mu.Unlock()
		if !idle || name == "" {
			continue
		}
		if _, err := rt.run(ctx, "stop", name); err != nil {
			slog.Warn("docker: idle stop failed", "container", name, "err", err)
			continue
		}
		slog.Info("docker: idle-stopped scope container", "container", name, "idle_stop_mins", rt.cfg.IdleStopMins)
	}
}

// SetIdleStopMins 热更新空闲回收阈值（config reload 路径）。reapOnce 每 tick
// 读 rt.cfg.IdleStopMins —— 改配置 + /api/v1/reload 后下一个 tick 即生效，
// 无需重启 daemon。tick 间隔仍是启动时算的（容忍一个 interval 的陈旧），
// 因为 reaper 只需要"够频繁"地检查，阈值才是语义。
func (rt *ContainerRuntime) SetIdleStopMins(mins int) {
	rt.mu.Lock()
	rt.cfg.IdleStopMins = mins
	rt.mu.Unlock()
}

// IdleStopMins returns the hot-reloadable idle threshold; callers (engine
// busyChecker) read it under rt.mu so a config reload cannot race them.
func (rt *ContainerRuntime) IdleStopMins() int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.cfg.IdleStopMins
}

// StopAll stops every container this runtime owns (engine shutdown).
// Containers are stopped, never removed — data lives in bind mounts.
func (rt *ContainerRuntime) StopAll(ctx context.Context) {
	rt.mu.Lock()
	keys := make([]string, 0, len(rt.states))
	for k := range rt.states {
		keys = append(keys, k)
	}
	rt.mu.Unlock()
	for _, k := range keys {
		project, sessionKey, _ := strings.Cut(k, "|")
		if _, ok := ScopeFromSessionKey(project, sessionKey); !ok {
			continue
		}
		st := rt.stateFor(project, sessionKey)
		st.mu.Lock()
		name := st.container
		st.busy = false
		st.mu.Unlock()
		if name == "" {
			continue
		}
		if _, err := rt.run(ctx, "stop", name); err != nil {
			slog.Warn("docker: shutdown stop failed", "container", name, "err", err)
		} else {
			slog.Info("docker: stopped scope container at shutdown", "container", name)
		}
	}
}

// chatFileMutexes serializes JSONL appends per chats/ file so concurrent
// engine paths (two chats of one user, side runs) never interleave lines.
var chatFileMutexes = struct {
	sync.Mutex
	m map[string]*sync.Mutex
}{m: map[string]*sync.Mutex{}}

func chatFileMutex(path string) *sync.Mutex {
	chatFileMutexes.Lock()
	defer chatFileMutexes.Unlock()
	mu, ok := chatFileMutexes.m[path]
	if !ok {
		mu = &sync.Mutex{}
		chatFileMutexes.m[path] = mu
	}
	return mu
}

// findPluginSkillDirs 收集 plugins/ 树下所有名为 skills 的目录（bot 级插件技能根，
// 语义镜像 agent/internal/skillroots.Find；core 不能导入 agent 的 internal
// 包 —— 内部实现，~20 行）。
func findPluginSkillDirs(pluginsRoot string) []string {
	var result []string
	var walk func(string)
	walk = func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			child := filepath.Join(dir, e.Name())
			info, err := os.Stat(child)
			if err != nil || !info.IsDir() {
				continue
			}
			if e.Name() == "skills" {
				result = append(result, child)
				continue // skills 目录不再下钻（技能根即叶子）
			}
			walk(child)
		}
	}
	walk(pluginsRoot)
	return result
}

// dockerChatDirName 推导会话的 chats/ 目录名：剥掉平台前缀（bots/<bot>
// 树已隐含平台），只留聊天 ID（如 "oc_5279..."）。净化后为空（畸形 key）
// 回退到净化后的完整 baseChat。
func dockerChatDirName(sessionKey string) string {
	platform, baseChat, _ := ParseSessionKey(sessionKey)
	name := directorySafeSegment(strings.TrimPrefix(baseChat, platform+":"))
	if name == "" {
		name = directorySafeSegment(baseChat)
	}
	return name
}

// appendChatLogLine 把一条历史记录追加进 chats/<chat>/<日期>.jsonl。
// 日期目录按天分文件；文件不存在则创建（0755 目录 / 0644 文件）。
func appendChatLogLine(chatsDir, chatName string, entry HistoryEntry) {
	chatDir := filepath.Join(chatsDir, chatName)
	day := entry.Timestamp.Format("2006-01-02")
	path := filepath.Join(chatDir, day+".jsonl")
	mu := chatFileMutex(path)
	mu.Lock()
	defer mu.Unlock()
	if err := os.MkdirAll(chatDir, 0o755); err != nil {
		slog.Warn("docker: chat log mkdir failed", "dir", chatDir, "err", err)
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		slog.Warn("docker: chat log open failed", "path", path, "err", err)
		return
	}
	defer f.Close()
	// platform_msg_id 仅在非空时输出：出站（机器人→用户）行没有自己的平台
	// 消息 ID（它是合成发送），零值空串按语义省略 —— 否则出站行会带
	// 噪音字段 "platform_msg_id":""。
	line := fmt.Sprintf(`{"ts":%q,"role":%q,"content":%q`,
		entry.Timestamp.Format(time.RFC3339), entry.Role, entry.Content)
	if entry.PlatformMsgID != "" {
		line += fmt.Sprintf(`,"platform_msg_id":%q`, entry.PlatformMsgID)
	}
	if len(entry.Attachments) > 0 {
		quoted := make([]string, 0, len(entry.Attachments))
		for _, a := range entry.Attachments {
			quoted = append(quoted, fmt.Sprintf("%q", a))
		}
		line += `,"attachments":[` + strings.Join(quoted, ",") + `]`
	}
	line += `}` + "\n"
	if _, err := f.WriteString(line); err != nil {
		slog.Warn("docker: chat log write failed", "path", path, "err", err)
	}
}

// PurgeStaleContainers 移除本项目拥有的全部 scope 容器，消除 daemon 重启后的
// socket 死链。容器来自 createContainer（带 cc-connect.scope label；
// 值为 "<project>|<sessionKey>"）。"每次重启要删容器"的根因：docker run -v
// <socket文件> 绑定的是文件 inode，daemon 重启在同路径重建 socket（新 inode），
// 存量容器的 bind mount 指向已删除 inode —— send 全线 connection refused，
// 而 inspect→start 路径只会复活死的挂载。挂载点已在容器私有 mount namespace
// 内，rm 无外溢风险；容器本身一次性（sleep infinity），全部状态在宿主
// bind mount（home/workspace/botConfig），rm 不丢数据；下一条用户消息经
// EnsureRunning 重建。启动期调用：重启后任何存活容器必然是陈旧的，无差别清空
// 最简单且自愈。（label 过滤精确到项目前缀，别的项目的容器不受影响。）
func (rt *ContainerRuntime) PurgeStaleContainers(ctx context.Context, project string) {
	if project == "" {
		return
	}
	out, err := rt.run(ctx, "ps", "-a",
		"--filter", "label=cc-connect.scope",
		"--format", "{{.Names}}\t{{.Label \"cc-connect.scope\"}}")
	if err != nil {
		slog.Warn("docker: stale purge listing failed; stale containers may linger", "err", err)
		return
	}
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name, label, ok := strings.Cut(line, "\t")
		if !ok || name == "" {
			continue
		}
		// label 值 "<project>|<sessionKey>"：项目前缀精确匹配（含 "|" 分隔，
		// 避免 "a" 误伤 "ab"）。
		prefix, _, ok := strings.Cut(label, "|")
		if !ok || prefix != project {
			continue // 别的项目的容器 —— 绝不触碰
		}
		names = append(names, name)
	}
	for _, name := range names {
		if _, err := rt.run(ctx, "rm", "-f", name); err != nil {
			slog.Warn("docker: stale container removal failed", "container", name, "err", err)
		} else {
			slog.Info("docker: purged stale container after restart", "container", name)
		}
	}
}

// PreflightDocker verifies the daemon can actually run containers for
// this config: docker CLI present, configured image exists locally.
// Mirrors PreflightRunAsUser's startup-gate semantics — a failure here
// means cc-connect refuses to start rather than degrading silently.
func PreflightDocker(ctx context.Context, cfg DockerConfig) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return fmt.Errorf("docker preflight: docker CLI not found in PATH: %w", err)
	}
	if cfg.Image == "" {
		return fmt.Errorf("docker preflight: isolation.enabled requires isolation.image")
	}
	out, err := exec.CommandContext(ctx, "docker", "image", "inspect", cfg.Image).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker preflight: image %q not present locally (%w): %s",
			cfg.Image, err, strings.TrimSpace(string(out)))
	}
	// exec_user 必须是数值 uid[:gid]：宿主机侧 chown 用户目录到该 uid 才能
	// 容器内可写。空 = 默认 "10000:10000"（数值，合法）。docker CLI 接受
	// username / ":gid" 形式，但那些无法翻译为 chown 的 uid —— 若放任通过，
	// 目录保持 daemon 属主，容器内 claude 建不了 ~/.claude，会话持久化静默
	// 失败（--resume 丢上下文）。启动期直接拒绝，fail-fast 胜过静默降级。
	if cfg.ExecUser != "" {
		if uid, _ := parseExecUser(cfg.ExecUser); uid < 0 {
			return fmt.Errorf("docker preflight: isolation.exec_user %q must be numeric uid[:gid] (e.g. \"10000:10000\")", cfg.ExecUser)
		}
	}
	return nil
}
