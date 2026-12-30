# cc-connect Docker 用户隔离 —— 设计 + 部署说明（唯一文档）

docker 隔离开启的飞书机器人的设计与部署文档。源码即本仓库；
部署目录（持有编译产物 config、轮转日志、容器 bind mount 数据，
如 `~/cc-connect-docker/`）按第六节运维。macOS + Docker Desktop
为本部署的实际形态（Linux 同样适用，注意 virtiofs 相关条目仅 macOS）。
原设计/部署文档（docs/plans/docker-user-isolation*.md）已并入本文并删除。

## 一、隔离设计（原则）

1. **一个 Bot + 一个 Platform + 一个 User = 一个独立 Docker 容器**；
   容器长驻，空闲 `idle_stop_mins` 分钟后停止，**绝不删除**，删后可完整重建
2. 同一 Bot 的用户共享公共配置（`<bot>/claude/`，只读挂载），不共享执行环境
3. 不同 Bot 的容器、用户数据、公共配置互相隔离
4. **fail-closed**：隔离配置生效时 ensure 失败 → 该轮报错，**绝不回退宿主机
   root 执行**（会看到所有租户数据，安全边界）
5. 容器身份确定性命名：`cc-<project>-<platform>-<userOpenID>`——daemon
   重启无需注册表即可找回同一容器；共享会话（`platform:chatID`）落到
   chat 级身份，仍隔离只是按会话共享
6. 活动语义：只有真实用户消息刷新空闲计时（agent 输出/心跳/工具不刷新）
   - docker busy 判定：**最后真实用户消息在 idle 窗口内**即 busy（回合紧随消息，
     保护该回合）；窗口外闲 → reaper 停容器（会话记录持久在 `home/.claude`，下条消息
     resume）。按"进程存活"判 busy 会把常驻 claude 进程永判 busy → 容器永不回收

## 二、构建运行时镜像（一次性）

```bash
docker build -f deploy/docker/Dockerfile -t cc-connect-runtime:local deploy/docker/
```

镜像内容：Claude Code CLI + cc-connect CLI（agent 出站附件用）+ 非 root
`agent` 用户（UID 10000，无 sudo）。升级 agent 版本改 Dockerfile 版本号重建。

## 三、数据布局（首次消息时自动创建，用户目录 chown 10000:10000）

```
<data_root>/docker/bots/<bot>/
├── claude/            # Bot 级公共配置（只读挂载 /bot/claude）
│   ├── CLAUDE.md      # Bot 身份/规则 → 引擎读入系统提示词
│   ├── skills/        # Bot 级技能（web /skills 可见；见第五节）
│   └── plugins/       # Bot 级插件（同）
└── users/<userOpenID>/
    ├── home/          # 用户 HOME（挂 /home/agent；.claude 会话跨重启持久）
    ├── workspace/     # 用户工作区（挂 /workspace，agent cwd；附件暂存 .cc-connect/attachments/）
    ├── logs/          # 容器日志 session-YYYYMMDD.log（仅 docker 模式落盘）
    └── chats/         # 聊天记录导出（见第四节）
```

挂载契约：

| 宿主路径 | 容器内 | 权限 |
|---|---|---|
| `<user>/home` | `/home/agent` | rw（chown 10000:10000） |
| `<user>/workspace` | `/workspace` | rw（agent cwd + 附件暂存） |
| `<bot>/claude` | `/bot/claude` | ro（Bot 公共配置） |
| `<data_dir>/run/api.sock` | `/tmp/cc-connect/run/api.sock` | rw socket（出站发送） |
| `<data_dir>/agent-prompts` | `/cc-connect-data/agent-prompts` | ro（系统提示词） |

无全局认证挂载：凭据经 `-e` 环境变量转发（ANTHROPIC_API_KEY 等）。

## 四、聊天记录导出（chats/）

docker 隔离用户的记录双写进 `<user>/chats/<chat名>/<YYYY-MM-DD>.jsonl`——纯
daemon 侧直写（容器不挂 chats、不感知），与容器生命周期解耦。

- 每行：`{"ts","role","content"[,"platform_msg_id"][,"attachments":[...]]}`
  （出站行省略 platform_msg_id：机器人发送是合成消息，无平台 ID）
- attachments：入站文件名 / `image:<名>` / `audio:<mime>`；出站 =
  `cc-connect send --file` 成功发送的文件名（直写 JSONL，不污染会话历史）
- chat 目录名剥平台前缀（`feishu:oc_xxx` → `oc_xxx`）；thread 会话共享其
  所属 chat 的目录
- concurrent 文件写按路径加锁；隔离开关时跳过

## 五、Bot 级技能/插件（bots/<bot>/claude/）

与容器内用户级 `~/.claude/skills` 并列加载：

- 发现：`SkillDirs()` 把 `BotConfigDir/skills` 与插件技能根注入注册表
  （/skills 指令、web 管理界面可见）；**启动期预载**（`EnableDockerIsolation`
  默认化 DataRoot 后下发），列举**与会话活跃度无关**
- 装载：会话 spawn 时 `--plugin-dir <BotConfigDir>/plugins` 传给容器内
  claude（与发现路径一致）
- 插件技能根**列举时实时刷新**（新建插件无需重启 daemon）
- 技能文件必须 `<skills>/<技能名>/SKILL.md` 布局（扁平 .md 不被发现）
- 注意：`[projects.docker] data_root` 未设时按 `<data_dir>/docker` 默认化，
  代码对齐（与 runtime 一致）——曾两度因顺序问题（赋值在默认化前）拼出
  相对路径、枚举为空

## 六、日常运维（macOS + Docker Desktop 实录）

### web 后台创建/启用 docker 项目

