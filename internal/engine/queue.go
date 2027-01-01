package engine

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"dp-agt-dsh/internal/config"
	"dp-agt-dsh/internal/harness"
	"dp-agt-dsh/internal/runner"
	"dp-agt-dsh/internal/store"
)

// ═══════════════════════════════════════════════════════════════════════════
// 任务队列状态机（与 dp-agt 对齐：session_key 分组串行 + 队列上限）
//
//  提交 ──→ 队列上限 pending+running >= max_pending_tasks？ ──是──→ 拒绝 2002
//   │               │否
//   │         写入 DB（pending，含 session_key 快照）+ 加入队列
//   │               │
//   pump ──→ running < max_concurrent？ ──是──→ 出队 → 按 session_key 串行 → processItem
//   │               │否
//   │          等待（下一个 goroutine 完成时 pump 再次被调用）
//
// 会话复用以 session_key（管理员配置字段）为键：同一 session_key 内任务串行执行
// 保护 resume 不冲突；session_key 为空（不复用）的任务完全并发，仅受全局并发限制。
// ═══════════════════════════════════════════════════════════════════════════

// 任务最大执行时长（墙钟）的钳制范围与默认值（对齐 dp-agt）：
// 最小 10 分钟（防止误配导致频繁误杀），最大 60 分钟（防止长时间占资源），默认 30 分钟。
const (
	TaskMaxDurationMinMs     = 10 * 60 * 1000
	TaskMaxDurationMaxMs     = 60 * 60 * 1000
	TaskMaxDurationDefaultMs = 30 * 60 * 1000
)

// effectiveTaskMaxDurationMs 返回当前生效的任务最大执行时长（毫秒）。
// 优先 DB config sys.task_max_duration_ms，其次默认值；取值钳制在 [min, max]。
func (q *Queue) effectiveTaskMaxDurationMs() int {
	stored := q.store.GetConfig("sys.task_max_duration_ms")
	if stored != "" {
		if n, err := strconv.Atoi(stored); err == nil {
			if n < TaskMaxDurationMinMs {
				return TaskMaxDurationMinMs
			}
			if n > TaskMaxDurationMaxMs {
				return TaskMaxDurationMaxMs
			}
			return n
		}
	}
	return TaskMaxDurationDefaultMs
}

// Queue 异步任务队列
type Queue struct {
	cfg   *config.Config
	store *store.Store

	mu      sync.Mutex
	pending []*QueueItem
	running int

	// sessionChains 按 session_key 串行化：同分组任务排队顺序执行，避免 resume 冲突。
	sessionChains map[string]chan struct{}

	// runningSessions 记录运行中任务的 task_id → sessionID，供管理员取消 processing 任务。
	runningSessions sync.Map

	// inflight 记录「已从 pending 出队、但尚未注册 session」的过渡期任务。
	// 解决 pump 弹出到 runningSessions.Store 之间取消失败的竞态窗口（Bug #3）。
	inflight sync.Map

	// cancelRequested 记录「处理中」任务被管理员请求取消、但 ds.Run 尚未返回的标记。
	// 取消落库延后到 processItem 中 ds.Run 返回后：若在 ds.Run 阻塞期间就改 DB 状态为
	// cancelled，HasActiveBySessionKey 会放行同分组的新任务，而旧 session 尚未释放。
	cancelRequested sync.Map

	// cancelSources 记录 task_id → 取消来源（admin/api/session_delete/...），
	// 供 processItem / processItemRemote 落库 error_message 时读取。
	cancelSources sync.Map

	// dispatcher 控制面侧 runner 调度器（本系统统一走 control + runner，必须配置）。
	dispatcher *runner.Dispatcher

	// runningRemote 记录远端派发中任务的 taskID → runner 地址，供取消时调 runner /cancel。
	runningRemote sync.Map
}

type QueueItem struct {
	TaskID     string
	Path       string
	Iface      *store.AgentInterface
	Body       map[string]interface{}
	BodyJSON   string // 入站原始 JSON（保留 key 顺序，供 {{request.body}} 渲染用）
	SessionKey string // 会话分组键值（提取自请求体）；空 = 不复用，每次新建
	Title      string // 入队时按 display_field 提取的标题快照
	SessionID  string // 本次任务使用的稳定 session_id（workdir 命名用）
	// CancelSource 任务被取消的来源（admin / api / session_delete / session_id_delete），
	// 用于落库 error_message 与日志溯源。
	CancelSource string
}

// 取消来源常量（与 dp-agt CancelSource 对齐）。
const (
	CancelSourceAdmin           = "admin"
	CancelSourceAPI             = "api"
	CancelSourceSessionDelete   = "session_delete"
	CancelSourceSessionIDDelete = "session_id_delete"
)

