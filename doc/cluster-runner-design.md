# AI 数字员工（dsh）横向扩展设计 —— 控制面 + 无状态 runner 拆分

> 状态：设计草案，待评审。
> 目标：把「跑 DSH SDK 子进程」这个重活从单实例中拆出，做成可水平扩容、**每任务独立子进程**的 runner；控制面保持单实例（轻量、唯一 SQLite 写者）。
> 参照：`/home/rd/workspace/dp-agt/doc/cluster-runner-design.md`（TS 版已落地同构方案，本设计为 Go 版等价改造，并按 dsh 的 SDK 特性做了裁剪）。

---

## 1. 背景与结论

### 1.1 现状（单实例）

`dp-agt-dsh` 当前是单进程单实例：

- 队列状态全在内存：`internal/engine/queue.go` 的 `pending []*QueueItem`、`running int`（`queue.go:36-59`）。
- SDK 执行与调度同进程：`processItem` 直接 `ensureDSH()` → `harness.NewClient(...).Start()`，通过 **stdio JSON-RPC** 拉起本机 DSH 子进程（`queue.go:371`、`client.go:156`）。
- SSE 事件总线 `sseSubs` 是进程内 map（`queue.go:599-602`）。
- 会话工作目录在本机磁盘 `runtime/tasks/<sessionID>`（`queue.go:357`、`config.go:148`）。
- 部署侧只有一个二进制、一个容器（`Dockerfile`、`deploy.sh`）。

瓶颈集中在「执行 DSH SDK」这一层，调度/管理很轻。因此拆分方向与 dp-agt 一致：**控制面（调度/管理）+ 无状态 runner（执行）**。

### 1.2 DSH SDK 的关键事实（决定本设计的边界）

本设计与 dp-agt 最大的不同来自 DSH SDK 的进程模型与持久化模型：

| 维度 | dp-agt（Claude Agent SDK） | dp-agt-dsh（DSH SDK） | 对本设计的影响 |
|------|---------------------------|----------------------|----------------|
| SDK 进程模型 | 每任务独立子进程 | 单 `harness.Client` = 一个 stdio JSON-RPC 子进程，内部多 session（`session/new`/`session/resume`/`session/cancel`） | 隔离粒度可以选「每任务独立 Client」或「每 runner 共享 Client」。**本设计采用前者**（见 §1.3 决策） |
| 会话历史落盘 | `claude-config/projects/.../*.jsonl` | DSH 子进程自己写 `<DSH_HOME>/sessions/<转义cwd>/<sid>/session.v4.jsonl.zstd`（zstd 压缩 NDJSON，完整消息流）+ `storages/session_projcache/sessions/<sid>.json`（仅投影缓存，无消息流）（实测确认） | 只要 runner 侧 `DSH_HOME` 落在本地持久化目录，会话历史天然就在 runner 磁盘上 |
| 会话历史读取 | SDK `getSessionMessages()` | **`session/load` / `session/list` / `session/delete` RPC 均未实现**（runtime 0.0.1 实测返回 `unknown ... runtime method`）；但磁盘 `session.v4.jsonl.zstd` 就是完整历史，zstd 解压即可读 | runner 直接解压本地 zstd 读回历史，供控制面会话记录使用（比走 RPC 更直接，且无需额外子进程） |
| 取消 | `AbortController` + 强杀进程树 | `session/cancel` 通知（`client.go:370`） | 取消走协议内 `session/cancel`，无需强杀进程树 |
| 机密注入 | `RunRequest.env` | `Client.SetExtraEnv` + `Start()` 时拼 DSH env（`client.go:104-152`） | 每任务独立 Client 时，按任务注入 env，互不串扰 |

### 1.3 决策（按用户要求）

1. **runner 采用「每任务独立 DSH 子进程」**（Client 池化/直启，不用单共享进程），换取任务间强隔离：
   - 一个任务一个 `harness.Client`，跑完即 `Close()` 回收子进程。
   - 单个任务卡死（DSH 内部阻塞、模型调用挂起）不会影响同 runner 的其他任务；取消/超时可只作用于该任务自己的子进程。
   - 代价是每任务一次子进程冷启动。这个代价**可接受**：DSH 是常驻可复用的运行时，启动成本相比 LLM 调用本身可忽略；后续需要降冷启动再引入 Client 池（预启动 + 借还 + 归还检测），阶段 1 先做「每任务一进程」的正确性。

