package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDocker records docker CLI invocations and answers from a script.
type fakeDocker struct {
	mu      sync.Mutex
	events  [][]string
	inspect map[string]string // container name -> "true"/"false"
	running map[string]bool
	failOn  map[string]error // arg-substring -> error
	created [][]string
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		inspect: make(map[string]string),
		running: make(map[string]bool),
		failOn:  make(map[string]error),
	}
}

func (f *fakeDocker) Run(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, args)
	for substr, err := range f.failOn {
		for _, a := range args {
			if strings.Contains(a, substr) {
				return nil, err
			}
		}
	}
	if len(args) >= 2 && args[0] == "inspect" {
		name := args[len(args)-1]
		if running, ok := f.running[name]; ok {
			if running {
				return []byte("true"), nil
			}
			return []byte("false"), nil
		}
		if v, ok := f.inspect[name]; ok {
			return []byte(v), nil
		}
		return nil, fmt.Errorf("NoSuchContainer: %s", name)
	}
	if len(args) >= 2 && args[0] == "start" {
		if _, exists := f.running[args[1]]; !exists {
			return nil, fmt.Errorf("no such container: %s", args[1])
		}
		f.running[args[1]] = true
		return nil, nil
	}
	if len(args) >= 2 && args[0] == "stop" {
		f.running[args[1]] = false
		return nil, nil
	}
	if len(args) >= 2 && args[0] == "run" {
		// find --name value
		name := ""
		for i, a := range args {
			if a == "--name" && i+1 < len(args) {
				name = args[i+1]
			}
		}
		f.running[name] = true
		f.created = append(f.created, args)
		return nil, nil
	}
	return nil, nil
}

func TestScopeFromSessionKey(t *testing.T) {
	scope, ok := ScopeFromSessionKey("proj-a", "feishu:oc_123:ou_user1")
	if !ok {
		t.Fatal("expected ok")
	}
	if scope.Platform != "feishu" || scope.BaseChat != "feishu:oc_123" || scope.User != "ou_user1" {
		t.Fatalf("bad parse: %+v", scope)
	}
	if _, ok := ScopeFromSessionKey("proj-a", "bogus"); ok {
		t.Fatal("expected !ok for unparseable key")
	}
	// Different users of the same chat → different scopes.
	s2, _ := ScopeFromSessionKey("proj-a", "feishu:oc_123:ou_user2")
	if scope.ContainerName("proj-a", "feishu") == s2.ContainerName("proj-a", "feishu") {
		t.Fatal("per-user identity must differ across users")
	}
	// Same user, same chat → deterministic name (survives daemon restart).
	n1 := scope.ContainerName("proj-a", "feishu")
	n2 := scope.ContainerName("proj-a", "feishu")
	if n1 != n2 {
		t.Fatalf("container name not deterministic: %q vs %q", n1, n2)
	}
	if strings.ContainsAny(n1, ": ") || len(n1) > 63 {
		t.Fatalf("container name unsafe: %q", n1)
	}
}

func TestHostPathsLayout(t *testing.T) {
	scope, _ := ScopeFromSessionKey("proj-a", "feishu:oc_123:ou_user1")
	home, ws, botCfg := scope.HostPaths("/data/cc", "")
	if !strings.HasSuffix(home, "proj-a/users/ou_user1/home") {
		t.Fatalf("home path unexpected: %s", home)
	}
	if !strings.HasSuffix(ws, "/workspace") {
		t.Fatalf("workspace path unexpected: %s", ws)
	}
	if !strings.HasSuffix(botCfg, filepath.Join("bots", "proj-a", "claude")) {
		t.Fatalf("bot config path unexpected: %s", botCfg)
	}
}