// cancelErrorMessage 把取消来源映射为落库的中文 error_message。
func cancelErrorMessage(source string) string {
	switch source {
	case CancelSourceAdmin:
		return "任务已被管理员取消"
	case CancelSourceAPI:
		return "任务已被外部接口取消"
	case CancelSourceSessionDelete, CancelSourceSessionIDDelete:
		return "关联会话已被删除，任务已取消"
	default:
		return "任务已被取消"
	}
}

// CancelSourceAdminMsg 对外暴露管理员取消的中文 error_message（gateway 直接落库用）。
func CancelSourceAdminMsg() string {
	return cancelErrorMessage(CancelSourceAdmin)
}

// CancelSourceAPIMsg 对外暴露外部接口取消的中文 error_message。
func CancelSourceAPIMsg() string {
	return cancelErrorMessage(CancelSourceAPI)
}

func NewQueue(cfg *config.Config, s *store.Store) *Queue {
	q := &Queue{
		cfg:           cfg,
		store:         s,
		sessionChains: make(map[string]chan struct{}),
	}
	q.recoverOrphanedTasks()
	return q
}

// SetDispatcher 注入 runner 调度器。未注入或没有可用 runner 时任务会失败。
func (q *Queue) SetDispatcher(d *runner.Dispatcher) {
	q.dispatcher = d
}

// Dispatcher 返回 runner 调度器（可能为 nil）。
func (q *Queue) Dispatcher() *runner.Dispatcher {
	return q.dispatcher
}

// TryEnqueue 原子地完成「队列上限检查 + 写 DB + 入队」。
// 同 session_key 不拒绝，而是由 pump 按分组串行执行（对齐 dp-agt）。
//
// 返回值：
//
//	code==0     → 入队成功，item 非 nil
//	code==2002  → 队列已满，msg 含详情
func (q *Queue) TryEnqueue(iface *store.AgentInterface, body map[string]interface{}, bodyJSON string) (code int, msg string, item *QueueItem) {
	return q.TryEnqueueOpts(iface, body, bodyJSON, EnqueueOptions{})
}

// EnqueueOptions 入队选项。
type EnqueueOptions struct {
	// ForceNewSession 为 true 时跳过 session_key 提取，任务新建会话、不复用旧上下文
	//（重跑等场景，避免接续上次的上下文/幻觉）。
	ForceNewSession bool
}

// TryEnqueueOpts 原子地完成「队列上限检查 + 写 DB + 入队」，支持可选参数。
// 同 session_key 不拒绝，而是由 pump 按分组串行执行（对齐 dp-agt）。
//
// 返回值：
//
//	code==0     → 入队成功，item 非 nil
//	code==2002  → 队列已满，msg 含详情
func (q *Queue) TryEnqueueOpts(iface *store.AgentInterface, body map[string]interface{}, bodyJSON string, opts EnqueueOptions) (code int, msg string, item *QueueItem) {
	q.mu.Lock()
	defer q.mu.Unlock()

	linkID, _ := body["linkid"].(string)

	// 1) 队列上限（pending + running）
	maxPending := q.cfg.Sys.MaxPendingTasks
	activeCount := q.running + len(q.pending)
	if activeCount >= maxPending {
		return 2002, "任务队列已满，当前任务数 " + itoa(activeCount) + "/" + itoa(maxPending) + "，请稍后重试", nil
	}

	// 2) 写入 DB + 入队
	taskID := newUUID()
	// request_body 直接存原始 JSON（保留 key 顺序），避免 map 重新 marshal 后字段被字典序排序。
	if bodyJSON == "" {
		b, _ := json.Marshal(body)
		bodyJSON = string(b)
	}

	// ForceNewSession：跳过 session_key 提取，使任务新建会话、不复用旧上下文。
	sessionKey := ""
	if !opts.ForceNewSession {
		sessionKey = ExtractFieldValue(body, EffectiveSessionKeyPath(q.store, q.cfg.Sys.SessionKey))
	}
	title := ExtractFieldValue(body, EffectiveDisplayFieldPath(q.store, q.cfg.Sys.DisplayField))

	resp := fmt.Sprintf(`{"code":0,"timestamp":"%s","message":"success","task_id":"%s","linkid":"%s"}`,
		store.TimeNowFmt(), taskID, linkID)

	t := &store.TaskLog{
		TaskID:          taskID,
		LinkID:          linkID,
		Path:            iface.Path,
		InterfaceID:     iface.ID,
		Status:          store.StatusPending,
		Title:           title,
		SessionKey:      sessionKey,
		RequestBody:     bodyJSON,
		RequestResponse: resp,
		CreatedAt:       store.TimeNowFmt(),
		CreatedTs:       store.TimeNowMs(),
	}
	_ = q.store.CreateTaskLog(t)

	// 任务提交即创建/复用 session，保证「会话管理」「会话记录」对 pending 任务也立即可见。
	if sessionKey != "" {
		if existing, _ := q.store.GetSessionByKey(sessionKey); existing != nil {
			_ = q.store.TouchSession(existing.SessionID)
			t.SessionID = existing.SessionID
		} else {
			sessionID := "s-" + taskID
			_ = q.store.UpsertSessionByKey(sessionID, sessionKey)
			t.SessionID = sessionID
		}
		if t.SessionID != "" {
			_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{"session_id": t.SessionID})
		}
	}

	item = &QueueItem{TaskID: taskID, Path: iface.Path, Iface: iface, Body: body, BodyJSON: bodyJSON, SessionKey: sessionKey, Title: title}
	q.pending = append(q.pending, item)

	// 入队快照：记录提交瞬间的并发槽位占用，用于定位「排队中」是否由槽位满导致。
	slog.Info("enqueue_snapshot",
		"task", taskID,
		"link", linkID,
		"session_key", sessionKey,
		"running", q.running,
		"pending", len(q.pending),
		"max_concurrent_tasks", q.cfg.Sys.MaxConcurrentTasks,
		"max_pending_tasks", q.cfg.Sys.MaxPendingTasks)

	return 0, "success", item
}