web 后台「项目 → 新增项目」表单含**「启用 Docker 隔离」**勾选：

- 勾选后保存即写入 config.toml 的 `[projects.docker]` 段，默认值即标准
  部署配置：`image = "cc-connect-runtime:local"`、`idle_stop_mins = 300`、
  `memory = "512m"`、`cpus = "0.5"`
- 不勾选（默认关闭）时零值不落任何字段，TOML 保持干净
- 保存后 `restart_required: true`——需重启/重载 daemon 才生效
- 前提：宿主机已构建 `cc-connect-runtime:local` 镜像（第二节）；否则
  启动 preflight 报 `image not present` 拒绝启动

不勾选则新建非 docker 项目；隔离只能这样或手改 config.toml 两种方式开启。

### 启动与入口

### 启动与入口

部署目录（本文例子 `~/cc-connect-docker/`，下称 `$DEPLOY`）持有一个
`run.sh` 统一入口（杀旧实例 → go build → 带 `CC_LOG_FILE` 启动，
日志轮转 10MB×3）：

```bash
bash $DEPLOY/run.sh
```

run.sh 细节（macOS）：TERM/KILL 清理旧实例 → `go build -o cc-connect-docker`
→ 带 `CC_LOG_FILE` 启动（日志落部署目录）。

首次环境准备（macOS）：`brew install node && make -C <源码目录> web`
（web UI 编译时嵌入：dist 为空则 `/` 404，改前端必须先 make web 再跑
run.sh）。

端口：9830 管理 API + Web UI（API 在 `/api/v1/`，Bearer token）；9812 bridge。

### 容器内 send 通路（原理）

agent 的 `cc-connect send` 走 Unix socket（非 TCP）：

1. daemon 启动把 socket chmod 0666（检测到 docker 隔离自动放宽）
2. 容器创建挂宿主 socket **文件**到 `/tmp/cc-connect/run/api.sock` 后，
   daemon 以 root `docker exec chmod 0666` 归一化——macOS Docker Desktop
   的 virtiofs 层把 socket 显示为 root:root 0640，非 root agent UID 连接
   EACCES（实测 root chmod 写穿 virtiofs 有效）
3. 会话启动注入 `CC_DATA_DIR=/tmp/cc-connect`，CLI 默认解析命中挂载点

**daemon 重启自愈**：文件 bind mount 绑定 inode，重启重建 socket（新
inode）→ 存量容器 send 报 connection refused。启动期 purge 自动处理：按
`cc-connect.scope` label + 项目前缀清空本项目存量容器（容器一次性、状态
全在 bind mount，rm 不丢数据），下一条消息重建。**无需人工删容器**。（曾试
改挂目录规避 inode 问题——virtiofs 对目录挂载的 unix socket 重解析断连，
已回退。）

## 七、关键配置约束

- `data_dir` 必须绝对路径（相对路径随启动 CWD 漂移 → 重启后容器 bind
  mount 死链；绝对路径后任何方式重启都不用动容器）
- `work_dir` 仅 agent 创建校验用（docker 模式运行时 cwd 是容器 `/workspace`）
- `idle_stop_mins` **可热加载**：改 `[projects.docker] idle_stop_mins` +
  `/api/v1/reload` 即生效，无需重启 daemon（reapOnce 每 tick 读新值）；
  tick 间隔仍是启动时算的（容忍一个 interval 的陈旧）
- `data_dir` 是顶层键，写进 `[log]` 段会被忽略
- docker 隔离与 `mode = "multi-workspace"` 不兼容（校验拒绝）
- 仅 claudecode agent 支持 docker 隔离；其它 agent fail-closed 报错

### macOS 注意事项

- `pgrep -x <名字>` 对本二进制无效（进程名 17 字符超 macOS 15 字符 comm
  截断上限，run.sh 用 `pgrep -f "<bin> --config"`）
- `pkill -x -TERM` 语法错误（macOS 要求 `pkill -TERM`），run.sh 用
  `kill -TERM <pids>`

## 八、排错速查

| 症状 | 原因 | 处理 |
|---|---|---|
| `/` 404 | web 未嵌入（dist 为空时构建） | `make web` 后重跑 run.sh |
| "socket not found" (容器内) | data_dir 相对路径随 CWD 漂移 | 改绝对路径，删容器重建一次 |
| "connection refused" (容器内) | 启动期 purge 已消除；若仍出现（label 缺失的远古容器） | `docker rm -f <容器>` 后等下一条消息 |
| "Use --force to kill…" | 旧实例没被杀掉，锁文件残留 | 手动 kill PID + 删 `.config.toml.lock` |
| send 报 "no active session" | CLI 没带 `CC_SESSION_KEY` | 会话内自动带；手动调试需注入 |
| web /skills 看不到 bot 技能 | 技能文件非 `<skills>/<名>/SKILL.md` 布局 | 改布局 |
| `docker preflight: image not present` | 没构建镜像或 tag 不符 | `docker build`（第二节） |
| Web 主题是白的 | 默认 system 主题跟随系统外观 | 设置 → 外观 → Dark |

### 运行期操作

```bash
docker ps --filter 'label=cc-connect.scope'          # 查看容器
docker exec -it -u 10000:10000 cc-<project>-<plat>-<uid> bash  # 进容器
docker stop cc-<project>-<plat>-<uid>                  # 停用（数据全在宿主机）
tar czf backup.tar.gz <data_root>/docker/bots/<bot>/users/<uid>/   # 备份
```

### 验证

```bash
CC_DOCKER_E2E=1 go test ./core -run TestDockerE2E -v   # 真实 Docker E2E
docker ps --filter 'label=cc-connect.scope'             # 双用户 → 两个容器
```