// Chat-level shared sessions (share_session_in_channel / thread root) have
// User == "". HostPaths must derive a deterministic per-chat directory instead
// of panicking — a panic here reached the message path and killed the daemon
// (no recover there).
func TestHostPathsSharedSessionFallback(t *testing.T) {
	scope, ok := ScopeFromSessionKey("proj-a", "feishu:oc_shared")
	if !ok {
		t.Fatal("two-part key must be attributable")
	}
	if scope.User != "" {
		t.Fatalf("expected empty user for chat-shared key, got %q", scope.User)
	}
	home, ws, _ := scope.HostPaths("/data/cc", "")
	// Deterministic: matching derivation twice yields the same directory.
	home2, _, _ := scope.HostPaths("/data/cc", "")
	if home != home2 {
		t.Fatalf("shared-session home path not deterministic: %q vs %q", home, home2)
	}
	if !strings.Contains(home, "users/chat-") {
		t.Fatalf("shared-session home missing chat- hash fallback: %s", home)
	}
	if ws != filepath.Join(filepath.Dir(home), "workspace") {
		t.Fatalf("workspace sibling of home unexpected: %s (home %s)", ws, home)
	}
}

func TestSanitizeDockerSegments(t *testing.T) {
	cases := map[string]string{
		"My Bot":        "My-Bot",
		"bot+prod (US)": "bot-prod-US",
		"--weird--":     "weird",
		"":              "",
		"bot_2.x":       "bot_2.x",
		"我的飞书助手":        "我的飞书助手",
	}
	for in, want := range cases {
		if got := sanitizePathSegment(in); got != want {
			t.Errorf("sanitizePathSegment(%q) = %q, want %q", in, got, want)
		}
	}
	// Container names are DNS-1123: ascii only, unicode collapses away.
	containerCases := map[string]string{
		"bot+prod (US)": "bot-prod-us",
		"--weird--":     "weird",
		"我的飞书助手":        "",
		"":              "",
	}
	for in, want := range containerCases {
		if got := sanitizeContainerSegment(in); got != want {
			t.Errorf("sanitizeContainerSegment(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEnsureRunningCreatesThenReuses(t *testing.T) {
	f := newFakeDocker()
	root := t.TempDir()
	rt := NewContainerRuntime(DockerConfig{
		Enabled:      true,
		Image:        "cc-connect-runtime:local",
		DataRoot:     filepath.Join(root, "docker"),
		IdleStopMins: 0,
	}, root, f)

	scope, _ := ScopeFromSessionKey("proj-a", "feishu:oc_123:ou_user1")

	// First ensure: creates the container with bind mounts + sleep infinity.
	name, err := rt.EnsureRunning(context.Background(), scope)
	if err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	if !f.running[name] {
		t.Fatalf("container %s not marked running", name)
	}
	var runArgs []string
	for _, ev := range f.events {
		if len(ev) > 0 && ev[0] == "run" {
			runArgs = ev
		}
	}
	if runArgs == nil {
		t.Fatal("no docker run recorded")
	}
	joined := strings.Join(runArgs, " ")
	homeHost, _, _ := scope.HostPaths(filepath.Join(root, "docker"), "")
	for _, want := range []string{
		"--name", name,
		"--restart", "no",
		"-v", homeHost + ":/home/agent",
		"/workspace",
		"/bot/claude:ro",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("docker run argv missing %q:\n%s", want, joined)
		}
	}
	if !strings.Contains(joined, "cc-connect-runtime:local") {
		t.Errorf("image missing from run argv: %s", joined)
	}

	// Second ensure: fast path — inspect says running, no new create.
	before := len(f.events)
	name2, err := rt.EnsureRunning(context.Background(), scope)
	if err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	if name2 != name {
		t.Fatalf("container name changed: %s -> %s", name, name2)
	}
	creates := 0
	for _, ev := range f.events[before:] {
		if len(ev) > 0 && ev[0] == "run" {
			creates++
		}
	}
	if creates != 0 {
		t.Fatalf("expected 0 recreates, got %d", creates)
	}

	// Idle-stop then ensure again: restarts the SAME container (stop != delete).
	f.running[name] = false
	if _, err := rt.EnsureRunning(context.Background(), scope); err != nil {
		t.Fatalf("ensure after stop: %v", err)
	}
	if !f.running[name] {
		t.Fatal("container not restarted")
	}
	creates = 0
	for _, ev := range f.events {
		if len(ev) > 0 && ev[0] == "run" {
			creates++
		}
	}
	if creates != 1 {
		t.Fatalf("expected exactly 1 create, got %d", creates)
	}
}

func TestEnsureRunningSurvivesExternalRemoval(t *testing.T) {
	f := newFakeDocker()
	root := t.TempDir()
	rt := NewContainerRuntime(DockerConfig{Enabled: true, Image: "img:1", DataRoot: filepath.Join(root, "docker")}, root, f)
	scope, _ := ScopeFromSessionKey("p", "plat:c:u")

	if _, err := rt.EnsureRunning(context.Background(), scope); err != nil {
		t.Fatal(err)
	}
	// Container removed externally (no inspect result at all).
	delete(f.inspect, "")
	f.running = map[string]bool{}
	name := scope.ContainerName("p", "plat")
	f.inspect = map[string]string{}
	// Make inspect fail like a missing container.
	f.failOn["NoSuchContainer"] = errors.New("NoSuchContainer")
	if _, err := rt.EnsureRunning(context.Background(), scope); err != nil {
		t.Fatalf("ensure must rebuild after external removal: %v", err)
	}
	if !f.running[name] {
		t.Fatal("rebuilt container not running")
	}
}

func TestReaperStopsIdleOnly(t *testing.T) {
	f := newFakeDocker()
	root := t.TempDir()
	rt := NewContainerRuntime(DockerConfig{
		Enabled:      true,
		Image:        "img:1",
		DataRoot:     filepath.Join(root, "docker"),
		IdleStopMins: 1,
	}, root, f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scope, _ := ScopeFromSessionKey("p", "plat:c:u1")
	if _, err := rt.EnsureRunning(ctx, scope); err != nil {
		t.Fatal(err)
	}
	name := scope.ContainerName("p", "plat")

	// Busy (live session) → must not be stopped.
	rt.SetBusyChecker(func(project, sessionKey string) bool { return true })
	rt.reapOnce(ctx)
	if !f.running[name] {
		t.Fatal("reaper stopped a busy container")
	}

	// Idle long enough → stopped, never removed.
	rt.SetBusyChecker(func(project, sessionKey string) bool { return false })
	rt.Touch("p", "plat:c:u1")
	// Backdate activity past the idle window.
	if st := rt.stateFor("p", "plat:c:u1"); true {
		st.mu.Lock()
		st.lastActivity = time.Now().Add(-2 * time.Minute)
		st.mu.Unlock()
	}
	rt.reapOnce(ctx)
	if f.running[name] {
		t.Fatal("reaper did not stop idle container")
	}
	// EnsureRunning restarts the stopped container (stop != delete).
	if _, err := rt.EnsureRunning(ctx, scope); err != nil {
		t.Fatalf("ensure after reap: %v", err)
	}
	if !f.running[name] {
		t.Fatal("container not restarted after reap")
	}
	for _, ev := range f.events {
		if len(ev) > 0 && ev[0] == "rm" {
			t.Fatal("reaper must never remove containers")
		}
	}
}

func TestTouchDoesNotRestart(t *testing.T) {
	f := newFakeDocker()
	root := t.TempDir()
	rt := NewContainerRuntime(DockerConfig{Enabled: true, Image: "img:1", DataRoot: filepath.Join(root, "docker")}, root, f)
	scope, _ := ScopeFromSessionKey("p", "plat:c:u")
	if _, err := rt.EnsureRunning(context.Background(), scope); err != nil {
		t.Fatal(err)
	}
	creates := countEvents(f, "run")
	rt.Touch("p", "plat:c:u")
	if countEvents(f, "run") != creates {
		t.Fatal("Touch must not (re)create the container")
	}
}

func countEvents(f *fakeDocker, kind string) int {
	n := 0
	for _, ev := range f.events {
		if len(ev) > 0 && ev[0] == kind {
			n++
		}
	}
	return n
}

func TestStopAllStopsEveryScope(t *testing.T) {
	f := newFakeDocker()
	root := t.TempDir()
	rt := NewContainerRuntime(DockerConfig{Enabled: true, Image: "img:1", DataRoot: filepath.Join(root, "docker")}, root, f)
	for _, key := range []string{"plat:c:u1", "plat:c:u2", "otherplat:c:u3"} {
		scope, ok := ScopeFromSessionKey("p", key)
		if !ok {
			t.Fatalf("unparseable key %q", key)
		}
		if _, err := rt.EnsureRunning(context.Background(), scope); err != nil {
			t.Fatal(err)
		}
	}
	rt.StopAll(context.Background())
	for name, running := range f.running {
		if running {
			t.Errorf("container %s still running after StopAll", name)
		}
	}
	for _, ev := range f.events {
		if len(ev) > 0 && ev[0] == "rm" {
			t.Fatal("StopAll must never remove containers")
		}
	}
}

func TestHostDirsCreated(t *testing.T) {
	f := newFakeDocker()
	root := t.TempDir()
	rt := NewContainerRuntime(DockerConfig{Enabled: true, Image: "img:1", DataRoot: filepath.Join(root, "docker")}, root, f)
	scope, _ := ScopeFromSessionKey("p", "plat:c:u")
	if _, err := rt.EnsureRunning(context.Background(), scope); err != nil {
		t.Fatal(err)
	}
	home, ws, botCfg := scope.HostPaths(filepath.Join(root, "docker"), "")
	for _, dir := range []string{home, ws, botCfg} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("host dir not created: %s (%v)", dir, err)
		}
	}
	if _, err := os.Stat(filepath.Join("/data/cc", "shared", "auth", "claude")); !os.IsNotExist(err) {
		t.Errorf("auth dir must no longer be created: %s (err=%v)", filepath.Join("/data/cc", "shared", "auth", "claude"), err)
	}
}

// TestContainerNameOpenID verifies the operator-friendly name
// platform + user openid (underscores→dashes); chat-shared sessions (empty
// user) fall back to a hash so names stay unique.
func TestContainerNameOpenID(t *testing.T) {
	scope := DockerScope{Project: "p", Platform: "feishu", BaseChat: "feishu:oc_1", User: "ou_1bc326caa79bf036"}
	name := scope.ContainerName("p", "feishu")
	want := "cc-p-feishu-ou_1bc326caa79bf036" // prefix derives from the passed project ("p")
	if name != want {
		t.Fatalf("container name = %q, want %q", name, want)
	}
	// different user → different name (per-user isolation visible in docker ps)
	other := DockerScope{Project: "p", Platform: "feishu", BaseChat: "feishu:oc_1", User: "ou_otheruser"}
	if scope.ContainerName("p", "feishu") == other.ContainerName("p", "feishu") {
		t.Fatal("per-user openid must differentiate container names")
	}
	// chat-shared (empty user) → hash fallback, not empty segment
	shared := DockerScope{Project: "p", Platform: "feishu", BaseChat: "feishu:oc_1", User: ""}
	sn := shared.ContainerName("p", "feishu")
	if strings.Contains(sn, "--") {
		t.Fatalf("empty user must not produce empty name segment: %q", sn)
	}
}

// recordingDockerRunner records docker CLI calls so purge logic can be
// asserted without a real daemon.
type recordingDockerRunner struct {
	calls [][]string
}

func (r *recordingDockerRunner) Run(_ context.Context, args ...string) ([]byte, error) {
	r.calls = append(r.calls, args)
	if len(args) >= 2 && args[0] == "ps" {
		// name \t label; only "proj|..." labels belong to the project
		return []byte(
			"cc-proj-feishu-ou_a\tproj|feishu:oc_a:ou_a\n" +
				"cc-proj-feishu-shared\tproj|feishu:oc_shared\n" +
				"cc-other-bot-x\tsomeother|feishu:oc_z:ou_z\n"), nil
	}
	return nil, nil
}

func TestPurgeStaleContainers(t *testing.T) {
	fr := &recordingDockerRunner{}
	rt := NewContainerRuntime(DockerConfig{Enabled: true, Image: "img"}, "/data/cc", fr)
	rt.PurgeStaleContainers(context.Background(), "proj")

	var removed []string
	for _, c := range fr.calls {
		if len(c) >= 3 && c[0] == "rm" {
			removed = append(removed, c[2])
		}
	}
	want := []string{"cc-proj-feishu-ou_a", "cc-proj-feishu-shared"}
	if len(removed) != len(want) {
		t.Fatalf("rm calls = %v, want exactly %v", removed, want)
	}
	got := map[string]bool{}
	for _, n := range removed {
		got[n] = true
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("project container %q not removed; removed=%v", w, removed)
		}
	}
	// the other project's container must never be touched
	if got["cc-other-bot-x"] {
		t.Error("foreign project container must never be removed")
	}
}