// Enqueue 兼容旧调用方的简单入队（不复核队列上限，仅用于 recoverOrphanedTasks 等内部场景）。
func (q *Queue) Enqueue(iface *store.AgentInterface, body map[string]interface{}) *QueueItem {
	taskID := newUUID()
	linkID, _ := body["linkid"].(string)
	bodyJSON, _ := json.Marshal(body)
	sessionKey := ExtractFieldValue(body, EffectiveSessionKeyPath(q.store, q.cfg.Sys.SessionKey))
	title := ExtractFieldValue(body, EffectiveDisplayFieldPath(q.store, q.cfg.Sys.DisplayField))

	resp := fmt.Sprintf(`{"code":0,"timestamp":"%s","message":"success","task_id":"%s","linkid":"%s"}`,
		store.TimeNowFmt(), taskID, linkID)

	t := &store.TaskLog{
		TaskID:          taskID,
		LinkID:          linkID,
		Path:            iface.Path,
		InterfaceID:     iface.ID,
		Status:          store.StatusPending,
		Title:           title,
		SessionKey:      sessionKey,
		RequestBody:     string(bodyJSON),
		RequestResponse: resp,
		CreatedAt:       store.TimeNowFmt(),
		CreatedTs:       store.TimeNowMs(),
	}
	_ = q.store.CreateTaskLog(t)

	if sessionKey != "" {
		if existing, _ := q.store.GetSessionByKey(sessionKey); existing != nil {
			_ = q.store.TouchSession(existing.SessionID)
			t.SessionID = existing.SessionID
		} else {
			sessionID := "s-" + taskID
			_ = q.store.UpsertSessionByKey(sessionID, sessionKey)
			t.SessionID = sessionID
		}
		if t.SessionID != "" {
			_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{"session_id": t.SessionID})
		}
	}

	item := &QueueItem{TaskID: taskID, Path: iface.Path, Iface: iface, Body: body, BodyJSON: string(bodyJSON), SessionKey: sessionKey, Title: title}
	q.mu.Lock()
	q.pending = append(q.pending, item)
	q.mu.Unlock()

	go q.pump()
	return item
}