2. **会话历史在 runner 侧磁盘落盘**，控制面不再把 `sdk_traces` 当作唯一历史源：
   - 每个 runner 的 `DSH_HOME` 落在本机持久化目录（`RUNTIME_DIR/dsh-home`，可选挂载），DSH 子进程的 session transcript 随写随落盘。
   - runner 新增 `GET /session/:sid/messages`，内部**解压本地 `session.v4.jsonl.zstd` 读回历史**（不依赖 SDK RPC），回传给控制面。
   - 控制面 `sdk_traces` 保留（用于 timeline / trace / 回放，仍是「任务级事件快照」），但「会话消息历史」改为按 `sessions.runner_id` 转发到 runner 读取，与 dp-agt 的会话读代理对齐。

### 1.4 范围（阶段 1）

- 控制面单实例（不做 HA）；runner 无状态业务逻辑、但**会话历史有本地持久化**，可水平扩容。
- 静态 runner 列表（写进 `cfg.yml`），控制面启动时同步进 `runners` 表 + 心跳探测 `up/down`。
- 不上 Postgres / Redis / 共享文件系统。

---

## 2. 目标架构

```
                      ┌────────── LB / 反向代理（终止 TLS）──────────┐
                      │                                              │
       外部系统 ──▶  POST /api/v1/*（Bearer / X-Api-Key 鉴权）        │
       管理员   ──▶  /admin（Web 后台 + SSE 实时流）                  │
                      └───────────────────┬──────────────────────────┘
                                          │
                           ┌──────────────▼──────────────┐
                           │   控制面（单实例，改造现有    │
                           │   dp-agt-dsh）              │
                           │  · HTTP 路由 / 鉴权          │
                           │  · SQLite（唯一写者）        │
                           │  · prompts / memory / config │
                           │  · 队列 + linkid 串行         │
                           │  · prompt 渲染 / buildEnv    │
                           │  · runner 注册 / 选路 / 心跳  │
                           │  · sse-bus（不变）           │
                           └──────┬──────────────┬───────┘
                    HTTP(NDJSON) 派发     │ 会话历史读 / 文件浏览 / 删除 代理
                 ┌─────────────────┐  ┌────▼────────────────────────┐
                 │  runner #1      │  │  runner #2  …               │
                 │  · 每任务一个    │  │  （按需扩容）                 │
                 │    DSH 子进程    │  └─────────────────────────────┘
                 │  · 本地 workdir  │
                 │  · 本地 DSH_HOME │
                 │    (会话历史落盘)│
                 └─────────────────┘
```

**核心原则**

1. **runner 业务无状态、无配置、无密钥**：不读 SQLite、不读 `secrets.key`、不读 `prompts/`、不读 `data/memory/`、不读 `prompt_config`。所有输入由控制面在派发请求里一次性下发。
2. **runner 会话历史本地持久化**：`DSH_HOME` 落在 runner 本地 `RUNTIME_DIR/dsh-home`（可选挂载以跨重启保留）；workdir 在 `RUNTIME_DIR/tasks`。
3. **控制面是唯一写库者**：SQLite 单写者；`Queue` / `sse-bus` 内存态继续当作权威。
4. **linkid 亲和**：同一 `linkid` 永远路由到同一台 runner（`sessions.runner_id` 记住），保证 session 历史与 workdir 在同一台 runner 本地。
5. **每任务独立 DSH 子进程**：runner 收到 `/run` 后为每个 task 新建 `harness.Client`，跑完回收；隔离故障与取消。

---

## 3. 数据模型改动（全部在控制面 SQLite）

### 3.1 新增 `runners` 表