func TestAppendChatLogLine(t *testing.T) {
	dir := t.TempDir()
	chats := filepath.Join(dir, "chats")
	entry := HistoryEntry{
		Role:          "user",
		Content:       "你好 world",
		Timestamp:     time.Date(2026, 12, 29, 10, 30, 0, 0, time.Local),
		PlatformMsgID: "om_123",
	}
	appendChatLogLine(chats, "feishu-oc_abc", entry)

	path := filepath.Join(chats, "feishu-oc_abc", "2026-12-29.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("chat log file missing: %v", err)
	}
	line := strings.TrimSpace(string(data))
	for _, want := range []string{
		`"role":"user"`, `"content":"你好 world"`,
		`"platform_msg_id":"om_123"`,
		`"ts":"2026-12-29T10:30:00`,
	} {
		if !strings.Contains(line, want) {
			t.Errorf("chat log line %q missing %q", line, want)
		}
	}
	// second append same day → same file, two lines
	entry2 := entry
	entry2.Role = "assistant"
	entry2.Timestamp = entry.Timestamp.Add(time.Minute)
	appendChatLogLine(chats, "feishu-oc_abc", entry2)
	data2, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("chat log file missing after second append: %v", err)
	}
	if got := strings.Count(string(data2), "\n"); got != 2 {
		t.Errorf("expected 2 lines, got %d", got)
	}
}

