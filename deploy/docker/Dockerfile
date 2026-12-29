# cc-connect 每用户 agent 运行时镜像。
#
# 该镜像在每用户容器内运行 Claude Code（及其它 CLI agent）；宿主机上的
# cc-connect daemon 通过 `docker exec` 在此 spawn agent。daemon 本身
# 从不进入容器。
#
# 构建：
#   docker build -f deploy/docker/Dockerfile -t cc-connect-runtime:local deploy/docker/

FROM docker.io/library/node:20-bookworm-slim

ENV DEBIAN_FRONTEND=noninteractive

# agent 需要的工具：git 做仓库工作、ca-certificates 供 HTTPS provider、jq
# 做入口健全性检查。无 sudo、无 docker CLI——容器是执行沙箱而非
# 管理端点，docker-in-docker 会扩大攻击面。
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
         ca-certificates git jq curl \
    && rm -rf /var/lib/apt/lists/*

# Claude Code CLI（固定版本保证构建可复现）。
RUN npm install --global --no-audit --no-fund @anthropic-ai/claude-code@2.1.354
# cc-connect CLI：agent 用 `cc-connect send` 发出站附件（见
# cc-connect-system.md）。经 CC_DATA_DIR（引擎注入）解析 daemon API socket。
RUN npm install --global --no-audit --no-fund cc-connect@1.5.5

# 非 root agent 身份（高 UID 避免与系统用户冲突，如 1000 的 node 用户）。
# daemon 总是以该 UID 经 `docker exec -u` 执行，镜像内无密码 sudo。
RUN useradd --create-home --uid 10000 --user-group --shell /bin/bash agent

# 宿主机 bind mount 落点（daemon 在建容器时添加）：
#   /home/agent      每用户 HOME — rw（Claude 会话状态、~/.claude）
#   /workspace        每用户工作区 — rw（agent cwd、暂存附件）
#   /bot/claude      每 bot 公共配置 — ro（CLAUDE.md、skills/、plugins/；
#                     引擎在 /new 把 skills/plugins 播种进用户 home）
#   run/api.sock     daemon API socket bind mount——容器侧在
#                     /tmp/cc-connect-<hash>/run/api.sock（容器 /root 是
#                     镜像自己的 0700、不可穿越）；cc-connect CLI 经此达
#                     daemon 发出站附件
#
# 凭据经转发的 -e 环境变量跨越
#（ANTHROPIC_API_KEY / ANTHROPIC_BASE_URL 经 extraEnv allowlist）。
#   /cc-connect-data  引擎 agent-prompts — ro（系统提示词文件）
ENV HOME=/home/agent \
    PATH=/usr/local/bin:/usr/bin:/bin

WORKDIR /home/agent

# agent 二进制缺失时快速失败（如基础镜像漂移）。
HEALTHCHECK --interval=1h --timeout=10s --retries=3 \
  CMD ["/usr/bin/jq", "-e", ".\"claude-code\".\"version\" == \"2.1.354\"", "/usr/local/lib/node_modules/@anthropic-ai/claude-code/package.json"] || exit 1

ENTRYPOINT []