```sql
CREATE TABLE IF NOT EXISTS runners (
  id               TEXT PRIMARY KEY,      -- uuid，控制面启动时稳定生成
  name             TEXT NOT NULL UNIQUE,  -- runner-1
  addr             TEXT NOT NULL,         -- https://runner-1:31001
  capacity         INTEGER NOT NULL DEFAULT 5,
  status           TEXT NOT NULL DEFAULT 'up',  -- up | down
  last_heartbeat_ts INTEGER,
  created_at       TEXT,
  updated_at       TEXT
);
```

### 3.2 `sessions` 表新增 `runner_id`

```sql
ALTER TABLE sessions ADD COLUMN runner_id TEXT;
```

- 新建 session 时写入；复用 session 时据此选路。
- 语义：该 `linkid` 的 session 历史与工作目录在哪个 runner 本地磁盘上。

### 3.3 `task_logs` 表新增 `runner_id`（可观测性，建议）

```sql
ALTER TABLE task_logs ADD COLUMN runner_id TEXT;
```

### 3.4 runner 注册（阶段 1 静态列表）

```yaml
runner:
  token: ${RUNNER_TOKEN}          # 控制面↔runner 认证，仅环境变量，绝不写死
  heartbeat_ms: 5000
  connect_timeout_ms: 5000
  request_timeout_ms: 15000
  addresses:
    - name: runner-1
      addr: https://runner-1:31001
      capacity: 5
    - name: runner-2
      addr: https://runner-2:31002
      capacity: 5
```

- 控制面启动时 `INSERT OR REPLACE` 到 `runners` 表，再通过心跳探测 `up/down`。
- **扩容正确姿势**：改 compose 加 runner 容器 + 改 `cfg.yml` 的 `runner.addresses` + **重启控制面**。
- `runner.addresses` 为空时，`dispatcher` 退化为「本进程执行」（兼容老单实例部署，一键回滚）。

---

## 4. 控制面 ↔ runner 派发协议

### 4.1 认证与传输

- 每个请求头带 `Authorization: Bearer <RUNNER_TOKEN>`，runner 用 `subtle.ConstantTimeCompare`（哈希后）校验，与现有 `APITokenMiddleware` 同款手法。
- runner 端口**只在内网暴露**，不进 LB、不对公网。复用 HTTPS 自签证书；控制面作为客户端请求 runner 时 `InsecureSkipVerify: true`（与 TS 版 `rejectUnauthorized:false` 同义），或换内网 CA 证书。
- 派发请求携带机密（`DP_*` 业务变量、网关 token），**必须**走内网 + token，runner 侧约定：env **只进 DSH 子进程，不写文件、不打日志**。

### 4.2 主派发接口 `POST /run`（长连接，NDJSON 回传）

**请求体 `RunRequest`**

```json
{
  "task_id": "550e8400-e29b-41d4-a716-446655440000",
  "linkid": "doc_001",
  "prompt": "渲染后的提示词全文",
  "claude_md": "完整 CLAUDE.md 内容（新 session 时非空；resume 时为可选）",
  "resume_session_id": "s-...（或空）",
  "workdir_hint": "runner 本地会话工作目录名（= sanitize(session_id)，控制面算好）",
  "sdk_options": {
    "model": "deepseek-v4-pro",
    "timeout_ms": 300000,
    "disable_nonessential_traffic": true
  },
  "env": {
    "DEEPSEEK_BASE_URL": "...",
    "DEEPSEEK_API_KEY": "...",
    "DP_DOC_FILE_URL_AUTH": "...",
    "FILE_URL_AUTH": "..."
  }
}
```

> ⚠️ **环境变量命名约束（DSH SDK 行为）**：DSH 给 Agent 的 Bash 工具派生子进程前，
> 会按 `SENSITIVE_ENV_PATTERN = /KEY|PASSWORD|SECRET|TOKEN/i` 清洗父进程环境变量，
> **变量名任意位置**命中这些子串（大小写不敏感）的变量会被整条丢弃（见 SDK 源码
> `packages/subprocess/subprocess/src/index.ts` 的 `scrubbedParentEnv()`）。
> 因此 `FILE_URL_TOKEN`、`DOC_AUDIT_TOKEN`、`CALLBACK_TOKEN`、`DP_*_TOKEN` 这类名字
> 都无法在 Agent 的 Bash 里读到，业务 token 必须改用 `*_AUTH` / `*_BEARER` / `*_CREDENTIAL`
> 等不含敏感子串的名字；`*_URL` / `*_API` 等名字不受影响。