// recoverOrphanedTasks 启动时恢复上次未完成的任务
func (q *Queue) recoverOrphanedTasks() {
	active, err := q.store.ListActiveTasks()
	if err != nil {
		return
	}
	resumed := 0
	killed := 0
	for _, task := range active {
		switch task.Status {
		case store.StatusPending:
			iface, ifaceErr := q.store.GetInterfaceByPath(task.Path)
			if ifaceErr != nil || iface == nil {
				_ = q.store.UpdateTaskResult(task.TaskID, map[string]interface{}{
					"status":        string(store.StatusFailed),
					"error_message": "服务重启后接口不存在，任务无法恢复: " + task.Path,
					"finished_at":   store.TimeNowFmt(),
					"finished_ts":   store.TimeNowMs(),
				})
				killed++
				continue
			}
			var body map[string]interface{}
			if json.Unmarshal([]byte(task.RequestBody), &body) == nil {
				q.pending = append(q.pending, &QueueItem{
					TaskID:     task.TaskID,
					Path:       task.Path,
					Iface:      iface,
					Body:       body,
					BodyJSON:   task.RequestBody,
					SessionKey: task.SessionKey,
					Title:      task.Title,
				})
				resumed++
			} else {
				_ = q.store.UpdateTaskResult(task.TaskID, map[string]interface{}{
					"status":        string(store.StatusFailed),
					"error_message": "服务重启后请求体解析失败，任务无法恢复",
					"finished_at":   store.TimeNowFmt(),
					"finished_ts":   store.TimeNowMs(),
				})
				killed++
			}
		case store.StatusProcessing:
			_ = q.store.UpdateTaskResult(task.TaskID, map[string]interface{}{
				"status":        string(store.StatusFailed),
				"error_message": "服务重启：任务被中断（原进程已退出）",
				"finished_at":   store.TimeNowFmt(),
				"finished_ts":   store.TimeNowMs(),
			})
			killed++
		}
	}
	if resumed > 0 || killed > 0 {
		slog.Info("recovered", "resumed", resumed, "killed", killed)
		if resumed > 0 {
			go q.pump()
		}
	}
}

// Pump 对外暴露的队列消费入口（内部 goroutine 结束后也会自行调用 pump）。
func (q *Queue) Pump() {
	q.pump()
}

// pump 消费 pending 队列，受 max_concurrent_tasks 限制。
// 同一 session_key 内串行执行（保护 resume 不冲突）；不同 session_key 与空 session_key 可并发。
func (q *Queue) pump() {
	maxConc := q.cfg.Sys.MaxConcurrentTasks

	q.mu.Lock()
	for q.running < maxConc && len(q.pending) > 0 {
		item := q.pending[0]
		q.pending = q.pending[1:]
		q.running++
		q.mu.Unlock()

		q.inflight.Store(item.TaskID, false)

		go func(it *QueueItem) {
			defer q.inflight.Delete(it.TaskID)
			defer func() {
				q.mu.Lock()
				q.running--
				q.mu.Unlock()
				q.pump()
			}()

			// per-session_key 串行化：同分组任务排队顺序执行。
			release := q.acquireSessionChain(it.SessionKey)
			defer release()
			q.processItem(it)
		}(item)

		q.mu.Lock()
	}

	// 出队循环结束后仍有任务停留在 pending：说明并发槽位已满（running >= max_concurrent_tasks），
	// 这些任务需等待某个 running 任务结束后再次触发 pump 才能执行。
	if len(q.pending) > 0 {
		queued := make([]string, 0, len(q.pending))
		for _, it := range q.pending {
			queued = append(queued, it.TaskID)
		}
		slog.Info("task queued: no free concurrent slot",
			"queued_tasks", queued,
			"running", q.running,
			"pending", len(q.pending),
			"max_concurrent_tasks", q.cfg.Sys.MaxConcurrentTasks,
			"max_pending_tasks", q.cfg.Sys.MaxPendingTasks)
	}
	q.mu.Unlock()
}

// acquireSessionChain 等待本 session_key 的前序任务结束，返回释放函数。
// session_key 为空时返回 no-op（不串行）。必须成对调用（defer release()）。
func (q *Queue) acquireSessionChain(sessionKey string) (release func()) {
	if sessionKey == "" {
		return func() {}
	}
	q.mu.Lock()
	prev, ok := q.sessionChains[sessionKey]
	ch := make(chan struct{})
	q.sessionChains[sessionKey] = ch
	q.mu.Unlock()

	if ok {
		<-prev // 等待前序任务释放
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			close(ch)
			// 若链头仍是自己，则清理（下个任务会重建）。
			q.mu.Lock()
			if cur, exists := q.sessionChains[sessionKey]; exists && cur == ch {
				delete(q.sessionChains, sessionKey)
			}
			q.mu.Unlock()
		})
	}
}