func TestAppendChatLogLineAttachments(t *testing.T) {
	dir := t.TempDir()
	entry := HistoryEntry{
		Role:          "user",
		Content:       "看下这个",
		Timestamp:     time.Date(2026, 12, 29, 11, 0, 0, 0, time.Local),
		PlatformMsgID: "om_9",
		Attachments:   []string{"report.pdf", "image:shot.png", "audio:audio/mp4"},
	}
	appendChatLogLine(dir, "feishu-oc_abc", entry)
	path := filepath.Join(dir, "feishu-oc_abc", "2026-12-29.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("chat log missing: %v", err)
	}
	line := strings.TrimSpace(string(data))
	for _, want := range []string{
		`"attachments":["report.pdf","image:shot.png","audio:audio/mp4"]`,
		`"platform_msg_id":"om_9"`,
	} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q missing %q", line, want)
		}
	}
	// outbound-style entry: synthetic send has no platform message ID —
	// the field must be omitted, not written as ""
	outbound := HistoryEntry{Role: "assistant", Content: "",
		Timestamp:   time.Date(2026, 12, 29, 11, 2, 0, 0, time.Local),
		Attachments: []string{"aaa.txt"}}
	appendChatLogLine(dir, "feishu-oc_abc", outbound)

	// no-attachments entry stays byte-identical to the pre-field shape
	plain := HistoryEntry{Role: "assistant", Content: "hi",
		Timestamp: time.Date(2026, 12, 29, 11, 1, 0, 0, time.Local)}
	appendChatLogLine(dir, "feishu-oc_abc", plain)
	all := mustReadChatLog(t, path)
	lns := strings.Split(strings.TrimSpace(string(all)), "\n")
	if len(lns) != 3 {
		t.Fatalf("want 3 lines, got %d", len(lns))
	}
	for idx, ln := range lns {
		// Parse authority: a malformed line (e.g. missing "}") fails here,
		// not in a substring check that keeps passing broken output.
		var parsed struct {
			TS          string   `json:"ts"`
			Role        string   `json:"role"`
			Content     string   `json:"content"`
			PlatformMsg string   `json:"platform_msg_id"`
			Attachments []string `json:"attachments"`
		}
		if err := json.Unmarshal([]byte(ln), &parsed); err != nil {
			t.Fatalf("line %d is not valid JSON: %v\nline: %s", idx, err, ln)
		}
		if idx == 0 {
			if parsed.PlatformMsg != "om_9" {
				t.Errorf("line 0 platform_msg_id = %q, want om_9", parsed.PlatformMsg)
			}
			if len(parsed.Attachments) != 3 {
				t.Errorf("line 0 attachments = %v, want 3", parsed.Attachments)
			}
		}
		if idx == 1 {
			// outbound line (second write): platform_msg_id omitted entirely
			// (not ""), attachments carried.
			if strings.Contains(ln, "platform_msg_id") {
				t.Errorf("outbound line must omit platform_msg_id: %q", ln)
			}
			if len(parsed.Attachments) != 1 || parsed.Attachments[0] != "aaa.txt" {
				t.Errorf("outbound attachments = %v, want [aaa.txt]", parsed.Attachments)
			}
		}
	}
}