字段来源（都在控制面算好）：

| 字段 | 来源 |
|------|------|
| `prompt` | `RenderPrompt(...)`（`prompt.go`，不变） |
| `claude_md` | `BuildClaudeMd` 的产出（当前 `BuildTaskDir` 会写盘；拆开后改为返回内容，见 §6.1） |
| `env` | `BuildBusinessEnv(s.GetAllConfigPlain())` + LLM 认证/地址（当前在 `harness.Client.Start` 里拼装） |
| `sdk_options` | `cfg.llm` 里 SDK 需要的几个字段 |
| `resume_session_id` | `store.GetSessionByLinkid(linkid)` |
| `workdir_hint` | `engine.SanitizeDirName(sessionID)` |

**响应（NDJSON，每行一个 JSON 对象）**

```
{"type":"session","session_id":"s-..."}          ← 首次确定 session_id 后回传
{"type":"msg","notification":{...}}              ← 原始 DSH notification，逐条回传（喂 SSE）
{"type":"result","result":{...}}                 ← 最终结果
```

`result` 形状（对齐 `harness.RunResult`，补充取消标记）：

```json
{
  "success": true,
  "session_id": "s-...",
  "final_response": "...",
  "finish_reason": "end_turn",
  "events": "[...]",                      // 全量 SDK 事件（session.event 的 type/data/time）
  "error_message": "",
  "duration_ms": 12345,
  "cancelled": false
}
```

> 控制面在收到 `result` 帧后仍需自己 `json.Marshal(result.Events)` 落 `sdk_traces`（沿用现有逻辑）；runner 回传结构化数组即可，控制面统一落库。

### 4.3 取消接口 `POST /cancel`

```
POST /cancel
{ "task_id": "..." }
```

- runner 内部：`active.get(task_id)` → 该任务自己的 `Client.CancelSession(session_id)`（协议内取消，作用于该任务的独立子进程）。
- 不关闭派发长连接，让 runner 仍能通过原连接回传 `result`（`cancelled:true`），控制面忠实落库。
- 兜底：若控制面拿不到 runner（网络断/runner 已死），直接 abort 本机派发连接并自行标记 `cancelled`。

### 4.4 心跳接口 `GET /status`

```
GET /status
→ { "capacity": 5, "running_count": 2, "uptime_ms": 123456 }
```

控制面定时轮询，更新 `runners.status` 与 `last_heartbeat_ts`。

### 4.5 会话历史读取 / 文件浏览 / 删除代理接口

会话历史已迁到 runner 本地（§1.3 决策 2），因此控制面不再只读本地 SQLite：

| 控制面现有路由 | 转发到 runner | 说明 |
|----------------|---------------|------|
| `GET /admin/sessions/:sid/messages` | `GET /session/:sid/messages` | 读会话全量历史（runner 解压本地 `session.v4.jsonl.zstd` 回传） |
| `GET /admin/sessions/:sid/files` | `GET /session/:sid/files` | 列目录（runner 本地 workdir） |
| `GET /admin/sessions/:sid/file-content?path=` | `GET /session/:sid/file-content?path=` | 读文件 |
| `GET /admin/sessions/:sid/file-download?path=` | `GET /session/:sid/file-download?path=` | 流式下载 |
| `DELETE /admin/sessions/:sid` | `DELETE /session/:sid` | 取消该 linkid 任务 + 删 workdir + 删 DSH 会话历史 |

runner 侧接口逻辑从现有 `admin.go` 原样搬（`sessionWorkDir`、防路径穿越 `safeWorkPath`、`isTextFile`），只是 `workdir` 根换成 runner 本地 `RUNTIME_DIR/tasks`；`/session/:sid/messages` 解压本地 `session.v4.jsonl.zstd` 读回（见 §6.5）。