func (q *Queue) processItem(item *QueueItem) {
	taskID := item.TaskID
	linkID, _ := item.Body["linkid"].(string)

	// 覆盖 inflight 窗口：任务从 pending 弹出后、注册 runningSessions 前被取消。
	if v, ok := q.inflight.Load(taskID); ok && v == true {
		src := item.CancelSource
		if src == "" {
			src = q.cancelSourceFor(taskID)
		}
		_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{
			"status":        string(store.StatusCancelled),
			"error_message": cancelErrorMessage(src),
			"finished_at":   store.TimeNowFmt(),
			"finished_ts":   store.TimeNowMs(),
		})
		slog.Info("task cancelled in inflight window", "task", taskID, "link", linkID, "source", src)
		return
	}

	// 标记开始执行：start_at 只在这里写一次，代表「真正开始跑」的时刻；
	// 排队等待的时间（pending → processing 之间的间隔）由此与 created_at 区分开。
	_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{
		"status":   string(store.StatusProcessing),
		"start_at": store.TimeNowFmt(),
		"start_ts": store.TimeNowMs(),
	})
	slog.Info("processing", "task", taskID, "link", linkID, "path", item.Path)

	// 读提示词模板
	template := LoadPromptFromDisk(item.Path)
	if template == "" {
		q.failTask(taskID, "提示词文件不存在: "+item.Path)
		return
	}

	// 渲染
	rendered := RenderPromptWithRawBodyAndPath(template, item.Body, item.BodyJSON, item.Path, taskID)
	_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{"prompt": rendered})

	// 查 session（复用上限：超过次数/天数则关闭旧会话，本次降级为新建）
	existingSession, _ := q.store.GetSessionByKey(item.SessionKey)
	var resumeID string
	if existingSession != nil {
		overResume := q.cfg.Sys.SessionMaxResume > 0 && existingSession.ResumeCount >= q.cfg.Sys.SessionMaxResume
		overAge := q.cfg.Sys.SessionMaxAgeDays > 0 && existingSession.CreatedTs > 0 &&
			store.TimeNowMs()-existingSession.CreatedTs >= int64(q.cfg.Sys.SessionMaxAgeDays*24*3600*1000)
		if overResume || overAge {
			q.store.CloseSession(existingSession.SessionID)
			slog.Info("session_limit_reached_create_new",
				"task", taskID, "link", linkID, "session", existingSession.SessionID, "session_key", item.SessionKey,
				"resume_count", existingSession.ResumeCount,
				"max_resume", q.cfg.Sys.SessionMaxResume,
				"max_age_days", q.cfg.Sys.SessionMaxAgeDays)
			existingSession = nil
		} else {
			resumeID = existingSession.SessionID
			// 有新任务命中该 session 时刷新「更新时间」，避免被定期清理误删
			q.store.TouchSession(resumeID)
		}
	}

	sessionID := resumeID
	if sessionID == "" {
		sessionID = "s-" + taskID
	}

	// 统一走 control + runner：必须派发到远端 runner 执行。
	if q.dispatcher == nil {
		q.failTask(taskID, "未配置 runner 调度器")
		return
	}
	if !q.dispatcher.HasRemoteRunners() {
		q.failTask(taskID, "无可用 runner")
		return
	}
	q.processItemRemote(item, linkID, sessionID, resumeID, rendered, existingSession)
}