func mustReadChatLog(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read chat log: %v", err)
	}
	return data
}

func TestDockerChatDirName(t *testing.T) {
	cases := []struct {
		key  string
		want string
	}{
		{"feishu:oc_5279:ou_a", "oc_5279"},
		{"feishu:oc_shared", "oc_shared"},
	}
	for _, c := range cases {
		if got := dockerChatDirName(c.key); got != c.want {
			t.Errorf("dockerChatDirName(%q) = %q, want %q", c.key, got, c.want)
		}
	}
}

func TestFindPluginSkillDirs(t *testing.T) {
	root := t.TempDir()
	// <root>/plugins/a/skills, nested deeper, plus a random dir
	for _, d := range []string{
		filepath.Join(root, "plugins", "a", "skills"),
		filepath.Join(root, "plugins", "b", "c", "skills"),
		filepath.Join(root, "plugins", "b", "c", "references"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	got := findPluginSkillDirs(filepath.Join(root, "plugins"))
	want := map[string]bool{
		filepath.Join(root, "plugins", "a", "skills"):      true,
		filepath.Join(root, "plugins", "b", "c", "skills"): true,
	}
	if len(got) != len(want) {
		t.Fatalf("findPluginSkillDirs = %v, want %d dirs", got, len(want))
	}
	for _, g := range got {
		if !want[g] {
			t.Errorf("unexpected dir %q", g)
		}
	}
}

func TestReapOnceStopsIdleContainer(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "bots", "proj", "users", "ou_a", "home"), 0o755)
	os.MkdirAll(filepath.Join(root, "bots", "proj", "users", "ou_a", "workspace"), 0o755)
	fr := &recordingDockerRunner{}
	rt := NewContainerRuntime(DockerConfig{Enabled: true, Image: "img", IdleStopMins: 2, DataRoot: root}, root, fr)
	scope, ok := ScopeFromSessionKey("proj", "feishu:oc_a:ou_a")
	if !ok {
		t.Fatal("scope derivation failed")
	}
	name, err := rt.EnsureRunning(context.Background(), scope)
	if err != nil || name == "" {
		t.Fatalf("ensure failed: %v %q", err, name)
	}
	// backdate lastActivity past the 2-minute deadline
	st := rt.stateFor("proj", "feishu:oc_a:ou_a")
	st.mu.Lock()
	st.lastActivity = time.Now().Add(-3 * time.Minute)
	st.mu.Unlock()
	// busyChecker nil → local busy=false
	rt.reapOnce(context.Background())
	found := false
	for _, c := range fr.calls {
		if len(c) >= 2 && c[0] == "stop" {
			found = true
		}
	}
	if !found {
		t.Errorf("reapOnce did not stop the idle container; calls=%v", fr.calls)
	}
}