> `sdk_traces` 仍保留并继续写入，作为「任务级事件快照」服务 timeline/trace/回放；`/admin/sessions/:sid/messages` 的「会话消息历史」语义改为以 runner 磁盘 zstd 历史为准，二者职责分离。

---

## 5. 控制面逻辑

### 5.1 runner 选路（新增 `internal/runner/dispatcher.go`）

```
selectRunner(linkid, preferredRunnerId):
  1. s = store.GetSessionByLinkid(linkid)
     if s != nil 且 s.runner_id 对应 runner status=='up' 且有空位:
         return 该 runner            // session 亲和
  2. 否则选 status=='up' 且 running_count 最小的 runner（并列 round-robin）
  3. 无可用 runner → 任务挂起 / 503
```

- 控制面内存维护 `map[runnerId]assigned`（派发 +1、收尾 -1），心跳回传的 `running_count` 作校准。
- 全局闸门仍是 `sys.max_concurrent_tasks`（总在跑）与 `sys.max_pending_tasks`（总排队）；runner 自身 `capacity` 是第二道闸门，`/run` 满时 runner 回 503，控制面换一台。

### 5.2 任务生命周期（重写 `processItem`）

保留 `processItem` 骨架，把「本地 `ensureDSH + ds.Run`」替换为「HTTP 派发 + 流式回传处理」：

```
processing 状态落库（不变）
→ 磁盘读模板 + renderPrompt（不变）
→ buildClaudeMd 内容 + buildEnv（控制面算好，不再写本地盘）
→ 查 resumeSessionId（不变）
→ selectRunner(linkid)
→ POST /run（长连接）
→ 逐行解析 NDJSON：
     frame.type == 'session' → store.UpsertSession(sid, linkid, runnerId)；更新 task.session_id
     frame.type == 'msg'     → PublishStream(sid, note)（喂现有 sse-bus）
     frame.type == 'result'  → 进入现有成功/失败/取消收尾逻辑
→ HTTP 异常 / 连接中途断开 → 按现有 catch 分支落 failed（必要时重试，见 §5.4）
```

### 5.3 滑动超时与取消归属

| 机制 | 现状 | 拆分后 |
|------|------|--------|
| SDK 调用取消 | `ds.CancelSession`（协议内，`client.go:370`） | **留在 runner**：作用于该任务自己的独立 `Client` |
| 取消入口 | 控制面 `Queue.CancelTask` 调 `ds.CancelSession` | 控制面调 runner `POST /cancel` |

dsh 当前没有「滑动超时/看门狗」机制（`llm.timeout_ms` 仅在 config 里未使用）。阶段 1 不新增看门狗；SDK 自身的 `timeout_ms` 交给子进程自行处理。若后续需要「连续无消息即中断」，在控制面派发循环里加滑动超时（abort 连接 + 调 `/cancel`），runner 侧无需强杀进程树——**因为每个任务独立子进程，超时可直接 `Client.Close()` 回收该子进程**。

### 5.4 失败重试与 runner 故障

- 派发在收到第一个 `session` 帧**之前**失败（连接拒绝 / runner 挂 / 503 满）→ 视为「还没开始」，换一台 runner 重试一次（新 linkid 安全；resume linkid 若原 runner 已 down，走「降级新建 session」）。
- 收到 `session` 帧**之后**连接中断 → 不重试，落 `failed`（避免同 linkid 双跑）。
- runner 心跳超时 → `status='down'`；不派新任务，但不主动杀已在跑的任务（靠其连接断开兜底）。

### 5.5 控制面重启（`recoverOrphanedTasks` 语义基本不变）

- 控制面退出 → 派发长连接断开 → runner 检测到连接关闭，主动 `CancelSession` + 回收该任务子进程（见 §6.4）。
- 重启后：`pending` 重新入队、`processing` 落 `failed`（与现有 `recoverOrphanedTasks` 一致）；session 保留，下次 resume 仍路由回原 runner（`sessions.runner_id` 还在，且 runner 侧 `DSH_HOME` 持久化使历史仍可读）。