// processItemRemote 经 dispatcher 派发到 runner 执行（控制面 + 多 runner 模式）。
func (q *Queue) processItemRemote(item *QueueItem, linkID, sessionID, resumeID, rendered string, existingSession *store.Session) {
	taskID := item.TaskID

	// 选路：优先 session 亲和（existingSession.runner_id），否则负载最低。
	preferredRunnerID := ""
	if existingSession != nil {
		preferredRunnerID = existingSession.RunnerID
	}
	selected := q.dispatcher.SelectRunner(preferredRunnerID)
	if selected == nil {
		q.failTask(taskID, "无可用 runner")
		return
	}

	// 派发前先落 session + runner_id（session 亲和需要）。
	_ = q.store.UpsertSessionByKey(sessionID, item.SessionKey, selected.ID)
	_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{
		"session_id": sessionID,
		"runner_id":  selected.ID,
	})

	q.dispatcher.MarkDispatched(selected.ID)
	defer q.dispatcher.MarkFinished(selected.ID)

	q.runningSessions.Store(taskID, sessionID)
	defer q.runningSessions.Delete(taskID)
	defer q.cancelRequested.Delete(taskID)
	defer q.cancelSources.Delete(taskID)
	q.runningRemote.Store(taskID, selected.Addr)
	defer q.runningRemote.Delete(taskID)

	// 构造 RunRequest。
	req := runner.RunRequest{
		TaskID:          taskID,
		LinkID:          linkID,
		SessionID:       sessionID,
		Prompt:          rendered,
		ClaudeMd:        BuildClaudeMdContent(q.store, q.cfg.RawConfig(), q.cfg.Sys.DataDir),
		ResumeSessionID: resumeID,
		WorkdirHint:     SanitizeDirName(sessionID),
		SDKOptions: runner.SDKOptions{
			Model:                      q.cfg.LLM.Model,
			TimeoutMs:                  q.cfg.LLM.TimeoutMs,
			DisableNonessentialTraffic: q.cfg.LLM.DisableNonessentialTraffic,
		},
		Env: q.BuildRunnerEnv(),
	}

	var allEvents []harness.SessionEvent
	var finalResult *runner.RunResult

	// 滑动超时：连续 timeout_ms 未收到任何帧则中断（对齐 dp-agt 的滑动超时语义）。
	hardTimeout := time.Duration(q.cfg.LLM.TimeoutMs) * time.Millisecond
	var timeoutTimer *time.Timer
	var timeoutCh <-chan time.Time
	resetTimeout := func() {
		if hardTimeout <= 0 {
			return
		}
		if timeoutTimer == nil {
			timeoutTimer = time.NewTimer(hardTimeout)
			timeoutCh = timeoutTimer.C
		} else {
			if !timeoutTimer.Stop() {
				select {
				case <-timeoutTimer.C:
				default:
				}
			}
			timeoutTimer.Reset(hardTimeout)
		}
	}
	timeoutFired := false
	resetTimeout()

	// 最大墙钟时长：任务自进入 processing 起，超过该上限即强制中断（与滑动超时独立）。
	// 即使任务持续有消息（滑动超时一直续期），超过该上限也一律中断，防止「假活」或死循环。
	wallClockMaxMs := q.effectiveTaskMaxDurationMs()
	wallClockFired := false
	var wallClockTimer *time.Timer
	var wallClockCh <-chan time.Time
	if wallClockMaxMs > 0 {
		wallClockTimer = time.NewTimer(time.Duration(wallClockMaxMs) * time.Millisecond)
		wallClockCh = wallClockTimer.C
	}

	done := make(chan struct{})
	abort := q.dispatcher.StreamRun(selected.Addr, req, func(frame runner.RunFrame) {
		resetTimeout()
		switch frame.Type {
		case "session":
			if frame.SessionID != "" {
				sessionID = frame.SessionID
				_ = q.store.UpsertSessionByKey(sessionID, item.SessionKey, selected.ID)
				_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{"session_id": sessionID})
			}
		case "resume_gone":
			// runner 侧 session 已丢失，关闭 DB 记录；本次由 runner 降级为新建继续。
			if frame.SessionID != "" {
				_ = q.store.CloseSession(frame.SessionID)
			}
		case "msg":
			var n harness.Notification
			if err := json.Unmarshal(frame.Notification, &n); err == nil {
				PublishStream(sessionID, n)
				if n.Method == "session.event" {
					if ev, ok := n.Payload["event"].(map[string]interface{}); ok {
						allEvents = append(allEvents, harness.SessionEvent{
							Type: getStr(ev, "type"),
							Data: getMap(ev, "data"),
							Time: getInt64(ev, "time"),
						})
					}
				}
			}
		case "result":
			finalResult = frame.Result
		}
	}, func(err error) {
		if err != nil {
			slog.Warn("runner stream ended with error", "task", taskID, "link", linkID, "err", err)
		}
		close(done)
	})

	// 等待收尾；同时监听取消请求、滑动超时与最大墙钟时长。
	select {
	case <-done:
	case <-q.cancelNotify(taskID):
		abort()
		<-done
	case <-timeoutCh:
		timeoutFired = true
		slog.Warn("task_sdk_timeout_force_abort", "task", taskID, "link", linkID, "timeout_ms", q.cfg.LLM.TimeoutMs)
		abort()
		<-done
	case <-wallClockCh:
		wallClockFired = true
		slog.Warn("task_max_duration_force_abort", "task", taskID, "link", linkID, "max_ms", wallClockMaxMs)
		abort()
		<-done
	}
	if timeoutTimer != nil {
		timeoutTimer.Stop()
	}
	if wallClockTimer != nil {
		wallClockTimer.Stop()
	}

	// 落库收尾。
	trace, _ := json.Marshal(allEvents)
	_ = q.store.UpsertSdkTrace(taskID, string(trace))

	// 取消优先级最高。
	if _, ok := q.cancelRequested.Load(taskID); ok {
		src := item.CancelSource
		if src == "" {
			src = q.cancelSourceFor(taskID)
		}
		_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{
			"status":        string(store.StatusCancelled),
			"session_id":    sessionID,
			"error_message": cancelErrorMessage(src),
			"finished_at":   store.TimeNowFmt(),
			"finished_ts":   store.TimeNowMs(),
		})
		PublishStream(sessionID, harness.Notification{Method: "end"})
		slog.Info("task cancelled", "task", taskID, "link", linkID, "source", src)
		return
	}

	// 最大墙钟时长：强制中断，记为 failed（优先级低于手动取消）。
	if wallClockFired {
		_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{
			"status":        string(store.StatusFailed),
			"session_id":    sessionID,
			"sdk_output":    "",
			"error_message": fmt.Sprintf("任务执行超过最大时长（%dms），已强制取消", wallClockMaxMs),
			"finished_at":   store.TimeNowFmt(),
			"finished_ts":   store.TimeNowMs(),
		})
		PublishStream(sessionID, harness.Notification{Method: "end"})
		slog.Error("task_max_duration_failed", "task", taskID, "link", linkID, "max_ms", wallClockMaxMs)
		return
	}

	// SDK 超时：记为 failed
	if timeoutFired {
		_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{
			"status":        string(store.StatusFailed),
			"session_id":    sessionID,
			"sdk_output":    "",
			"error_message": fmt.Sprintf("SDK 无活动超时（连续 %dms 未收到任何消息），已强制中断", q.cfg.LLM.TimeoutMs),
			"finished_at":   store.TimeNowFmt(),
			"finished_ts":   store.TimeNowMs(),
		})
		PublishStream(sessionID, harness.Notification{Method: "end"})
		slog.Error("task_sdk_timeout_failed", "task", taskID, "link", linkID, "timeout_ms", q.cfg.LLM.TimeoutMs)
		return
	}

	if finalResult == nil {
		_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{
			"status":        string(store.StatusFailed),
			"session_id":    sessionID,
			"error_message": "runner 未返回结果",
			"finished_at":   store.TimeNowFmt(),
			"finished_ts":   store.TimeNowMs(),
		})
		PublishStream(sessionID, harness.Notification{Method: "end"})
		slog.Error("task failed: runner no result", "task", taskID, "link", linkID)
		return
	}

	if !finalResult.Success {
		_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{
			"status":        string(store.StatusFailed),
			"session_id":    sessionID,
			"sdk_output":    finalResult.FinalResponse,
			"error_message": finalResult.ErrorMessage,
			"finished_at":   store.TimeNowFmt(),
			"finished_ts":   store.TimeNowMs(),
		})
		PublishStream(sessionID, harness.Notification{Method: "end"})
		slog.Error("task failed", "task", taskID, "link", linkID, "err", finalResult.ErrorMessage)
		return
	}

	_ = q.store.UpsertSessionByKey(sessionID, item.SessionKey, selected.ID)
	_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{
		"session_id":  sessionID,
		"sdk_output":  finalResult.FinalResponse,
		"status":      string(store.StatusCompleted),
		"finished_at": store.TimeNowFmt(),
		"finished_ts": store.TimeNowMs(),
	})
	PublishStream(sessionID, harness.Notification{Method: "end"})
	slog.Info("task completed", "task", taskID, "link", linkID)
}