---

## 6. runner 逻辑

### 6.1 职责边界

runner 只做：

- 接收 `RunRequest`，**为每个 task 新建一个 `harness.Client`（独立 DSH 子进程）**，注入 `env`，跑完回收。
- `mkdir workdir`（`RUNTIME_DIR/tasks/<workdir_hint>`）；新 session 时写 `CLAUDE.md`（内容由控制面下发，runner 只落盘）。
- 新 session：`Client.NewSession(workDir)` → 回传 `session` 帧；resume：`Client.ResumeSession`（失败则降级新建，回传新 `session` 帧）。
- `Client.Run(sessionID, prompt, onNotify)`，把每个 notification 逐条编码为 `msg` 帧回传。
- 提供会话历史读取（解压本地 `session.v4.jsonl.zstd`）、文件浏览/下载接口（§4.5）。
- 连接断开时 `CancelSession` + `Close()` 回收子进程 + 清理 `active`。

runner **不**做：鉴权业务、队列、SQLite、prompt 渲染、prompt_config 解密、回调投递。

### 6.2 环境与目录

- `RUNTIME_DIR`（默认 `./runtime`）为 runner 本地根目录：
  - `RUNTIME_DIR/tasks/<workdir_hint>`：任务工作目录（Agent 产物 + `CLAUDE.md`）。
  - `RUNTIME_DIR/dsh-home`：**DSH 会话历史落盘目录**（`DSH_HOME`），可选挂载以跨重启保留。
- runner 为每个任务子进程设置 `DSH_HOME = RUNTIME_DIR/dsh-home`（与当前 `client.go:131-134` 逻辑一致，只是路径改为 runner 本地）。
- `env` 里其余项（`DEEPSEEK_BASE_URL`、`DEEPSEEK_API_KEY`、`DP_*`）按任务注入该任务的子进程，不串扰。

### 6.3 内部结构

```go
type activeTask struct {
    taskID    string
    linkid    string
    sessionID string
    client    *harness.Client   // 本任务独占的 DSH 子进程
    cancelOnce sync.Once
}
var active = sync.Map{} // taskID → *activeTask
```

- `/run` 到达：`active.Len() >= capacity` 则 503；否则新建 `harness.Client`、`Start()`、建项、跑 `Client.Run`。
- `/cancel`：`active.Load(task_id)` → `client.CancelSession(session_id)`（不关连接）。
- 任务结束（正常/异常/取消）：`client.Close()` 回收子进程 + `active.Delete(task_id)`。
- 连接断开：`CancelSession` + `Close()` + `active.Delete`。

### 6.4 连接断开 = 取消

runner 用 `http.ResponseController` / `r.Context().Done()` 监听派发请求关闭：客户端（控制面）断开且任务尚未结束 → `CancelSession` + `Close()` 回收子进程，清理 `active`。这样控制面重启或主动断开时，runner 不留孤儿 DSH 子进程。

### 6.5 会话历史读取（解压本地 zstd）

- runner 新增 `GET /session/:sid/messages`，**不依赖 SDK RPC**，直接定位并解压 `<DSH_HOME>/sessions/<转义cwd>/<sid>/session.v4.jsonl.zstd` 读回全量历史（实测该文件就是完整消息流）。
- 读取路径规则：`session.v4.jsonl.zstd` 的父目录名是 session 创建时 `cwd` 的转义（如 `cwd=/app/runtime/tasks` → `--app-runtime-tasks--`）。runner 侧 session 的 `cwd` 恒为 `RUNTIME_DIR/tasks`（runner 固定），因此读历史时用这个固定 cwd 的转义定位，不依赖控制面下发的 `cwd`。
- 解压读历史**不需要**任何 DSH 子进程存活，纯文件操作（`zstd` 解压 + 逐行 JSON 解析），比走 RPC 更简单、无冷启动。
- `storages/session_projcache/sessions/<sid>.json` 只是投影缓存（title/plan/todos/workingDirectory），**不含消息流**，读历史时忽略它。

---

## 7. 文件级改动清单