// cancelNotify 返回一个在任务被请求取消时关闭的 channel。
func (q *Queue) cancelNotify(taskID string) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			if _, ok := q.cancelRequested.Load(taskID); ok {
				close(ch)
				return
			}
		}
	}()
	return ch
}

// BuildRunnerEnv 构造派发给 runner 的 env（LLM 认证 + 业务变量）。
// 导出给 gateway 的会话续聊 / 新建聊天复用。
func (q *Queue) BuildRunnerEnv() map[string]string {
	env := BuildBusinessEnv(q.store.GetAllConfigPlain())
	if q.cfg.LLM.BaseURL != "" {
		env["DEEPSEEK_BASE_URL"] = q.cfg.LLM.BaseURL
	}
	if q.cfg.LLM.AuthToken != "" {
		env["DEEPSEEK_API_KEY"] = q.cfg.LLM.AuthToken
	}
	return env
}

func (q *Queue) failTask(taskID, errMsg string) {
	_ = q.store.UpdateTaskResult(taskID, map[string]interface{}{
		"status":        string(store.StatusFailed),
		"error_message": errMsg,
		"finished_at":   store.TimeNowFmt(),
		"finished_ts":   store.TimeNowMs(),
	})
}

func newUUID() string {
	b := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		for i := range b {
			b[i] = byte(time.Now().UnixNano() >> (i * 4))
		}
	}
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func getStr(m map[string]interface{}, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func getMap(m map[string]interface{}, key string) map[string]interface{} {
	if v, ok := m[key].(map[string]interface{}); ok {
		return v
	}
	return nil
}

func getInt64(m map[string]interface{}, key string) int64 {
	switch v := m[key].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	}
	return 0
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// ═══════════════════════════════════════════════════════════════════════════
// SSE 事件总线
// ═══════════════════════════════════════════════════════════════════════════

type sseSub struct {
	ch chan harness.Notification
}

var (
	sseMu   sync.Mutex
	sseSubs = make(map[string][]*sseSub)
)

func SubscribeStream(sessionID string) (<-chan harness.Notification, func()) {
	ch := make(chan harness.Notification, 512)
	sub := &sseSub{ch: ch}
	sseMu.Lock()
	sseSubs[sessionID] = append(sseSubs[sessionID], sub)
	sseMu.Unlock()
	return ch, func() {
		sseMu.Lock()
		subs := sseSubs[sessionID]
		for i, s := range subs {
			if s == sub {
				sseSubs[sessionID] = append(subs[:i], subs[i+1:]...)
				break
			}
		}
		sseMu.Unlock()
	}
}

func PublishStream(sessionID string, msg harness.Notification) {
	sseMu.Lock()
	subs := sseSubs[sessionID]
	sseMu.Unlock()
	for _, s := range subs {
		select {
		case s.ch <- msg:
		default:
		}
	}
}

func GetActiveSessions() []string {
	sseMu.Lock()
	defer sseMu.Unlock()
	out := make([]string, 0, len(sseSubs))
	for k := range sseSubs {
		out = append(out, k)
	}
	return out
}

func (q *Queue) GetRunningCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.running
}