### 新增

| 文件 | 内容 |
|------|------|
| `internal/runner/protocol.go` | `RunRequest`、`RunFrame`、`RunResult` 类型与 NDJSON 编解码 |
| `internal/runner/client.go` | 控制面→runner HTTP 客户端：`streamRun`、`cancel`、`status`、会话读/文件代理 |
| `internal/runner/dispatcher.go` | 控制面：runner 注册同步、心跳轮询、`selectRunner`、`assigned` 计数 |
| `internal/runner/server.go` | runner 进程路由：`/run` `/cancel` `/status` `/session/*`、Bearer 认证 |
| `internal/runner/executor.go` | runner 本地执行器：每任务独立 `harness.Client`、跑 `Run`、回传帧、连接断开清理、解压本地 zstd 读历史 |
| `cmd/runner/main.go` | runner 进程入口（读取环境变量，启动 server） |
| `doc/cluster-runner-design.md` | 本文档 |

### 修改

| 文件 | 改动 |
|------|------|
| `internal/config/config.go` | `Config` 增 `Runner` 段；`Load` 解析（含 `RUNNER_TOKEN` 环境变量） |
| `internal/store/store.go` | 建 `runners` 表 + `runnersStore`；`sessions`/`task_logs` 增 `runner_id`（migration）；`UpsertSession` 增 `runnerId` 参数 |
| `internal/engine/prompt.go` | `BuildClaudeMd` 重构为「返回内容」；`BuildTaskDir` 拆出 runner 侧写盘逻辑（控制面不再写本地 workdir） |
| `internal/engine/queue.go` | `processItem` 改为经 dispatcher 派发；`CancelTask` 改为调 runner `/cancel`；`ensureDSH`/`DSH` 保留给「本进程执行」回退路径与 chat |
| `internal/gateway/admin.go` | 会话消息读取 + 文件浏览/下载/删除改为按 `sessions.runner_id` 走 runner-client 代理 |
| `internal/gateway/process.go` | `TasksHandler.HandleCancel` 适配新的 `Queue.CancelTask` 返回 |
| `internal/harness/client.go` | 允许从 `RunRequest` 显式注入 LLM/extraEnv 与 `DSH_HOME`，供 runner 复用（无需新增 RPC 方法） |
| `cmd/dp-agt-dsh/main.go` | 初始化 runner 注册 + 心跳轮询 |
| `build/Dockerfile` | 产两个入口：`dp-agt-dsh`（控制面）+ `runner`（runner） |
| `build/deploy.sh` / 新增 `build/compose.control.yml` + `build/compose.runner.yml` | docker-compose 起 1 控制面 + N runner |

### 阶段 1 明确不做

- 管理后台 **chat（新建/续聊）**：低流量、调试用途，保留在控制面本地运行（控制面仍需 `Queue.DSH()` 拉起本地 DSH 子进程）。业务 session 的续聊若指向 runner 上的 session，阶段 1 会读不到工作目录，作为已知限制记录。
- Client 池化（预启动 + 借还 + 归还检测）——阶段 1 先「每任务一进程」保证正确性，冷启动成本可接受，后续需要再池化。
- 动态注册、runner HA、控制面 HA、共享文件系统（阶段 2+）。

---

## 8. 部署编排（docker-compose 草案）

```yaml
# compose.control.yml（控制面服务器上）
services:
  control:
    image: dp-agt-dsh:0.1.0
    command: ["/app/dp-agt-dsh"]
    environment:
      DATA_DIR: /app/data
      RUNNER_TOKEN: ${RUNNER_TOKEN}
    volumes:
      - ../data:/app/data
    ports:
      - "30001:30001"
    networks: [default, llm_net]
    restart: unless-stopped

# compose.runner.yml（每台 runner 服务器上）
services:
  runner:
    image: dp-agt-dsh:0.1.0
    command: ["/app/runner"]
    environment:
      RUNTIME_DIR: /app/runtime
      RUNNER_PORT: 31001
      RUNNER_MAX_CONCURRENT: 5
      RUNNER_TOKEN: ${RUNNER_TOKEN}
    volumes:
      # 会话历史持久化（可选但推荐）：跨重启保留，使 resume 不降级新建。
      # workdir（tasks）留在容器临时层，重启即丢；也可一并挂载。
      - ../data/runner-home:/app/runtime/dsh-home
      - ../data/logs:/app/runtime/logs
    ports:
      - "31001:31001"
    networks: [default, llm_net]
    restart: unless-stopped
```