func (q *Queue) GetPendingCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.pending)
}

// CancelTask 取消一个任务（支持 pending、inflight 过渡期和 processing）。
// source 标记取消来源（admin / api / session_delete / session_id_delete），
// 最终写入 task_logs.error_message 便于溯源。
func (q *Queue) CancelTask(taskID string, source ...string) string {
	src := CancelSourceAdmin
	if len(source) > 0 && source[0] != "" {
		src = source[0]
	}

	// 1) 处理中的任务：置取消标记并中断 SDK（远端走 runner /cancel）。
	// 不立即写 DB 为 cancelled——那样会在 ds.Run 尚未返回、session 尚未释放前就
	// 让同 session_key 的新任务进入执行，造成重叠。真正的 cancelled 落库
	// 在 processItem 里 ds.Run 返回后完成。
	if _, ok := q.runningSessions.Load(taskID); ok {
		q.cancelSources.Store(taskID, src)
		q.cancelRequested.Store(taskID, true)
		// 远端派发中：调 runner /cancel。
		if addr, ok := q.runningRemote.Load(taskID); ok {
			if q.dispatcher != nil {
				if _, err := q.dispatcher.Cancel(addr.(string), taskID); err != nil {
					slog.Warn("cancel remote task failed", "task", taskID, "runner", addr, "err", err)
				}
			}
		}
		return "processing"
	}

	// 2) inflight 过渡期：置取消标记，processItem 启动时会检查并直接标记 cancelled。
	if _, ok := q.inflight.Load(taskID); ok {
		q.cancelSources.Store(taskID, src)
		q.inflight.Store(taskID, true)
		return "pending"
	}

	// 3) 排队中的任务：从 pending 数组移除
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, it := range q.pending {
		if it.TaskID == taskID {
			it.CancelSource = src
			q.cancelSources.Store(taskID, src)
			q.pending = append(q.pending[:i], q.pending[i+1:]...)
			return "pending"
		}
	}
	return ""
}

// cancelSourceFor 返回某任务的取消来源（可能为空）。
func (q *Queue) cancelSourceFor(taskID string) string {
	if v, ok := q.cancelSources.Load(taskID); ok {
		if s, _ := v.(string); s != "" {
			return s
		}
	}
	return ""
}

// CancelBySessionKeyInQueue 取消某 session_key 下所有还在内存队列中的任务（pending / 处理中）。
// 管理员删除会话时使用：先中断队列中的任务，再删工作目录。
func (q *Queue) CancelBySessionKeyInQueue(sessionKey string) int {
	if sessionKey == "" {
		return 0
	}
	count := 0
	activeTasks, _ := q.store.ListActiveTasks()
	for _, t := range activeTasks {
		if t.SessionKey == sessionKey {
			if q.CancelTask(t.TaskID, CancelSourceSessionDelete) != "" {
				count++
			}
		}
	}
	return count
}

// CancelBySessionIDInQueue 取消某 session_id 下所有还在内存队列中的任务。
func (q *Queue) CancelBySessionIDInQueue(sessionID string) int {
	if sessionID == "" {
		return 0
	}
	count := 0
	activeTasks, _ := q.store.ListActiveTasks()
	for _, t := range activeTasks {
		if t.SessionID == sessionID {
			if q.CancelTask(t.TaskID, CancelSourceSessionIDDelete) != "" {
				count++
			}
		}
	}
	return count
}