- 只有控制面挂 `data/`（`cfg.yml` / `app.db` / `secrets.key` / `memory/` / `prompts/`）。
- runner 不挂 `data/`；`DSH_HOME` 挂 `../data/runner-home`（宿主机），跨重启保留会话历史；workdir 可选挂载。
- 控制面与 runner 在同一 docker network，runner 端口不进 LB。

---

## 9. 兼容与回滚

- **同镜像双入口**：老单实例（`/app/dp-agt-dsh`）保留。`runner.addresses` 为空时，dispatcher 退化为「本进程执行」（调用本地 `Queue.DSH()`），行为与今天完全一致。
- **DB migration 可逆**：只 `ADD COLUMN`，老代码读到新列不报错；回滚不删列即可。
- **对业务方无感**：对外 `POST /api/v1/*`、任务查询/取消/trace/时间线接口 URL 与响应完全不变，仅内部拓扑变化。

---

## 10. 风险与未决点

| # | 风险 / 未决 | 影响 | 建议 |
|---|-------------|------|------|
| 1 | 控制面仍是单点 | 控制面挂则全体不可用（runner 在跑任务被连接断开中止） | 阶段 1 接受；控制面很轻，需要 HA 再进阶段 2 |
| 2 | 机密随 `RunRequest` 下发到 runner | 内网明文传输 token 泄露面增大 | 内网 + Bearer + HTTPS；runner 不打日志不落盘 |
| 3 | 静态 runner 列表不够弹性 | 扩容要改 compose + cfg + 重启控制面 | 阶段 1 接受；预留热重载/动态注册扩展位 |
| 4 | 会话读/文件浏览/下载走代理多一跳 | 大文件下载控制面成转发瓶颈 | 文件不大（文档类），阶段 1 接受；必要时控制面返回 runner 直连 URL |
| 5 | runner 崩溃导致该机 workdir 丢失 | 该 linkid 下次提交退化新建 session | workdir 可选挂载缓解；`DSH_HOME` 挂载则历史仍在，resume 仍可降级新建 |
| 6 | 每任务独立子进程冷启动开销 | 每任务多一次子进程启动 | DSH 启动相对 LLM 调用可忽略；阶段 1 接受，后续可 Client 池化 |
| 7 | 读历史需解压本地 zstd，依赖 `zstd` 可用 | runner 镜像需内置 zstd 解压能力 | 阶段 0 评估：引入 `klauspost/compress/zstd`（纯 Go，无 CGO 依赖）解压，避免系统命令依赖 |

---

## 11. 建议实施顺序

1. **阶段 0（纯重构，不改行为）**：`BuildClaudeMd` 拆成「生成内容 + 写盘」；`harness.Client` 允许从外部注入 LLM/extraEnv/`DSH_HOME`；引入 `klauspost/compress/zstd` 并验证能解压现有 `session.v4.jsonl.zstd`。跑通现有单实例回归。
2. **阶段 1a**：新增 runner 服务（`cmd/runner` + `internal/runner/*`）+ `POST /run`（流式，每任务独立 Client）+ `/status` + `/cancel` + `/session/:sid/messages`（解压 zstd 读历史），手工 curl 验证单 runner 端到端（含 resume）。
3. **阶段 1b**：控制面接入 dispatcher + runner-client，`processItem` 改派发，linkid 亲和 + 心跳 + 失败重试。
4. **阶段 1c**：会话消息读取 + 文件浏览/下载/删除代理改造 + chat 已知限制确认。
5. **阶段 1d**：docker-compose 编排（runner 挂 `DSH_HOME`）+ 灰度（`runner.addresses` 为空回退单实例）。
