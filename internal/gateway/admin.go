package gateway

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"dp-agt-dsh/internal/config"
	"dp-agt-dsh/internal/engine"
	"dp-agt-dsh/internal/harness"
	"dp-agt-dsh/internal/runner"
	"dp-agt-dsh/internal/store"
)

type AdminHandler struct {
	cfg       *config.Config
	store     *store.Store
	queue     *engine.Queue
	startedAt time.Time
}

func NewAdminHandler(cfg *config.Config, s *store.Store, q *engine.Queue) *AdminHandler {
	return &AdminHandler{cfg: cfg, store: s, queue: q, startedAt: time.Now()}
}

// sessionWorkDir 返回某 session 的工作目录（与会话管理、任务处理保持一致）
func (h *AdminHandler) sessionWorkDir(session *store.Session) string {
	return engine.SessionWorkDir(h.cfg.RuntimeTasksDir(), session.SessionID)
}

// proxyToRunner 把会话相关请求转发到持有该 session 的 runner。
// 返回 true 表示已转发（或 runner 返回了响应）；false 表示 runner 不可达，调用方可回退本地处理。
func (h *AdminHandler) proxyToRunner(w http.ResponseWriter, r *http.Request, runnerID, path string) bool {
	d := h.queue.Dispatcher()
	if d == nil {
		return false
	}
	runner := d.GetRunnerByID(runnerID)
	if runner == nil || runner.Status != "up" {
		return false
	}

	var code int
	var body []byte
	var err error
	if r.Method == http.MethodDelete {
		code, body, err = d.ProxyDelete(runner.Addr, path)
	} else {
		code, body, err = d.ProxyGet(runner.Addr, path)
	}
	if err != nil {
		slog.Warn("proxy to runner failed", "runner", runner.Name, "path", path, "err", err)
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(body)
	return true
}

// ── 模拟数据（预填样本，非 mock 执行模式）──

func (h *AdminHandler) HandleMock(w http.ResponseWriter, r *http.Request) {
	mockPaths := []string{
		filepath.Join(h.cfg.AssetsDir(), "mock.json"), // Docker 镜像（第2类资源，不挂载）
		filepath.Join(h.cfg.Sys.DataDir, "mock.json"), // 开发模式兼容
	}
	var mockFile string
	for _, p := range mockPaths {
		if _, err := os.Stat(p); err == nil {
			mockFile = p
			break
		}
	}
	if mockFile == "" {
		writeJSON(w, http.StatusNotFound, resp(1001, "mock.json 不存在", "", "", nil))
		return
	}
	data, err := os.ReadFile(mockFile)
	if err != nil {
		writeJSON(w, http.StatusNotFound, resp(1001, "mock.json 读取失败", "", "", nil))
		return
	}
	var parsed json.RawMessage
	if err := json.Unmarshal(data, &parsed); err != nil {
		writeJSON(w, http.StatusBadRequest, resp(1001, "mock.json 解析失败: "+err.Error(), "", "", nil))
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "data": parsed})
}

// ── 导航 ──

func (h *AdminHandler) HandleNav(w http.ResponseWriter, r *http.Request) {
	_, role := currentUser(r)
	isAdmin := role == 1
	type tab struct {
		ID    string `json:"id"`
		Icon  string `json:"icon"`
		Label string `json:"label"`
	}
	tabs := []tab{}
	if isAdmin {
		tabs = append(tabs,
			tab{"paths", "fa-list", "服务目录"},
			tab{"interfaces", "fa-briefcase", "岗位配置"},
			tab{"memory", "fa-memory", "记忆管理"},
			tab{"agent-store", "fa-share-nodes", "数据共享"},
			tab{"simulate", "fa-flask", "服务试用"},
			tab{"tasks", "fa-list-alt", "过程跟踪"},
		)
	} else {
		tabs = append(tabs,
			tab{"paths", "fa-list", "服务目录"},
			tab{"tasks", "fa-list-alt", "过程跟踪"},
		)
	}
	tabs = append(tabs, tab{"audit", "fa-search", "结果审查"})
	if isAdmin {
		tabs = append(tabs,
			tab{"sessions", "fa-comments", "会话管理"},
			tab{"monitor", "fa-heartbeat", "运行状态"},
			tab{"sys", "fa-sliders-h", "系统管理"},
			tab{"users", "fa-users", "用户管理"},
		)
	}
	defaultTab := "paths"
	writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "data": map[string]interface{}{
		"role": role, "default_tab": defaultTab, "tabs": tabs,
	}})
}

// ── 服务器信息 ──

func (h *AdminHandler) HandleServerInfo(w http.ResponseWriter, r *http.Request) {
	host := h.cfg.Server.SelfIP
	if host == "" {
		host = "127.0.0.1"
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "data": map[string]interface{}{
		"host": host,
		"port": h.cfg.Server.Port,
	}})
}

// HandleMonitor 运行监控：队列状态 + runner 状态。
func (h *AdminHandler) HandleMonitor(w http.ResponseWriter, r *http.Request) {
	mode := "no-runner"
	var runners interface{} = []interface{}{}
	if d := h.queue.Dispatcher(); d != nil {
		mode = "cluster"
		runners = d.ListRunnerOverview()
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "data": map[string]interface{}{
		"mode": mode,
		"queue": map[string]interface{}{
			"running":        h.queue.GetRunningCount(),
			"pending":        h.queue.GetPendingCount(),
			"max_concurrent": h.cfg.Sys.MaxConcurrentTasks,
			"max_pending":    h.cfg.Sys.MaxPendingTasks,
		},
		"runner": map[string]interface{}{
			"heartbeat_ms": h.cfg.Runner.HeartbeatMs,
		},
		"control_uptime_ms": time.Since(h.startedAt).Milliseconds(),
		"runners":           runners,
	}})
}

// HandlePromptRefresh 刷新提示词内存缓存并同步访问路径表。
func (h *AdminHandler) HandlePromptRefresh(w http.ResponseWriter, r *http.Request) {
	engine.InitPrompts(h.cfg.Sys.DataDir)
	promptFiles, _ := engine.ScanPromptsDir(h.cfg.Sys.DataDir)
	for _, pf := range promptFiles {
		_ = h.store.UpsertInterface(pf.Path+"-id", pf.Name, pf.Path, "", pf.MtimeMs)
	}
	slog.Info("prompt_cache_refreshed", "count", len(promptFiles))
	writeJSON(w, http.StatusOK, resp(0, "提示词缓存已刷新", "", "", map[string]interface{}{"count": len(promptFiles)}))
}

// HandleDocUtilCacheClear 清空 doc-util 文档解析服务的持久化缓存（控制面代理转发）。
func (h *AdminHandler) HandleDocUtilCacheClear(w http.ResponseWriter, r *http.Request) {
	baseURL, ok := h.store.GetConfigPlain("doc.doc_util_url")
	if !ok || baseURL == "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "未配置 doc.doc_util_url，无法清空缓存", "", "", nil))
		return
	}
	baseURL = strings.TrimRight(baseURL, "/")
	target, err := url.Parse(baseURL + "/cache/clear")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, resp(1001, "doc.doc_util_url 配置非法: "+baseURL, "", "", nil))
		return
	}

	// doc-util 使用自签名 HTTPS 证书，禁用证书校验（与 Agent 侧 curl -k 一致）。
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}

	req, err := http.NewRequest(http.MethodDelete, target.String(), nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, resp(1001, "构造请求失败: "+err.Error(), "", "", nil))
		return
	}
	req.Header.Set("Accept", "application/json")

	upstreamResp, err := client.Do(req)
	if err != nil {
		slog.Warn("doc_util_cache_clear_error", "base_url", baseURL, "err", err.Error())
		writeJSON(w, http.StatusBadGateway, resp(1001, "请求 doc-util 失败: "+err.Error(), "", "", nil))
		return
	}
	defer upstreamResp.Body.Close()
	body, _ := io.ReadAll(upstreamResp.Body)

	if upstreamResp.StatusCode == http.StatusOK {
		slog.Info("doc_util_cache_cleared", "base_url", baseURL, "status", upstreamResp.StatusCode)
		writeJSON(w, http.StatusOK, resp(0, "缓存已清空", "", "", map[string]interface{}{"upstream": mustParseJSON(string(body))}))
		return
	}
	slog.Warn("doc_util_cache_clear_failed", "base_url", baseURL, "status", upstreamResp.StatusCode, "body", string(body))
	writeJSON(w, http.StatusBadGateway, resp(1001, "doc-util 返回错误: "+strconv.Itoa(upstreamResp.StatusCode), "", "", nil))
}

// ── 接口管理 ──

func (h *AdminHandler) HandleListInterfaces(w http.ResponseWriter, r *http.Request) {
	promptFiles, _ := engine.ScanPromptsDir(h.cfg.Sys.DataDir)
	dbIfaces, _ := h.store.ListInterfaces()
	updatedByPath := make(map[string]string, len(dbIfaces))
	for _, iface := range dbIfaces {
		updatedByPath[iface.Path] = iface.UpdatedAt
	}

	var out []map[string]interface{}
	for _, pf := range promptFiles {
		// 「更新时间」以文件系统 mtime 为准（与用户电脑上看到的一致）；
		// 文件已从磁盘删除时无 pf，DB 残留会由同步逻辑清理。
		updated := updatedByPath[pf.Path]
		if pf.MtimeMs > 0 {
			updated = store.TimeFmt(pf.MtimeMs)
		}
		out = append(out, map[string]interface{}{
			"path":       pf.Path,
			"name":       pf.Name,
			"filename":   pf.Filename,
			"prompt":     pf.Content,
			"updated_at": updated,
		})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "data": out})
}

// ── 模拟操作 ──

func (h *AdminHandler) HandleSimulate(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	if err := readJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, resp(1001, "请求体不能为空", "", "", nil))
		return
	}

	path, _ := body["interface_path"].(string)
	if path == "" {
		path, _ = body["path"].(string) // 兼容旧字段
	}
	payload, _ := body["request_body"].(map[string]interface{})
	if payload == nil {
		payload, _ = body["payload"].(map[string]interface{}) // 兼容旧字段
	}
	if path == "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "缺少 interface_path", "", "", nil))
		return
	}
	if payload == nil {
		payload = make(map[string]interface{})
	}
	if _, ok := payload["linkid"]; !ok {
		payload["linkid"] = "mock-" + newToken()[:8]
	}

	// 走与 /api/v1/:path 相同的提交逻辑
	done := make(chan map[string]interface{}, 1)
	go func() {
		w2 := &mockWriter{status: 200}
		req, _ := http.NewRequest("POST", "/api/v1/"+path, nil)
		ph := NewProcessHandler(h.cfg, h.store, h.queue)
		ph.Handle(w2, withBody(req, payload))
		done <- w2.body
	}()

	result := <-done
	var statusCode int
	// 根据 code 决定 HTTP 状态
	if code, ok := result["code"].(float64); ok && code == 0 {
		statusCode = 200
	} else if code, ok := result["code"].(float64); ok && code == 1001 {
		statusCode = 404
	} else {
		statusCode = 400
	}
	writeJSON(w, statusCode, result)
}

// ── 任务监控 ──

func (h *AdminHandler) HandleAdminTasks(w http.ResponseWriter, r *http.Request) {
	page := atoiDefault(r.URL.Query().Get("page"), 1)
	pageSize := atoiDefault(r.URL.Query().Get("page_size"), 10)
	if pageSize > 100 {
		pageSize = 100
	}
	if page < 1 {
		page = 1
	}
	offset := (page - 1) * pageSize

	taskID := r.URL.Query().Get("taskid")
	if taskID == "" {
		taskID = r.URL.Query().Get("task_id")
	}
	tasks, total, err := h.store.ListTasksPaged(taskID, "", offset, pageSize)
	if err != nil {
		writeJSON(w, 500, resp(5000, err.Error(), "", "", nil))
		return
	}

	displayField := h.store.GetConfig("sys.display_field")
	if displayField == "" {
		displayField = h.cfg.Sys.DisplayField
	}

	type taskView struct {
		TaskID        string `json:"task_id"`
		LinkID        string `json:"linkid"`
		SessionID     string `json:"session_id"`
		SessionStatus string `json:"session_status"`
		Title         string `json:"title"`
		Path          string `json:"path"`
		Status        string `json:"status"`
		ErrorMsg      string `json:"error_message"`
		RunnerName    string `json:"runner_name"`
		CreatedAt     string `json:"created_at"`
		StartAt       string `json:"start_at"`
		FinishedAt    string `json:"finished_at"`
	}
	views := make([]taskView, 0, len(tasks))
	for _, t := range tasks {
		sessionStatus := ""
		if t.SessionID != "" {
			if sess, _ := h.store.GetSession(t.SessionID); sess != nil {
				sessionStatus = sess.Status
			} else {
				sessionStatus = "closed"
			}
		}
		runnerName := "-"
		if t.RunnerID != "" {
			if r, _ := h.store.GetRunner(t.RunnerID); r != nil {
				runnerName = r.Name
			}
		}
		views = append(views, taskView{
			TaskID:        t.TaskID,
			LinkID:        t.LinkID,
			SessionID:     t.SessionID,
			SessionStatus: sessionStatus,
			Title:         t.Title,
			Path:          t.Path,
			Status:        string(t.Status),
			ErrorMsg:      t.ErrorMessage,
			RunnerName:    runnerName,
			CreatedAt:     t.CreatedAt,
			StartAt:       t.StartAt,
			FinishedAt:    t.FinishedAt,
		})
	}
	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{
		"items": views, "total": total, "page": page, "page_size": pageSize,
		"display_field": displayField,
	}))
}

func (h *AdminHandler) HandleAdminTaskDetail(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimPrefix(r.URL.Path, "/admin/tasks/")
	task, _ := h.store.GetTaskLog(taskID)
	if task == nil {
		writeJSON(w, 404, resp(1001, "任务不存在: "+taskID, "", "", nil))
		return
	}
	writeJSON(w, 200, resp(0, "success", taskID, task.LinkID, map[string]interface{}{
		"task_id":          task.TaskID,
		"linkid":           task.LinkID,
		"session_id":       task.SessionID,
		"title":            extractTitle(task.RequestBody),
		"path":             task.Path,
		"status":           string(task.Status),
		"request_body":     mustParseJSON(task.RequestBody),
		"request_response": mustParseJSON(task.RequestResponse),
		"prompt":           task.Prompt,
		"sdk_output":       task.SdkOutput,
		"sdk_trace":        h.store.GetSdkTrace(task.TaskID),
		"error_message":    task.ErrorMessage,
		"created_at":       task.CreatedAt,
		"start_at":         task.StartAt,
		"finished_at":      task.FinishedAt,
	}))
}

// HandleAdminTaskCancel 取消任务（支持 pending 和 processing）。
// 与管理后台「任务监控」的停止按钮对应，也供对外 DELETE /api/tasks/:task_id 复用同一逻辑。
func (h *AdminHandler) HandleAdminTaskCancel(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimPrefix(r.URL.Path, "/admin/tasks/")
	if taskID == "" {
		writeJSON(w, 400, resp(1001, "缺少 task_id", "", "", nil))
		return
	}
	task, _ := h.store.GetTaskLog(taskID)
	if task == nil {
		writeJSON(w, 404, resp(1001, "任务不存在", "", "", nil))
		return
	}
	if task.Status != store.StatusPending && task.Status != store.StatusProcessing {
		writeJSON(w, 400, resp(1001, "任务已结束，无法取消", "", task.LinkID, nil))
		return
	}

	switch h.queue.CancelTask(taskID, engine.CancelSourceAdmin) {
	case "processing":
		writeJSON(w, 200, resp(0, "任务停止中", taskID, task.LinkID, nil))
	case "pending":
		_ = h.store.UpdateTaskResult(taskID, map[string]interface{}{
			"status":        string(store.StatusCancelled),
			"error_message": engine.CancelSourceAdminMsg(),
			"finished_at":   store.TimeNowFmt(),
			"finished_ts":   store.TimeNowMs(),
		})
		writeJSON(w, 200, resp(0, "任务已取消", taskID, task.LinkID, nil))
	default:
		writeJSON(w, 400, resp(1001, "未找到可取消的任务", "", task.LinkID, nil))
	}
}

// HandleAdminTaskRerun 重跑任务：复用原 path + request_body，会话策略可选。
// reuse_session=true 沿用原会话（复用上下文）；false（默认）强制新建会话。
func (h *AdminHandler) HandleAdminTaskRerun(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimPrefix(r.URL.Path, "/admin/tasks/")
	taskID = strings.TrimSuffix(taskID, "/rerun")
	taskID = strings.Trim(taskID, "/")
	if taskID == "" {
		writeJSON(w, 400, resp(1001, "缺少 task_id", "", "", nil))
		return
	}

	var req struct {
		ReuseSession bool `json:"reuse_session"`
	}
	_ = readJSON(r, &req)

	task, _ := h.store.GetTaskLog(taskID)
	if task == nil {
		writeJSON(w, 404, resp(1001, "任务不存在", "", "", nil))
		return
	}
	if task.RequestBody == "" {
		writeJSON(w, 400, resp(1001, "原任务缺少请求体，无法重跑", "", task.LinkID, nil))
		return
	}

	var body map[string]interface{}
	if err := json.Unmarshal([]byte(task.RequestBody), &body); err != nil || body == nil {
		writeJSON(w, 400, resp(1001, "原任务请求体解析失败，无法重跑", "", task.LinkID, nil))
		return
	}

	iface, err := h.store.GetInterfaceByPath(task.Path)
	if err != nil || iface == nil {
		writeJSON(w, 404, resp(1001, "接口不存在: "+task.Path, "", task.LinkID, nil))
		return
	}

	// forceNewSession 仅在「不复用会话」时启用；复用则走正常 session_key 提取。
	code, msg, item := h.queue.TryEnqueueOpts(iface, body, task.RequestBody, engine.EnqueueOptions{
		ForceNewSession: !req.ReuseSession,
	})
	if code == 2002 {
		writeJSON(w, http.StatusServiceUnavailable, resp(2002, msg, "", task.LinkID, nil))
		return
	}
	if item == nil {
		writeJSON(w, 500, resp(5000, "入队失败", "", task.LinkID, nil))
		return
	}

	go h.queue.Pump()
	slog.Info("admin_rerun_task_enqueued", "task", taskID, "new_task", item.TaskID, "path", task.Path, "reuse_session", req.ReuseSession)
	writeJSON(w, 200, resp(0, "success", item.TaskID, task.LinkID, map[string]interface{}{
		"task_id": item.TaskID,
	}))
}

// ── SSE 流 ──

func (h *AdminHandler) HandleSessionStream(w http.ResponseWriter, r *http.Request) {
	sessionID := r.URL.Query().Get("session_id")
	if sessionID == "" {
		// 也支持 /admin/sessions/:session_id/stream 形式
		path := strings.TrimPrefix(r.URL.Path, "/admin/sessions/")
		path = strings.TrimSuffix(path, "/stream")
		path = strings.TrimSuffix(path, "/")
		if path != "" && path != r.URL.Path {
			sessionID = path
		}
	}
	if sessionID == "" {
		writeJSON(w, 400, resp(1001, "缺少 session_id", "", "", nil))
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, 500, resp(5000, "SSE not supported", "", "", nil))
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// ── 1. 连接时先发送 snapshot：从 DB 拉取已有历史消息 ──
	sendSSEEvent(w, flusher, h.getSessionSnapshot(sessionID))

	// ── 2. 然后订阅实时事件，滚动推送 ──
	ch, cancel := engine.SubscribeStream(sessionID)
	defer cancel()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			// 将原始通知转换为前端兼容格式
			for _, m := range notificationToFrontend(msg) {
				sendSSEEvent(w, flusher, m)
			}
			if msg.Method == "end" {
				return
			}
		}
	}
}

// getSessionSnapshot 组装 stream 订阅连接时下发的历史快照。
func (h *AdminHandler) getSessionSnapshot(sessionID string) map[string]interface{} {
	return map[string]interface{}{
		"type":     "snapshot",
		"messages": h.fetchSessionSnapshotMessages(sessionID),
	}
}

// fetchSessionSnapshotMessages 返回某 session 的历史消息：
// 远端 runner → 代理读 runner 完整历史；runner 不可达 → 退回 sdk_trace 合并。
func (h *AdminHandler) fetchSessionSnapshotMessages(sessionID string) []map[string]interface{} {
	if session, _ := h.store.GetSession(sessionID); session != nil && session.RunnerID != "" {
		if d := h.queue.Dispatcher(); d != nil {
			if r := d.GetRunnerByID(session.RunnerID); r != nil && r.Status == "up" {
				if code, body, err := d.ProxyGet(r.Addr, "/session/"+sessionID+"/messages"); err == nil && code == http.StatusOK {
					var parsed struct {
						Data struct {
							Messages []map[string]interface{} `json:"messages"`
						} `json:"data"`
					}
					if json.Unmarshal(body, &parsed) == nil && len(parsed.Data.Messages) > 0 {
						return parsed.Data.Messages
					}
				}
			}
		}
	}
	return h.sdkTraceSessionMessages(sessionID)
}

// sdkTraceSessionMessages 从 sdk_trace 合并该 session 的历史消息（runner 不可达时的兜底）。
func (h *AdminHandler) sdkTraceSessionMessages(sessionID string) []map[string]interface{} {
	rawEvents := h.loadSessionEvents(sessionID)
	return convertEventsToFrontend(rawEvents)
}

// loadSessionEvents 从 DB 反序列化 session 对应的全部 sdk_trace。
//
// DSH SDK 没有类似 Claude Agent SDK 的 getSessionMessages() 可以从磁盘会话文件
// 直接读全量历史；每条消息只能从 sdk_traces 表拿到，且 sdk_trace 只在任务
// 结束时才落库。同一 session 被 resume 复用后，历史被拆到多条 task 的 sdk_trace 里，
// 单取最新一条会导致「重新打开只看到实时推送、看不到历史」。因此这里合并该 session
// 名下所有 task 的 sdk_trace，按 task 创建时间升序拼接，并按消息 id 去重（resume
// 重放可能带来重复的 user/assistant 消息）。
func (h *AdminHandler) loadSessionEvents(sessionID string) []map[string]interface{} {
	traces, err := h.store.ListSdkTracesBySession(sessionID)
	if err != nil || len(traces) == 0 {
		// 兜底：老数据可能 session_id 未回填，退回按 task_id 单查
		taskID := strings.TrimPrefix(sessionID, "s-")
		if task, _ := h.store.GetTaskLog(taskID); task == nil {
			return nil
		}
		if s := h.store.GetSdkTrace(taskID); s != "" {
			traces = []store.SdkTrace{{TaskID: taskID, SdkTrace: s}}
		}
		if len(traces) == 0 {
			return nil
		}
	}

	var events []map[string]interface{}
	seen := make(map[string]bool)
	for _, t := range traces {
		if t.SdkTrace == "" {
			continue
		}
		var batch []map[string]interface{}
		if err := json.Unmarshal([]byte(t.SdkTrace), &batch); err != nil {
			continue
		}
		for _, ev := range batch {
			// 去重：优先用消息 id（data.message.id 或 data.id），否则用 type+time 兜底。
			key := eventDedupKey(ev)
			if key != "" {
				if seen[key] {
					continue
				}
				seen[key] = true
			}
			events = append(events, ev)
		}
	}
	return events
}

// eventDedupKey 生成会话事件的去重键；非消息事件返回空（不参与去重，保留原始顺序）。
func eventDedupKey(ev map[string]interface{}) string {
	evType := getStr(ev, "type")
	if evType != "user/message" && evType != "assistant/message" {
		return ""
	}
	data, _ := ev["data"].(map[string]interface{})
	if data == nil {
		return evType + "|" + getStr(ev, "time")
	}
	// assistant/message 内容在 data.message.id；user/message 在 data.id
	id := ""
	if msg, ok := data["message"].(map[string]interface{}); ok {
		id = getStr(msg, "id")
	}
	if id == "" {
		id = getStr(data, "id")
	}
	if id != "" {
		return evType + "|" + id
	}
	return evType + "|" + getStr(ev, "time")
}

// notificationToFrontend 把原始 SDK 通知转换为前端 viewSession 兼容的消息列表
func notificationToFrontend(n harness.Notification) []map[string]interface{} {
	if n.Method == "end" {
		return []map[string]interface{}{{"type": "end"}}
	}
	if n.Method != "session.event" {
		return nil
	}
	ev, _ := n.Payload["event"].(map[string]interface{})
	if ev == nil {
		return nil
	}
	evType := getStr(ev, "type")

	var role string
	switch evType {
	case "user/message":
		role = "user"
	case "assistant/message":
		role = "assistant"
	default:
		return nil // 非对话事件不推给前端
	}

	// 内层 data 包含真正的消息内容
	payload, _ := ev["data"].(map[string]interface{})
	if payload == nil {
		return nil
	}

	var message map[string]interface{}
	if role == "assistant" {
		if m, ok := payload["message"].(map[string]interface{}); ok {
			message = m
		} else {
			message = payload
		}
	} else {
		message = payload
	}
	message = convertMessageToFrontend(message)

	msg := map[string]interface{}{"type": role, "message": message}
	if ts := ev["time"]; ts != nil {
		msg["timestamp"] = formatDshTime(ts)
	}
	return []map[string]interface{}{msg}
}

// formatDshTime 把 dsh 的毫秒时间戳转为 "YYYY-MM-DD HH:MM:SS.SSS" 格式
func formatDshTime(v interface{}) string {
	var ms int64
	switch n := v.(type) {
	case float64:
		ms = int64(n)
	case int64:
		ms = n
	case json.Number:
		ms, _ = n.Int64()
	default:
		return ""
	}
	return time.UnixMilli(ms).Format("2006-01-02 15:04:05.000")
}

// convertMessageToFrontend 把 dsh 的 message 内容块转换为前端 formatSessionMessages 期望的格式。
// dsh 使用 reasoning / tool-call 类型，前端期望 thinking / tool_use。
func convertMessageToFrontend(message map[string]interface{}) map[string]interface{} {
	if message == nil {
		return message
	}
	content, ok := message["content"].([]interface{})
	if !ok {
		return message
	}
	converted := make([]interface{}, 0, len(content))
	for _, raw := range content {
		block, ok := raw.(map[string]interface{})
		if !ok {
			converted = append(converted, raw)
			continue
		}
		bt := getStr(block, "type")
		switch bt {
		case "reasoning":
			// dsh: {type:"reasoning", text:"..."} → 前端: {type:"thinking", thinking:"..."}
			nb := map[string]interface{}{"type": "thinking"}
			if v, ok := block["text"].(string); ok {
				nb["thinking"] = v
			}
			converted = append(converted, nb)
		case "tool-call":
			// dsh: {type:"tool-call", name, arguments(string), id} → 前端: {type:"tool_use", name, input(obj), id}
			nb := map[string]interface{}{"type": "tool_use"}
			if v, ok := block["name"].(string); ok {
				nb["name"] = v
			}
			if v, ok := block["id"].(string); ok {
				nb["id"] = v
			}
			if args, ok := block["arguments"].(string); ok && args != "" {
				var input interface{}
				if err := json.Unmarshal([]byte(args), &input); err == nil {
					nb["input"] = input
				} else {
					nb["input"] = args
				}
			}
			converted = append(converted, nb)
		default:
			converted = append(converted, block)
		}
	}
	out := make(map[string]interface{}, len(message))
	for k, v := range message {
		out[k] = v
	}
	out["content"] = converted
	return out
}

// convertEventsToFrontend 把 sdk_trace 中的事件转为前端格式
func convertEventsToFrontend(rawEvents []map[string]interface{}) []map[string]interface{} {
	var out []map[string]interface{}
	for _, ev := range rawEvents {
		evType := getStr(ev, "type")
		var role string
		switch evType {
		case "user/message":
			role = "user"
		case "assistant/message":
			role = "assistant"
		default:
			continue
		}
		payload, _ := ev["data"].(map[string]interface{})
		if payload == nil {
			continue
		}
		var message map[string]interface{}
		if role == "assistant" {
			if m, ok := payload["message"].(map[string]interface{}); ok {
				message = m
			} else {
				message = payload
			}
		} else {
			message = payload
		}
		message = convertMessageToFrontend(message)
		msg := map[string]interface{}{"type": role, "message": message}
		if ts := ev["time"]; ts != nil {
			msg["timestamp"] = formatDshTime(ts)
		}
		out = append(out, msg)
	}
	return out
}

// ── 审计 (audit) ──

func (h *AdminHandler) HandleAudit(w http.ResponseWriter, r *http.Request) {
	page := atoiDefault(r.URL.Query().Get("page"), 1)
	pageSize := atoiDefault(r.URL.Query().Get("page_size"), 10)
	if pageSize > 100 {
		pageSize = 100
	}
	if page < 1 {
		page = 1
	}
	offset := (page - 1) * pageSize

	taskID := strings.TrimSpace(r.URL.Query().Get("task_id"))
	titleQ := strings.TrimSpace(r.URL.Query().Get("title"))
	sessionKeyQ := strings.TrimSpace(r.URL.Query().Get("session_key"))

	displayField := h.store.GetConfig("sys.display_field")
	if displayField == "" {
		displayField = h.cfg.Sys.DisplayField
	}
	sessionKeyField := h.store.GetConfig("sys.session_key")
	if sessionKeyField == "" {
		sessionKeyField = h.cfg.Sys.SessionKey
	}

	var tasks []store.TaskLog
	var total int
	var err error

	switch {
	case taskID != "":
		// task_id 全局唯一，精确查询
		if t, e := h.store.GetLightByTaskID(taskID); e == nil && t != nil {
			tasks = []store.TaskLog{*t}
			total = 1
		}
	case titleQ != "":
		if displayField == "" {
			writeJSON(w, 400, resp(1002, "未配置任务展示字段，无法按标题查询", "", "", nil))
			return
		}
		tasks, total, err = h.store.ListTasksPagedByTitle(titleQ, offset, pageSize)
	case sessionKeyQ != "":
		if sessionKeyField == "" {
			writeJSON(w, 400, resp(1002, "未配置会话分组字段，无法按会话分组查询", "", "", nil))
			return
		}
		tasks, total, err = h.store.ListTasksPagedBySessionKey(sessionKeyQ, offset, pageSize)
	default:
		tasks, total, err = h.store.ListTasksPaged("", "", offset, pageSize)
	}
	if err != nil {
		writeJSON(w, 500, resp(5000, err.Error(), "", "", nil))
		return
	}

	type auditView struct {
		TaskID     string `json:"task_id"`
		SessionID  string `json:"session_id"`
		Title      string `json:"title"`
		SessionKey string `json:"session_key"`
		Path       string `json:"path"`
		Status     string `json:"status"`
		CreatedAt  string `json:"created_at"`
		FinishedAt string `json:"finished_at"`
	}
	views := make([]auditView, 0, len(tasks))
	for _, t := range tasks {
		views = append(views, auditView{
			TaskID:     t.TaskID,
			SessionID:  t.SessionID,
			Title:      t.Title,
			SessionKey: t.SessionKey,
			Path:       t.Path,
			Status:     string(t.Status),
			CreatedAt:  t.CreatedAt,
			FinishedAt: t.FinishedAt,
		})
	}
	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{
		"items": views, "total": total, "page": page, "page_size": pageSize,
		"display_field": displayField, "session_key_field": sessionKeyField,
	}))
}

func (h *AdminHandler) HandleAuditDetail(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimPrefix(r.URL.Path, "/admin/audit/")
	task, _ := h.store.GetTaskLog(taskID)
	if task == nil {
		writeJSON(w, 404, resp(1001, "任务不存在: "+taskID, "", "", nil))
		return
	}
	writeJSON(w, 200, resp(0, "success", taskID, task.LinkID, map[string]interface{}{
		"task_id":          task.TaskID,
		"linkid":           task.LinkID,
		"session_id":       task.SessionID,
		"title":            extractTitle(task.RequestBody),
		"path":             task.Path,
		"status":           string(task.Status),
		"error_message":    task.ErrorMessage,
		"created_at":       task.CreatedAt,
		"start_at":         task.StartAt,
		"finished_at":      task.FinishedAt,
		"request_body":     mustParseJSON(task.RequestBody),
		"request_response": mustParseJSON(task.RequestResponse),
		"prompt":           task.Prompt,
		"sdk_output":       task.SdkOutput,
		"sdk_trace":        h.store.GetSdkTrace(task.TaskID),
	}))
}

// HandleLinkTimeline 会话处理时间线（按 linkid 聚合所有 task），管理后台内部接口
func (h *AdminHandler) HandleLinkTimeline(w http.ResponseWriter, r *http.Request) {
	// path = /admin/audit/link/:linkid/timeline
	linkID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/audit/link/"), "/timeline")
	linkID = strings.Trim(linkID, "/")
	format := strings.ToLower(r.URL.Query().Get("format"))
	if format == "" {
		format = "json"
	}

	tasks, err := h.store.ListTasksByLinkid(linkID, 0)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, resp(5000, err.Error(), "", linkID, nil))
		return
	}
	if len(tasks) == 0 {
		if format == "html" {
			writeHTML404(w, "该 linkid 下无任务记录")
			return
		}
		if format == "md" {
			writeText(w, http.StatusNotFound, "text/markdown; charset=utf-8", "# 该 linkid 下无任务记录\n")
			return
		}
		writeJSON(w, http.StatusNotFound, resp(1001, "该 linkid 下无任务记录", "", linkID, nil))
		return
	}

	views := make([]historyTaskView, 0, len(tasks))
	for _, t := range tasks {
		views = append(views, historyTaskView{
			TaskID:       t.TaskID,
			SessionID:    t.SessionID,
			Title:        extractTitle(t.RequestBody),
			Path:         t.Path,
			Status:       string(t.Status),
			ErrorMessage: t.ErrorMessage,
			CreatedAt:    t.CreatedAt,
			StartAt:      t.StartAt,
			FinishedAt:   t.FinishedAt,
			Events:       buildOutputOnlyEvents(&t),
		})
	}

	if format == "html" {
		writeText(w, http.StatusOK, "text/html; charset=utf-8", renderHistoryHTML(linkID, views))
		return
	}
	if format == "md" {
		writeText(w, http.StatusOK, "text/markdown; charset=utf-8", renderHistoryMd(linkID, views))
		return
	}

	writeJSON(w, http.StatusOK, resp(0, "success", "", linkID, map[string]interface{}{
		"linkid": linkID,
		"total":  len(views),
		"tasks":  views,
	}))
}

// ── 系统设置 ──

func (h *AdminHandler) HandleSysConfig(w http.ResponseWriter, r *http.Request) {
	name := h.store.GetConfig("sys.name")
	if name == "" {
		name = "AI 数字员工"
	}
	sessionKey := h.store.GetConfig("sys.session_key")
	if sessionKey == "" {
		sessionKey = h.cfg.Sys.SessionKey
	}
	displayField := h.store.GetConfig("sys.display_field")
	if displayField == "" {
		displayField = h.cfg.Sys.DisplayField
	}
	taskMaxDurationMs := h.store.GetConfig("sys.task_max_duration_ms")
	if taskMaxDurationMs == "" {
		taskMaxDurationMs = "1800000"
	}
	hasToken := h.store.GetConfig("api_auth_token") != ""
	authEnabled := h.store.GetConfig("api_auth_enabled") == "1"
	authToken := decryptAPIToken(h.store)
	writeJSON(w, 200, map[string]interface{}{"code": 0, "data": map[string]interface{}{
		"sys": map[string]interface{}{"name": name, "session_key": sessionKey, "display_field": displayField, "task_max_duration_ms": taskMaxDurationMs},
		"api": map[string]interface{}{
			"auth_enabled": authEnabled,
			"auth_token":   authToken, // 明文回显（仅管理员）
			"has_token":    hasToken,
		},
	}})
}

// decryptAPIToken 解密 api_auth_token_enc 存储的 AES-GCM 密文，返回明文；失败返回空串。
func decryptAPIToken(s *store.Store) string {
	raw := s.GetConfig("api_auth_token_enc")
	if raw == "" {
		return ""
	}
	var enc struct {
		Enc string `json:"enc"`
		Iv  string `json:"iv"`
		Tag string `json:"tag"`
	}
	if err := json.Unmarshal([]byte(raw), &enc); err != nil {
		return ""
	}
	return store.DecryptPlain(enc.Enc, enc.Iv, enc.Tag)
}

func (h *AdminHandler) HandleSysConfigSave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Sys struct {
			Name              string `json:"name"`
			SessionKey        string `json:"session_key"`
			DisplayField      string `json:"display_field"`
			TaskMaxDurationMs string `json:"task_max_duration_ms"`
		} `json:"sys"`
		API struct {
			AuthEnabled bool   `json:"auth_enabled"`
			AuthToken   string `json:"auth_token"`
		} `json:"api"`
	}
	if err := readJSON(r, &body); err != nil {
		writeJSON(w, 400, resp(1001, "无效的请求体", "", "", nil))
		return
	}
	if body.Sys.Name != "" {
		_ = h.store.SetConfig("sys.name", strings.TrimSpace(body.Sys.Name), "系统名称")
	}
	if body.Sys.SessionKey != "" {
		_ = h.store.SetConfig("sys.session_key", strings.TrimSpace(body.Sys.SessionKey), "会话分组依据字段（JSON 根路径）")
	} else {
		_ = h.store.DelConfig("sys.session_key")
	}
	if body.Sys.DisplayField != "" {
		_ = h.store.SetConfig("sys.display_field", strings.TrimSpace(body.Sys.DisplayField), "任务展示字段（JSON 根路径）")
	} else {
		_ = h.store.DelConfig("sys.display_field")
	}
	// 任务最大执行时长（毫秒）：取值钳制在 [10, 60] 分钟之间，非法值回默认。
	if body.Sys.TaskMaxDurationMs != "" {
		if n, err := strconv.Atoi(body.Sys.TaskMaxDurationMs); err == nil {
			if n < engine.TaskMaxDurationMinMs {
				n = engine.TaskMaxDurationMinMs
			}
			if n > engine.TaskMaxDurationMaxMs {
				n = engine.TaskMaxDurationMaxMs
			}
			_ = h.store.SetConfig("sys.task_max_duration_ms", strconv.Itoa(n), "任务最大执行时长（毫秒，10~60 分钟）")
		}
	}
	if strings.TrimSpace(body.API.AuthToken) != "" {
		token := strings.TrimSpace(body.API.AuthToken)
		// 校验用：仅存 SHA-256 哈希，不落明文
		hash := hashApiToken(token)
		_ = h.store.SetConfig("api_auth_token", hash, "对外 API 认证 Token（SHA-256 哈希）")
		// 回显用：AES-GCM 加密副本（密钥在 data/secrets.key）
		enc, iv, tag := store.EncryptPlain(token)
		encJSON, _ := json.Marshal(map[string]string{"enc": enc, "iv": iv, "tag": tag})
		_ = h.store.SetConfig("api_auth_token_enc", string(encJSON), "对外 API 认证 Token（AES-GCM 密文，用于回显）")
	}
	// 保存 api_auth_enabled 开关状态
	_ = h.store.SetConfig("api_auth_enabled", boolToStr(body.API.AuthEnabled), "对外 API 认证开关")
	writeJSON(w, 200, resp(0, "保存成功", "", "", nil))
}

// ── 用户管理 ──

func (h *AdminHandler) HandleUsers(w http.ResponseWriter, r *http.Request) {
	users, _ := h.store.ListUsers()
	type userView struct {
		ID        int    `json:"id"`
		UserName  string `json:"user_name"`
		Role      int    `json:"role"`
		Note      string `json:"note"`
		CreatedAt string `json:"created_at"`
	}
	views := make([]userView, 0, len(users))
	for _, u := range users {
		views = append(views, userView{ID: u.ID, UserName: u.Username, Role: u.Role, Note: u.Note, CreatedAt: u.CreatedAt})
	}
	writeJSON(w, 200, resp(0, "success", "", "", views))
}

func (h *AdminHandler) HandleUserCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserName string `json:"user_name"`
		UserPwd  string `json:"user_pwd"`
		Role     int    `json:"role"`
		Note     string `json:"note"`
	}
	if err := readJSON(r, &body); err != nil || body.UserName == "" || body.UserPwd == "" {
		writeJSON(w, 400, resp(1001, "用户名和密码不能为空", "", "", nil))
		return
	}
	if err := validatePasswordStrength(body.UserPwd); err != "" {
		writeJSON(w, 400, resp(1001, err, "", "", nil))
		return
	}
	if existing, _ := h.store.GetUser(body.UserName); existing != nil {
		writeJSON(w, 409, resp(1001, "用户名已存在", "", "", nil))
		return
	}
	hash, err := store.HashPassword(body.UserPwd)
	if err != nil {
		writeJSON(w, 500, resp(1001, "创建失败", "", "", nil))
		return
	}
	role := 0
	if body.Role == 1 {
		role = 1
	}
	if _, err := h.store.CreateUser(body.UserName, hash, role, body.Note); err != nil {
		writeJSON(w, 500, resp(1001, "创建失败", "", "", nil))
		return
	}
	writeJSON(w, 200, resp(0, "添加成功", "", "", nil))
}

func (h *AdminHandler) HandleUserDelete(w http.ResponseWriter, r *http.Request) {
	username := strings.TrimPrefix(r.URL.Path, "/admin/users/")
	if username == "" {
		writeJSON(w, 400, resp(1001, "缺少用户名", "", "", nil))
		return
	}
	if username == "admin" {
		writeJSON(w, 400, resp(1001, "不能删除 admin 用户", "", "", nil))
		return
	}
	if !h.store.DeleteUser(username) {
		writeJSON(w, 404, resp(1001, "用户不存在", "", "", nil))
		return
	}
	writeJSON(w, 200, resp(0, "已删除", "", "", nil))
}

// ── 配置 CSV ──

func (h *AdminHandler) HandlePromptConfig(w http.ResponseWriter, r *http.Request) {
	reveal := r.URL.Query().Get("reveal") == "1"
	rows := h.store.ListConfigRows(reveal)
	writeJSON(w, 200, map[string]interface{}{"code": 0, "data": map[string]interface{}{"rows": rows, "count": len(rows)}})
}

func (h *AdminHandler) HandlePromptConfigTemplate(w http.ResponseWriter, r *http.Request) {
	csv := ""
	templatePaths := []string{
		filepath.Join(h.cfg.AssetsDir(), "cfg.csv.template"), // Docker 镜像（第2类资源）
		filepath.Join(h.cfg.Sys.DataDir, "cfg.csv.template"), // 开发模式兼容
		"cfg.csv.template",
	}
	for _, p := range templatePaths {
		if data, err := os.ReadFile(p); err == nil {
			csv = string(data)
			break
		}
	}
	if csv == "" {
		csv = "key,value,说明\n"
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="prompt-config-template.csv"`)
	// BOM for Excel UTF-8 compatibility
	_, _ = w.Write([]byte{0xEF, 0xBB, 0xBF})
	_, _ = w.Write([]byte(csv))
}

func (h *AdminHandler) HandlePromptConfigUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		writeJSON(w, 400, resp(1001, "解析上传失败", "", "", nil))
		return
	}
	f, _, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, 400, resp(1001, "缺少上传文件", "", "", nil))
		return
	}
	defer f.Close()

	reader := csv.NewReader(f)
	records, err := reader.ReadAll()
	if err != nil {
		writeJSON(w, 400, resp(1001, "CSV解析失败: "+err.Error(), "", "", nil))
		return
	}

	var rows []store.ConfigRow
	var keys []string
	lineNo := 1 // csv.NewReader 已跳过了第一行（header），但我们循环访问
	for _, rec := range records {
		lineNo++
		// 跳过空行和注释行
		if len(rec) == 0 {
			continue
		}
		// 此行不是标准格式，可能只有一列
		if len(rec) < 2 {
			continue
		}
		key := strings.TrimSpace(rec[0])
		val := strings.TrimSpace(rec[1])
		// 跳过 CSV 表头重复行
		if key == "key" && val == "value" {
			continue
		}
		if key == "" || val == "" {
			continue
		}
		// 敏感检测：key 以 .token/.key/.secret/.password 或 _token/_key/_secret/_password 结尾
		isSecret := false
		for _, suffix := range []string{"token", "secret", "password", "key"} {
			if strings.HasSuffix(key, "_"+suffix) || strings.HasSuffix(key, "."+suffix) {
				isSecret = true
				break
			}
		}
		note := ""
		if len(rec) >= 3 {
			note = strings.TrimSpace(rec[2])
		}
		rows = append(rows, store.ConfigRow{Key: key, Value: val, IsSecret: isSecret, Note: note})
		keys = append(keys, key)
	}

	if len(rows) == 0 {
		writeJSON(w, 400, resp(1001, "CSV 文件中没有有效数据行", "", "", nil))
		return
	}

	_ = h.store.ClearConfigRows()
	if err := h.store.ImportConfigRows(rows); err != nil {
		writeJSON(w, 500, resp(5000, "保存失败: "+err.Error(), "", "", nil))
		return
	}
	slog.Info("imported config rows", "count", len(rows))
	writeJSON(w, 200, resp(0, "导入成功", "", "", map[string]interface{}{"imported": len(rows), "keys": keys}))
}

// validatePromptConfigKey 校验 prompt_config key 格式，合法返回空字符串，否则返回错误信息。
// 与 dp-agt 的 validatePromptConfigKey 规则一致。
func validatePromptConfigKey(key string) string {
	if key == "" {
		return "key 不能为空"
	}
	if len(key) > 128 {
		return "key 长度不能超过 128 个字符"
	}
	if ok, _ := regexp.MatchString(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`, key); !ok {
		return "key 只能包含字母、数字、下划线、点号和连字符，且必须以字母或数字开头"
	}
	if regexp.MustCompile(`(?i)^dp_`).MatchString(key) {
		return "key 不能以 DP_ 开头（前缀由系统自动添加）"
	}
	if strings.Contains(key, "{{") || strings.Contains(key, "}}") {
		return "key 不能包含 {{ 或 }} 占位符标记"
	}
	return ""
}

// HandlePromptConfigItem 新增/更新单个配置项（页面直接添加环境变量，无需编辑 CSV）
func (h *AdminHandler) HandlePromptConfigItem(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key   string `json:"key"`
		Value string `json:"value"`
		Note  string `json:"note"`
	}
	if err := readJSON(r, &body); err != nil {
		writeJSON(w, 400, resp(1001, "请求体解析失败", "", "", nil))
		return
	}
	key := strings.TrimSpace(body.Key)
	note := strings.TrimSpace(body.Note)

	if msg := validatePromptConfigKey(key); msg != "" {
		writeJSON(w, 400, resp(1001, msg, "", "", nil))
		return
	}
	if body.Value == "" {
		writeJSON(w, 400, resp(1001, "value 不能为空", "", "", nil))
		return
	}

	if err := h.store.UpsertConfigItem(key, body.Value, note); err != nil {
		writeJSON(w, 500, resp(5000, "保存失败: "+err.Error(), "", "", nil))
		return
	}
	slog.Info("prompt config item upserted", "key", key)
	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{"key": key}))
}

// HandlePromptConfigItemDelete 删除单个配置项
func (h *AdminHandler) HandlePromptConfigItemDelete(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/admin/prompt-config/item/")
	if key == "" {
		writeJSON(w, 400, resp(1001, "缺少 key", "", "", nil))
		return
	}
	if !h.store.DeleteConfigItem(key) {
		writeJSON(w, 404, resp(1001, "配置项不存在", "", "", nil))
		return
	}
	slog.Info("prompt config item deleted", "key", key)
	writeJSON(w, 200, resp(0, "已删除", "", "", nil))
}

// ── 数据管理（仅管理员） ──

// HandleDataTables 返回可管理的数据表清单与行数。
func (h *AdminHandler) HandleDataTables(w http.ResponseWriter, r *http.Request) {
	tables := []map[string]interface{}{
		{
			"id": "sessions", "label": "会话表（sessions）",
			"note":  "会话与 linkid 的映射，删除后同一 linkid 再提交会新建会话",
			"count": h.store.CountSessions(),
		},
		{
			"id": "task_logs", "label": "任务日志表（task_logs）",
			"note":  "任务执行记录、时间线等审计数据（不含 sdk_trace）",
			"count": h.store.CountTasks(),
		},
		{
			"id": "sdk_traces", "label": "SDK Trace 表（sdk_traces）",
			"note":  "Agent SDK 全量消息流 JSON，体积大，独立存储",
			"count": h.store.CountSdkTraces(),
		},
	}
	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{"tables": tables}))
}

// HandleDataTableQuery 按 task_id 或 linkid 精确查询任务（轻量列，不含大字段）。
func (h *AdminHandler) HandleDataTableQuery(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(r.URL.Query().Get("task_id"))
	linkID := strings.TrimSpace(r.URL.Query().Get("linkid"))
	if taskID == "" && linkID == "" {
		writeJSON(w, 400, resp(1001, "必须指定 task_id 或 linkid", "", "", nil))
		return
	}

	var tasks []store.TaskLog
	if taskID != "" {
		task, _ := h.store.GetTaskLog(taskID)
		if task != nil {
			tasks = []store.TaskLog{*task}
		}
	} else {
		tasks, _ = h.store.ListTasksByLinkid(linkID, 50)
	}

	if len(tasks) == 0 {
		writeJSON(w, 404, resp(1001, "未找到匹配的任务", "", linkID, nil))
		return
	}

	type item struct {
		TaskID     string `json:"task_id"`
		LinkID     string `json:"linkid"`
		SessionID  string `json:"session_id"`
		Title      string `json:"title"`
		Path       string `json:"path"`
		Status     string `json:"status"`
		CreatedAt  string `json:"created_at"`
		StartAt    string `json:"start_at"`
		FinishedAt string `json:"finished_at"`
	}
	items := make([]item, 0, len(tasks))
	for _, t := range tasks {
		items = append(items, item{
			TaskID:     t.TaskID,
			LinkID:     t.LinkID,
			SessionID:  t.SessionID,
			Title:      extractTitle(t.RequestBody),
			Path:       t.Path,
			Status:     string(t.Status),
			CreatedAt:  t.CreatedAt,
			StartAt:    t.StartAt,
			FinishedAt: t.FinishedAt,
		})
	}
	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{
		"total": len(items), "items": items,
	}))
}

// HandleDataTableLatest 返回最新 N 条任务（SDK Trace tab 默认列表用）。
func (h *AdminHandler) HandleDataTableLatest(w http.ResponseWriter, r *http.Request) {
	limit := atoiDefault(r.URL.Query().Get("limit"), 5)
	if limit > 50 {
		limit = 50
	}
	tasks, err := h.store.ListLatestTasks(limit)
	if err != nil {
		writeJSON(w, 500, resp(5000, err.Error(), "", "", nil))
		return
	}
	type item struct {
		TaskID     string `json:"task_id"`
		LinkID     string `json:"linkid"`
		SessionID  string `json:"session_id"`
		Title      string `json:"title"`
		Path       string `json:"path"`
		Status     string `json:"status"`
		CreatedAt  string `json:"created_at"`
		StartAt    string `json:"start_at"`
		FinishedAt string `json:"finished_at"`
	}
	items := make([]item, 0, len(tasks))
	for _, t := range tasks {
		items = append(items, item{
			TaskID:     t.TaskID,
			LinkID:     t.LinkID,
			SessionID:  t.SessionID,
			Title:      extractTitle(t.RequestBody),
			Path:       t.Path,
			Status:     string(t.Status),
			CreatedAt:  t.CreatedAt,
			StartAt:    t.StartAt,
			FinishedAt: t.FinishedAt,
		})
	}
	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{
		"total": len(items), "items": items,
	}))
}

// HandleDataTableSdkTrace 导出单条任务的 sdk_trace 为 <taskid>.json。
// 路由为 /admin/data-tables/task_logs/sdk-trace?task_id=xxx（精确匹配，避免子树 308 重定向）。
func (h *AdminHandler) HandleDataTableSdkTrace(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(r.URL.Query().Get("task_id"))
	if taskID == "" {
		writeJSON(w, 400, resp(1001, "缺少 task_id", "", "", nil))
		return
	}
	task, _ := h.store.GetTaskLog(taskID)
	if task == nil {
		writeJSON(w, 404, resp(1001, "任务不存在", "", "", nil))
		return
	}
	sdkTrace := h.store.GetSdkTrace(taskID)
	if sdkTrace == "" {
		writeJSON(w, 404, resp(1001, "该任务无 sdk_trace 数据", "", task.LinkID, nil))
		return
	}

	// 过滤 SDK 内部记账事件（system/message），与前端展示/导出保持一致。
	exportTrace := filterTraceEvents(sdkTrace)

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+taskID+`.json"`)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(exportTrace)))
	_, _ = w.Write([]byte(exportTrace))
	slog.Info("data_task_sdk_trace_exported", "task_id", taskID, "linkid", task.LinkID, "trace_len", len(exportTrace))
}

// filterTraceEvents 过滤 sdk_trace 中无业务价值的 SDK 内部事件（system/message）。
// 与 Claude SDK 的 system 类型消息对应，DSH SDK 的等价事件类型为 system/message。
// 非 JSON 或非数组时原样返回。
func filterTraceEvents(raw string) string {
	var arr []map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &arr); err != nil {
		return raw
	}
	filtered := make([]map[string]interface{}, 0, len(arr))
	for _, m := range arr {
		if getStr(m, "type") == "system/message" {
			continue
		}
		filtered = append(filtered, m)
	}
	if len(filtered) == len(arr) {
		return raw
	}
	out, err := json.Marshal(filtered)
	if err != nil {
		return raw
	}
	return string(out)
}

// HandleDataTableClear 清空整张表（sessions / task_logs / sdk_traces）。
func (h *AdminHandler) HandleDataTableClear(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/admin/data-tables/")
	id = strings.Trim(id, "/")
	if id != "sessions" && id != "task_logs" && id != "sdk_traces" {
		writeJSON(w, 404, resp(1001, "不支持的表", "", "", nil))
		return
	}

	countOf := func(tid string) int {
		switch tid {
		case "sessions":
			return h.store.CountSessions()
		case "task_logs":
			return h.store.CountTasks()
		case "sdk_traces":
			return h.store.CountSdkTraces()
		}
		return 0
	}

	before := countOf(id)
	if before == 0 {
		writeJSON(w, 200, resp(0, "表已是空的", "", "", map[string]interface{}{"deleted": 0}))
		return
	}

	deleted := 0
	switch id {
	case "sessions":
		sessions, _ := h.store.ListAllSessions()
		for _, sess := range sessions {
			workDir := engine.SessionWorkDir(h.cfg.RuntimeTasksDir(), sess.SessionID)
			if _, err := os.Stat(workDir); err == nil {
				_ = os.RemoveAll(workDir)
			}
		}
		if err := h.store.ClearSessions(); err == nil {
			deleted = before
		}
	case "task_logs":
		if err := h.store.ClearTasks(); err == nil {
			deleted = before
		}
	case "sdk_traces":
		if err := h.store.ClearSdkTraces(); err == nil {
			deleted = before
		}
	}

	slog.Info("data_table_cleared", "table", id, "deleted", deleted)
	writeJSON(w, 200, resp(0, "已清空", "", "", map[string]interface{}{"deleted": deleted}))
}

// HandleDataTableVacuum 压缩数据库（VACUUM），回收清空表后未释放的磁盘空间。
func (h *AdminHandler) HandleDataTableVacuum(w http.ResponseWriter, r *http.Request) {
	dbPath := filepath.Join(h.cfg.Sys.DataDir, "app.db")
	beforeSize := int64(0)
	if st, err := os.Stat(dbPath); err == nil {
		beforeSize = st.Size()
	}

	if err := func() error {
		db := h.store.DB()
		// VACUUM 要求 journal_mode 非 WAL，先切 DELETE，完成后切回 WAL。
		if _, err := db.Exec("PRAGMA journal_mode = DELETE"); err != nil {
			return err
		}
		if _, err := db.Exec("VACUUM"); err != nil {
			return err
		}
		_, _ = db.Exec("PRAGMA journal_mode = WAL")
		return nil
	}(); err != nil {
		slog.Error("vacuum_failed", "error", err.Error())
		writeJSON(w, 500, resp(1001, "压缩失败: "+err.Error(), "", "", nil))
		return
	}

	afterSize := int64(0)
	if st, err := os.Stat(dbPath); err == nil {
		afterSize = st.Size()
	}
	shrunk := beforeSize - afterSize
	pct := "0"
	if beforeSize > 0 {
		pct = fmt.Sprintf("%.1f", float64(shrunk)/float64(beforeSize)*100)
	}
	slog.Info("vacuum_ok", "before", beforeSize, "after", afterSize, "shrunk", shrunk, "pct", pct)
	msg := fmt.Sprintf("压缩完成：%s → %s，回收 %s（%s%%）",
		fmtSize(beforeSize), fmtSize(afterSize), fmtSize(maxInt64(0, shrunk)), pct)
	writeJSON(w, 200, resp(0, msg, "", "", map[string]interface{}{
		"before": beforeSize, "after": afterSize, "shrunk": shrunk,
	}))
}

// fmtSize 把字节数格式化为人类可读字符串。
func fmtSize(bytes int64) string {
	if bytes < 1024 {
		return fmt.Sprintf("%d B", bytes)
	}
	if bytes < 1048576 {
		return fmt.Sprintf("%.1f KB", float64(bytes)/1024)
	}
	return fmt.Sprintf("%.1f MB", float64(bytes)/1048576)
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// ── Prompt Tar ──

func (h *AdminHandler) HandlePromptTarDownload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", "attachment; filename=prompts.tar.gz")
	gw := gzip.NewWriter(w)
	defer gw.Close()
	tw := tar.NewWriter(gw)
	defer tw.Close()

	// 遍历 prompts/ 目录
	_ = filepath.Walk("prompts", func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		tw.WriteHeader(&tar.Header{
			Name: strings.TrimPrefix(path, "prompts/"),
			Size: int64(len(data)),
			Mode: 0644,
		})
		tw.Write(data)
		return nil
	})
}

func (h *AdminHandler) HandlePromptPreview(w http.ResponseWriter, r *http.Request) {
	type fv struct {
		File      string `json:"file"`
		Raw       string `json:"raw"`
		Mtime     string `json:"mtime"`
		Variables []struct {
			Type  string `json:"type"`
			Label string `json:"label"`
			Hint  string `json:"hint"`
		} `json:"variables"`
	}
	var out []fv

	// 环境变量名 → { key, note } 反向映射（与 engine.KeyToEnvName / BuildBusinessEnv 保持一致）
	envMap := make(map[string]struct{ key, note string })
	for _, row := range h.store.ListConfigRows(false) {
		envMap[engine.KeyToEnvName(row.Key)] = struct{ key, note string }{row.Key, row.Note}
	}
	// 兼容别名（与 engine.BuildBusinessEnv 保持一致；避开 DSH SDK 的 *_TOKEN 清洗）
	envMap["DP_DOC_FILE_URL_AUTH"] = struct{ key, note string }{"doc.file_url_token", "文件下载 Bearer Token"}
	envMap["DP_DOC_AUDIT_AUTH"] = struct{ key, note string }{"doc_audit.token", "文档审核服务 Token"}
	envMap["DP_CALLBACK_AUTH"] = struct{ key, note string }{"callback.token", "回调 Token"}
	envMap["DP_AGENT_STORE_AUTH"] = struct{ key, note string }{"agent_store.api_token", "数据共享鉴权 Token"}

	extractVariables := func(content string) []struct {
		Type  string `json:"type"`
		Label string `json:"label"`
		Hint  string `json:"hint"`
	} {
		seen := make(map[string]bool)
		var vars []struct {
			Type  string `json:"type"`
			Label string `json:"label"`
			Hint  string `json:"hint"`
		}
		add := func(t, label, hint string) {
			if seen[label] {
				return
			}
			seen[label] = true
			vars = append(vars, struct {
				Type  string `json:"type"`
				Label string `json:"label"`
				Hint  string `json:"hint"`
			}{t, label, hint})
		}

		// 1) {{...}} 占位符
		rePH := regexp.MustCompile(`\{\{([^}]+)\}\}`)
		for _, m := range rePH.FindAllStringSubmatch(content, -1) {
			inner := strings.TrimSpace(m[1])
			if sec := regexp.MustCompile(`^section:([\w-]+):([\w.]+)$`).FindStringSubmatch(inner); sec != nil {
				add("section", inner, fmt.Sprintf("片段 %s，由变量 %s 触发", sec[1], sec[2]))
			} else if strings.HasPrefix(inner, "request.") {
				add("request", inner, "请求变量")
			} else if inner == "task_id" {
				add("task", inner, "任务编号")
			} else {
				add("config", inner, "系统变量")
			}
		}

		// 2) shell 环境变量引用 $ENV / ${ENV}
		reEnv := regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}|\$[A-Za-z_][A-Za-z0-9_]*`)
		for _, ref := range reEnv.FindAllString(content, -1) {
			name := strings.TrimPrefix(strings.TrimPrefix(ref, "${"), "$")
			name = strings.TrimPrefix(name, "$")
			name = strings.TrimSuffix(name, "}")
			// 跳过 SDK 网关自身变量，仅保留业务相关环境变量
			if strings.HasPrefix(name, "ANTHROPIC_") || name == "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC" ||
				name == "CLAUDE_CODE_ATTRIBUTION_HEADER" || name == "CLAUDE_CODE_AUTO_MODE_SERVER" {
				continue
			}
			hint := "环境变量"
			if info, ok := envMap[name]; ok {
				hint = info.key
				if info.note != "" {
					hint += " — " + info.note
				}
			}
			add("env", "${"+name+"}", hint)
		}
		return vars
	}

	// 直接遍历 prompts/ 目录，返回所有 .md 文件（包括 claude-md.md、sections/*.md）
	// 与 ScanPromptsDir 不同：预览要展示所有模板文件，而非仅暴露为访问路径的文件。
	candidates := []string{"prompts", filepath.Join(h.cfg.Sys.DataDir, "..", "prompts")}
	for _, dir := range candidates {
		abs, _ := filepath.Abs(dir)
		if st, err := os.Stat(abs); err != nil || !st.IsDir() {
			continue
		}
		_ = filepath.Walk(abs, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			if !strings.HasSuffix(info.Name(), ".md") {
				return nil
			}
			rel, _ := filepath.Rel(abs, path)
			data, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			raw := string(data)
			mtime := ""
			if st, err := os.Stat(path); err == nil {
				mtime = st.ModTime().Format(time.RFC3339)
			}
			out = append(out, fv{File: rel, Raw: raw, Mtime: mtime, Variables: extractVariables(raw)})
			return nil
		})
		break
	}

	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{"previews": out}))
}

// HandlePromptTarUpload 上传 tar/zip 包并替换 prompts/ 目录
func (h *AdminHandler) HandlePromptTarUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		writeJSON(w, 400, resp(1001, "请求体太大", "", "", nil))
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, 400, resp(1001, "缺少上传文件", "", "", nil))
		return
	}
	defer file.Close()

	// 检查 CSV 已配置
	if len(h.store.ListConfigRows(false)) == 0 {
		writeJSON(w, 400, resp(1001, "请先上传 CSV 配置文件（步骤 1），再进行步骤 2", "", "", nil))
		return
	}
	validKeys := h.store.AllConfigKeysSet()
	builtinKeys := []string{"request.body", "request.linkid", "request.files",
		"request.form_data", "request.approval_history"}
	for _, k := range builtinKeys {
		validKeys[k] = true
	}

	buf, err := io.ReadAll(file)
	if err != nil {
		writeJSON(w, 400, resp(1001, "读取文件失败", "", "", nil))
		return
	}

	files, extractErr := extractArchiveWithMtime(buf, hdr.Filename)
	if extractErr != "" {
		writeJSON(w, 400, resp(1001, extractErr, "", "", nil))
		return
	}
	if files == nil {
		writeJSON(w, 400, resp(1001, "无法解压文件。支持的格式：.tar / .tar.gz / .tgz / .zip", "", "", nil))
		return
	}
	if len(files) == 0 {
		writeJSON(w, 400, resp(1001, "包内没有 .md 文件", "", "", nil))
		return
	}

	// 校验模板中引用的系统变量是否已配置（仅提示，不阻断上传）
	var warnings []string
	rePH := regexp.MustCompile(`\{\{([^}]+)\}\}`)
	for name, entry := range files {
		content := entry.content
		for _, m := range rePH.FindAllStringSubmatch(content, -1) {
			inner := strings.TrimSpace(m[1])
			if strings.HasPrefix(inner, "section:") || strings.HasPrefix(inner, "request.") {
				continue
			}
			if !validKeys[inner] {
				warnings = append(warnings, name+": 系统变量 {{"+inner+"}} 未在系统变量配置中配置")
			}
		}
	}

	// 替换 prompts/ 目录
	promptsDir := "prompts"
	if _, err := os.Stat(promptsDir); err == nil {
		os.RemoveAll(promptsDir)
	}
	os.MkdirAll(promptsDir, 0755)
	for name, entry := range files {
		dest := filepath.Join(promptsDir, name)
		os.MkdirAll(filepath.Dir(dest), 0755)
		os.WriteFile(dest, []byte(entry.content), 0644)
		// 还原归档内文件的原始修改时间，避免解压后统一变成「上传时间」
		if entry.mtimeMs > 0 {
			mt := time.UnixMilli(entry.mtimeMs)
			_ = os.Chtimes(dest, mt, mt)
		}
	}

	// 重新扫描并同步 interfaces
	engine.InitPrompts(h.cfg.Sys.DataDir)
	promptFiles, _ := engine.ScanPromptsDir(h.cfg.Sys.DataDir)
	for _, pf := range promptFiles {
		_ = h.store.UpsertInterface(pf.Path+"-id", pf.Name, pf.Path, "", pf.MtimeMs)
	}

	fileList := make([]string, 0, len(files))
	for k := range files {
		fileList = append(fileList, k)
	}
	slog.Info("prompt archive uploaded", "files", len(fileList), "warnings", len(warnings))
	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{"files": fileList, "total": len(fileList), "warnings": warnings}))
}

// ── 记忆管理 ──

func (h *AdminHandler) HandleMemoryList(w http.ResponseWriter, r *http.Request) {
	items := engine.ListMemories(h.cfg.Sys.DataDir)
	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{"items": items, "count": len(items)}))
}

func (h *AdminHandler) HandleMemoryContent(w http.ResponseWriter, r *http.Request) {
	filename := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/memory/"), "/content")
	content, ok := engine.GetMemory(h.cfg.Sys.DataDir, filename)
	if !ok {
		writeJSON(w, 404, resp(1001, "记忆文件不存在", "", "", nil))
		return
	}
	kind := "md"
	if strings.HasSuffix(strings.ToLower(filename), ".db") {
		kind = "db"
	}
	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{
		"filename": filename,
		"content":  content,
		"kind":     kind,
		"hash":     contentHash(content),
	}))
}

// HandleMemoryDbPreview 只读预览 .db 记忆文件（表清单 + 分页数据）。
func (h *AdminHandler) HandleMemoryDbPreview(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/admin/memory/")
	filename := strings.TrimSuffix(path, "/db-preview")
	if !strings.HasSuffix(strings.ToLower(filename), ".db") {
		writeJSON(w, 400, resp(1001, "仅支持预览 .db 文件", "", "", nil))
		return
	}
	table := r.URL.Query().Get("table")
	page := atoiDefault(r.URL.Query().Get("page"), 1)
	pageSize := atoiDefault(r.URL.Query().Get("page_size"), 10)
	data, err := engine.PreviewMemoryDb(h.cfg.Sys.DataDir, filename, table, page, pageSize)
	if err != nil {
		slog.Warn("memory_db_preview_failed", "filename", filename, "table", table, "err", err)
		writeJSON(w, 400, resp(1001, "无法预览数据库: "+err.Error(), "", "", nil))
		return
	}
	if data == nil {
		writeJSON(w, 404, resp(1001, "记忆文件不存在", "", "", nil))
		return
	}
	writeJSON(w, 200, resp(0, "success", "", "", data))
}

// HandleMemoryUpdate 在线保存单个记忆 .md 文件（新建或更新；乐观锁：基于内容哈希的冲突检测，同提示词编辑）。
// 仅支持 .md 文本编辑；.db 为二进制，不支持在线编辑。
func (h *AdminHandler) HandleMemoryUpdate(w http.ResponseWriter, r *http.Request) {
	filename := strings.TrimPrefix(r.URL.Path, "/admin/memory/")
	if strings.HasSuffix(strings.ToLower(filename), ".db") {
		writeJSON(w, 400, resp(1001, "仅支持编辑 .md 记忆文件", "", "", nil))
		return
	}
	var body struct {
		Content  string `json:"content"`
		BaseHash string `json:"base_hash"`
		Force    bool   `json:"force"`
	}
	if err := readJSON(r, &body); err != nil {
		writeJSON(w, 400, resp(1001, "无效的请求体", "", "", nil))
		return
	}
	if body.Content == "" {
		writeJSON(w, 400, resp(1001, "缺少 content", "", "", nil))
		return
	}

	current, exists := engine.GetMemory(h.cfg.Sys.DataDir, filename)
	isNew := !exists

	// 已存在文件：乐观锁冲突检测（必须带 base_hash 才能更新，避免「新建」静默覆盖）
	if !isNew {
		currentHash := contentHash(current)
		if !body.Force && body.BaseHash == "" {
			writeJSON(w, 400, resp(1001, "文件已存在: "+filename, "", "", nil))
			return
		}
		if !body.Force && body.BaseHash != "" && body.BaseHash != currentHash {
			writeJSON(w, 409, resp(1001, "文件已被他人修改，保存失败", "", "", map[string]interface{}{
				"filename": filename, "content": current, "hash": currentHash,
			}))
			return
		}
	}

	// 规模校验：与上传保持一致（单文件 ≤ 100KB，总量 ≤ 2MB）
	bytes := int64(len(body.Content))
	if bytes > 100*1024 {
		writeJSON(w, 400, resp(1001,
			fmt.Sprintf("文件超过单文件上限 100KB（当前 %.1fKB），请精简内容后重试", float64(bytes)/1024), "", "", nil))
		return
	}
	othersTotal := int64(0)
	for _, m := range engine.ListMemories(h.cfg.Sys.DataDir) {
		if m.Filename != filename {
			othersTotal += m.Size
		}
	}
	if othersTotal+bytes > 2*1024*1024 {
		writeJSON(w, 400, resp(1001, "记忆库总量将超过上限 2MB，请精简内容", "", "", nil))
		return
	}

	safe, err := engine.SaveMemory(h.cfg.Sys.DataDir, filename, body.Content)
	if err != nil {
		slog.Error("memory_save_failed", "filename", filename, "err", err)
		writeJSON(w, 500, resp(1001, "写入失败，请检查服务端目录权限", "", "", nil))
		return
	}

	username := ""
	if u, _ := currentUser(r); u != "" {
		username = u
	}
	ip := clientIP(r)
	slog.Info("memory_saved", "by", username, "from_ip", ip, "filename", safe, "is_new", isNew, "force", body.Force)

	// 保存后自动全量推送到所有已配置的 runner（新 session 才生效；失败不阻塞保存结果）
	h.syncMemoryToRunners()

	msg := "保存成功"
	if isNew {
		msg = "创建成功，下一个新任务生效"
	}
	writeJSON(w, 200, resp(0, msg, "", "", map[string]interface{}{
		"filename": safe,
		"hash":     contentHash(body.Content),
	}))
}

func (h *AdminHandler) HandleMemoryUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		writeJSON(w, 400, resp(1001, "请求体太大", "", "", nil))
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, 400, resp(1001, "缺少上传文件", "", "", nil))
		return
	}
	defer file.Close()

	// 记忆库规模限制：单文件 ≤ 100KB，文件数 ≤ 20，总量 ≤ 2MB。
	// 索引表会注入每个任务的提示词，文件过多会拖长上下文；单文件过大读取时会吃掉大量 token。
	const (
		maxSingleBytes = 100 * 1024
		maxFiles       = 20
		maxTotalBytes  = 2 * 1024 * 1024
	)

	engine.EnsureMemoryDir(h.cfg.Sys.DataDir)
	existing := engine.ListMemories(h.cfg.Sys.DataDir)
	existingTotal := int64(0)
	for _, m := range existing {
		existingTotal += m.Size
	}

	// 还原中文文件名（multipart 按 latin1 解码）
	filename := decodeUploadFilename(hdr.Filename)

	data, err := io.ReadAll(file)
	if err != nil {
		writeJSON(w, 400, resp(1001, "读取文件失败", "", "", nil))
		return
	}

	// 收集待写入的 .md / .db 文件内容
	type pendingFile struct {
		name    string
		content string // .md 为 utf8 文本；.db 为 base64 编码二进制
	}
	var pending []pendingFile

	lower := strings.ToLower(filename)
	switch {
	case strings.HasSuffix(lower, ".md"):
		pending = append(pending, pendingFile{name: filename, content: string(data)})
	case strings.HasSuffix(lower, ".db"):
		pending = append(pending, pendingFile{name: filename, content: base64.StdEncoding.EncodeToString(data)})
	case strings.HasSuffix(lower, ".xmind"):
		// 将 .xmind 脑图转为 Markdown，存为同名 .md
		md, err := engine.XmindToMarkdown(data)
		if err != nil {
			writeJSON(w, 400, resp(1001, err.Error(), "", "", nil))
			return
		}
		mdName := filename[:len(filename)-len(".xmind")] + ".md"
		pending = append(pending, pendingFile{name: mdName, content: md})
	case strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz") ||
		strings.HasSuffix(lower, ".tar") || strings.HasSuffix(lower, ".zip"):
		// 复用 extractMemoryArchive 解压，支持 .md + .db。
		entries, errMsg := extractMemoryArchive(data, filename)
		if errMsg != "" {
			writeJSON(w, 400, resp(1001, errMsg, "", "", nil))
			return
		}
		for _, e := range entries {
			pending = append(pending, pendingFile{name: e.name, content: e.content})
		}
	default:
		writeJSON(w, 400, resp(1001, "仅支持 .md / .db / .xmind / .tar.gz / .tgz / .zip 文件", "", "", nil))
		return
	}

	// 校验：单文件大小
	for _, p := range pending {
		bytes := int64(len(p.content))
		if bytes > maxSingleBytes {
			writeJSON(w, 400, resp(1001, fmt.Sprintf("文件「%s」超过单文件上限 100KB（当前 %.1fKB），请精简内容后重试", p.name, float64(bytes)/1024), "", "", nil))
			return
		}
	}

	// 校验：文件数量（按文件名去重后的增量）
	existingNames := make(map[string]bool)
	for _, m := range existing {
		existingNames[m.Filename] = true
	}
	newCount := 0
	for _, p := range pending {
		if !existingNames[p.name] {
			newCount++
		}
	}
	if len(existing)+newCount > maxFiles {
		writeJSON(w, 400, resp(1001, fmt.Sprintf("记忆文件数将超过上限 %d 个（当前 %d 个，本次新增 %d 个），请合并或删除部分文件", maxFiles, len(existing), newCount), "", "", nil))
		return
	}

	// 校验：总字节数
	incomingTotal := int64(0)
	for _, p := range pending {
		incomingTotal += int64(len(p.content))
	}
	existingKeptTotal := int64(0)
	for _, m := range existing {
		overwritten := false
		for _, p := range pending {
			if p.name == m.Filename {
				overwritten = true
				break
			}
		}
		if !overwritten {
			existingKeptTotal += m.Size
		}
	}
	if existingKeptTotal+incomingTotal > maxTotalBytes {
		writeJSON(w, 400, resp(1001, fmt.Sprintf("记忆库总量将超过上限 2MB（当前 %.1fKB，本次新增 %.1fKB），请精简内容", float64(existingKeptTotal)/1024, float64(incomingTotal)/1024), "", "", nil))
		return
	}

	var uploaded []string
	for _, p := range pending {
		safe, err := engine.SaveMemory(h.cfg.Sys.DataDir, p.name, p.content)
		if err != nil {
			continue
		}
		uploaded = append(uploaded, safe)
	}

	if len(uploaded) == 0 {
		writeJSON(w, 400, resp(1001, "没有有效的文件", "", "", nil))
		return
	}
	h.syncMemoryToRunners()
	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{"files": uploaded, "total": len(uploaded)}))
}

func (h *AdminHandler) HandleMemoryDelete(w http.ResponseWriter, r *http.Request) {
	filename := strings.TrimPrefix(r.URL.Path, "/admin/memory/")
	if ok := engine.DeleteMemory(h.cfg.Sys.DataDir, filename); !ok {
		writeJSON(w, 404, resp(1001, "记忆文件不存在", "", "", nil))
		return
	}
	h.syncMemoryToRunners()
	writeJSON(w, 200, resp(0, "已删除", "", "", nil))
}

// HandleMemoryClear 清空全部记忆文件。
func (h *AdminHandler) HandleMemoryClear(w http.ResponseWriter, r *http.Request) {
	items := engine.ListMemories(h.cfg.Sys.DataDir)
	deleted := 0
	for _, it := range items {
		if engine.DeleteMemory(h.cfg.Sys.DataDir, it.Filename) {
			deleted++
		}
	}
	h.syncMemoryToRunners()
	writeJSON(w, 200, resp(0, "已清空", "", "", map[string]interface{}{"deleted": deleted}))
}

// HandleMemorySync 手动强制同步：把控制面记忆库推送到所有已配置的 runner。
func (h *AdminHandler) HandleMemorySync(w http.ResponseWriter, r *http.Request) {
	result := h.syncMemoryToRunners()
	writeJSON(w, 200, resp(0, "success", "", "", result))
}

// syncMemoryToRunners 全量推送到所有已配置 runner（逐个尝试、逐个报告）。
func (h *AdminHandler) syncMemoryToRunners() map[string]interface{} {
	d := h.queue.Dispatcher()
	runners, _ := h.store.ListRunners()
	total := len(runners)
	ok := 0
	failed := 0
	down := 0
	details := make([]map[string]interface{}, 0, total)

	files := engine.ReadAllMemories(h.cfg.Sys.DataDir)
	targetDir, _ := filepath.Abs(engine.MemoryDir(h.cfg.Sys.DataDir))

	for _, r := range runners {
		if r.Status == "down" {
			down++
		}
		detail := map[string]interface{}{"runner": r.Name, "status": r.Status, "ok": true}
		if d == nil {
			detail["ok"] = false
			detail["error"] = "无可用的 runner 调度器"
			failed++
		} else if err := d.SyncMemory(r.Addr, targetDir, files); err != nil {
			detail["ok"] = false
			detail["error"] = err.Error()
			failed++
		} else {
			ok++
		}
		details = append(details, detail)
	}
	slog.Info("memory_sync_done", "total", total, "ok", ok, "failed", failed, "down", down)
	return map[string]interface{}{
		"total": total, "ok": ok, "failed": failed, "down": down, "details": details,
	}
}

// decodeUploadFilename 还原 multer/busboy 对中文文件名的 latin1→UTF-8 解码问题
func decodeUploadFilename(name string) string {
	if name == "" {
		return name
	}
	// Go 的 multipart 已经按 UTF-8 解码，通常无需处理；这里兜底转一次（对纯 ASCII 无副作用）
	return name
}

// HandleSessionMessages 一次性拉取会话历史
func (h *AdminHandler) HandleSessionMessages(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/admin/sessions/")
	path = strings.TrimSuffix(path, "/messages")
	path = strings.TrimSuffix(path, "/")
	sessionID := path
	if sessionID == "" {
		writeJSON(w, 400, resp(1001, "缺少 session_id", "", "", nil))
		return
	}

	// 会话在远端 runner 上：转发到 runner 读会话历史。
	if session, _ := h.store.GetSession(sessionID); session != nil && session.RunnerID != "" && h.queue.Dispatcher() != nil {
		if h.proxyToRunner(w, r, session.RunnerID, "/session/"+sessionID+"/messages") {
			return
		}
	}

	// runner 不可达时的兜底：从 sdk_trace 合并该 session 的历史消息。
	messages := h.sdkTraceSessionMessages(sessionID)

	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{
		"session_id": sessionID,
		"messages":   messages,
	}))
}

// ── 任务审计 / trace / link log ──

func (h *AdminHandler) HandleTaskTrace(w http.ResponseWriter, r *http.Request) {
	taskID := r.URL.Query().Get("taskid")
	task, _ := h.store.GetTaskLog(taskID)
	if task == nil {
		writeJSON(w, 404, resp(1001, "任务不存在: "+taskID, "", "", nil))
		return
	}
	writeJSON(w, 200, resp(0, "success", taskID, task.LinkID, map[string]interface{}{
		"task_id":       task.TaskID,
		"linkid":        task.LinkID,
		"path":          task.Path,
		"status":        task.Status,
		"request_body":  mustParseJSON(task.RequestBody),
		"prompt":        task.Prompt,
		"sdk_output":    task.SdkOutput,
		"sdk_trace":     h.store.GetSdkTrace(task.TaskID),
		"error_message": task.ErrorMessage,
		"created_at":    task.CreatedAt,
		"start_at":      task.StartAt,
		"finished_at":   task.FinishedAt,
	}))
}

func (h *AdminHandler) HandleTaskLog(w http.ResponseWriter, r *http.Request) {
	h.HandleTaskTrace(w, r)
}

func (h *AdminHandler) HandleLinkLog(w http.ResponseWriter, r *http.Request) {
	linkID := strings.TrimPrefix(r.URL.Path, "/api/task/link/log/")
	task, _ := h.store.GetLatestTaskByLinkid(linkID)
	if task == nil {
		writeJSON(w, 404, resp(1001, "无该 linkid 的任务记录", "", linkID, nil))
		return
	}
	writeJSON(w, 200, resp(0, "success", task.TaskID, linkID, map[string]interface{}{
		"task_id":       task.TaskID,
		"linkid":        task.LinkID,
		"path":          task.Path,
		"status":        task.Status,
		"request_body":  mustParseJSON(task.RequestBody),
		"prompt":        task.Prompt,
		"sdk_output":    task.SdkOutput,
		"sdk_trace":     h.store.GetSdkTrace(task.TaskID),
		"error_message": task.ErrorMessage,
		"created_at":    task.CreatedAt,
		"start_at":      task.StartAt,
		"finished_at":   task.FinishedAt,
	}))
}

// ── 会话管理 ──

func (h *AdminHandler) HandleSessions(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(r.URL.Query().Get("task_id"))
	page := atoiDefault(r.URL.Query().Get("page"), 1)
	if page < 1 {
		page = 1
	}
	pageSize := atoiDefault(r.URL.Query().Get("page_size"), 10)
	if pageSize > 100 {
		pageSize = 100
	}
	if pageSize < 1 {
		pageSize = 10
	}

	var items []store.Session
	var total int

	if taskID != "" {
		// 会话表无 task_id，经 task_logs 中转：task_id → session_id → session。
		if task, _ := h.store.GetTaskLog(taskID); task != nil && task.SessionID != "" {
			if sess, _ := h.store.GetSession(task.SessionID); sess != nil {
				items = []store.Session{*sess}
				total = 1
			}
		}
	} else {
		var err error
		items, total, err = h.store.ListSessionsPaged((page-1)*pageSize, pageSize)
		if err != nil {
			writeJSON(w, 500, resp(5000, err.Error(), "", "", nil))
			return
		}
	}
	if items == nil {
		items = []store.Session{}
	}
	writeJSON(w, 200, map[string]interface{}{"code": 0, "data": map[string]interface{}{
		"total": total, "page": page, "page_size": pageSize, "items": items,
	}})
}

func (h *AdminHandler) HandleSessionDelete(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimPrefix(r.URL.Path, "/admin/sessions/")
	session, _ := h.store.GetSession(sessionID)
	if session == nil {
		writeJSON(w, 404, resp(1001, "会话不存在", "", "", nil))
		return
	}

	// 逻辑删除（控制面 DB 状态必须始终由控制面维护）：
	// 该 session_key / session_id 下未完成任务标记为 cancelled，session 标记为 closed。
	cancelled := h.store.CancelBySessionKey(session.SessionKey)
	cancelled += h.queue.CancelBySessionKeyInQueue(session.SessionKey)
	cancelled += h.queue.CancelBySessionIDInQueue(sessionID)
	h.store.CloseSession(sessionID)

	// 会话在远端 runner 上：转发删除（runner 侧删 workdir + 会话历史 + 取消在跑任务）。
	// 转发失败不阻塞（磁盘文件残留，后续 cleanup / resume 降级兜底）。
	if session.RunnerID != "" && h.queue.Dispatcher() != nil {
		if h.proxyToRunner(w, r, session.RunnerID, "/session/"+sessionID) {
			slog.Info("session_deleted", "session", sessionID, "session_key", session.SessionKey, "cancelled_tasks", cancelled, "runner", session.RunnerID)
			return
		}
	}

	// 本地模式 / runner 不可达：删本地工作目录。
	workDir := engine.SessionWorkDir(h.cfg.RuntimeTasksDir(), sessionID)
	if _, err := os.Stat(workDir); err == nil {
		_ = os.RemoveAll(workDir)
	}
	slog.Info("session_deleted", "session", sessionID, "session_key", session.SessionKey, "cancelled_tasks", cancelled)
	writeJSON(w, 200, resp(0, "已删除", "", "", nil))
}

// ── 会话工作目录文件浏览 ──

// HandleSessionFiles 递归列出会话工作目录下的所有文件，返回扁平数组。
func (h *AdminHandler) HandleSessionFiles(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/sessions/"), "/files")
	sessionID = strings.Trim(sessionID, "/")
	if sessionID == "" {
		writeJSON(w, 400, resp(1001, "缺少 session_id", "", "", nil))
		return
	}
	session, _ := h.store.GetSession(sessionID)
	if session == nil {
		writeJSON(w, 404, resp(1001, "会话不存在", "", "", nil))
		return
	}

	// 会话在远端 runner 上：转发到 runner。
	if session.RunnerID != "" && h.queue.Dispatcher() != nil {
		if r := h.proxyToRunner(w, r, session.RunnerID, "/session/"+sessionID+"/files"); r {
			return
		}
		// 转发失败回退本地（runner 可能已下线，本地目录为空）。
	}

	workDir := h.sessionWorkDir(session)
	if _, err := os.Stat(workDir); err != nil {
		writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{"workDir": workDir, "files": []interface{}{}}))
		return
	}

	type fileEntry struct {
		Path       string `json:"path"`
		Size       int64  `json:"size"`
		IsDir      bool   `json:"isDir"`
		ModifiedAt string `json:"modifiedAt"`
	}
	entries := make([]fileEntry, 0)

	var walkDir func(dir, prefix string)
	walkDir = func(dir, prefix string) {
		items, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, item := range items {
			name := item.Name()
			if strings.HasPrefix(name, ".") {
				continue // 跳过隐藏文件
			}
			full := filepath.Join(dir, name)
			rel := prefix + name
			info, err := os.Lstat(full)
			if err != nil {
				continue
			}
			if info.IsDir() {
				entries = append(entries, fileEntry{Path: rel + "/", Size: 0, IsDir: true, ModifiedAt: info.ModTime().Format(time.RFC3339)})
				walkDir(full, rel+"/")
			} else {
				entries = append(entries, fileEntry{Path: rel, Size: info.Size(), IsDir: false, ModifiedAt: info.ModTime().Format(time.RFC3339)})
			}
		}
	}
	walkDir(workDir, "")

	// 排序：目录在前，文件在后；同类按名称排序
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return entries[i].Path < entries[j].Path
	})

	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{"workDir": workDir, "files": entries}))
}

// HandleSessionFileContent 读取会话工作目录下的文件内容（文本文件返回 JSON 供预览）。
func (h *AdminHandler) HandleSessionFileContent(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/sessions/"), "/file-content")
	sessionID = strings.Trim(sessionID, "/")
	relPath := r.URL.Query().Get("path")
	if sessionID == "" {
		writeJSON(w, 400, resp(1001, "缺少 session_id", "", "", nil))
		return
	}
	if relPath == "" {
		writeJSON(w, 400, resp(1001, "缺少 path 参数", "", "", nil))
		return
	}

	session, _ := h.store.GetSession(sessionID)
	if session == nil {
		writeJSON(w, 404, resp(1001, "会话不存在", "", "", nil))
		return
	}

	// 会话在远端 runner 上：转发到 runner。
	if session.RunnerID != "" && h.queue.Dispatcher() != nil {
		if r := h.proxyToRunner(w, r, session.RunnerID, "/session/"+sessionID+"/file-content?path="+url.QueryEscape(relPath)); r {
			return
		}
	}

	workDir := h.sessionWorkDir(session)
	fullPath, ok := h.safeWorkPath(workDir, relPath)
	if !ok {
		writeJSON(w, 403, resp(1001, "路径非法", "", "", nil))
		return
	}
	info, err := os.Lstat(fullPath)
	if err != nil || info.IsDir() {
		writeJSON(w, 404, resp(1001, "文件不存在", "", "", nil))
		return
	}

	// 大小限制：超过 2MB 拒绝预览，提示下载
	if info.Size() > 2*1024*1024 {
		writeJSON(w, 413, resp(1001, "文件过大，请使用下载", "", "", nil))
		return
	}

	base := filepath.Base(fullPath)
	kind := previewKindForName(base)
	if kind == "" {
		writeJSON(w, 415, resp(1001, "该文件类型不支持预览", "", "", nil))
		return
	}

	if kind == "image" {
		data, err := os.ReadFile(fullPath)
		if err != nil {
			writeJSON(w, 415, resp(1001, "无法读取文件", "", "", nil))
			return
		}
		mime := imageMime(strings.TrimPrefix(strings.ToLower(filepath.Ext(base)), "."))
		dataURL := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
		writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{
			"path": relPath, "size": info.Size(), "kind": kind, "mime": mime, "content": dataURL,
		}))
		return
	}

	data, err := os.ReadFile(fullPath)
	if err != nil || !isTextFile(data) {
		writeJSON(w, 415, resp(1001, "无法读取为文本文件", "", "", nil))
		return
	}
	writeJSON(w, 200, resp(0, "success", "", "", map[string]interface{}{
		"path": relPath, "size": info.Size(), "kind": kind, "content": string(data),
	}))
}

// HandleSessionFileDownload 下载会话工作目录下的任意文件。
func (h *AdminHandler) HandleSessionFileDownload(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/sessions/"), "/file-download")
	sessionID = strings.Trim(sessionID, "/")
	relPath := r.URL.Query().Get("path")
	if sessionID == "" {
		writeJSON(w, 400, resp(1001, "缺少 session_id", "", "", nil))
		return
	}
	if relPath == "" {
		writeJSON(w, 400, resp(1001, "缺少 path 参数", "", "", nil))
		return
	}

	session, _ := h.store.GetSession(sessionID)
	if session == nil {
		writeJSON(w, 404, resp(1001, "会话不存在", "", "", nil))
		return
	}

	// 会话在远端 runner 上：转发到 runner 下载。
	if session.RunnerID != "" && h.queue.Dispatcher() != nil {
		if r := h.proxyToRunner(w, r, session.RunnerID, "/session/"+sessionID+"/file-download?path="+url.QueryEscape(relPath)); r {
			return
		}
	}

	workDir := h.sessionWorkDir(session)
	fullPath, ok := h.safeWorkPath(workDir, relPath)
	if !ok {
		writeJSON(w, 403, resp(1001, "路径非法", "", "", nil))
		return
	}
	info, err := os.Lstat(fullPath)
	if err != nil || info.IsDir() {
		writeJSON(w, 404, resp(1001, "文件不存在", "", "", nil))
		return
	}

	basename := filepath.Base(fullPath)
	w.Header().Set("Content-Disposition", `attachment; filename="`+url.PathEscape(basename)+`"`)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", info.Size()))
	http.ServeFile(w, r, fullPath)
}

// HandleSessionFileRaw 以原始二进制流返回可预览 PDF（原生 .pdf 或 .doc/.docx 经 doc-util 转 PDF）。
// 供前端 pdf.js 直接渲染，避免把 PDF base64 化后塞进 JSON 造成的体积膨胀与 data URL 限制。
func (h *AdminHandler) HandleSessionFileRaw(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/sessions/"), "/file-raw")
	sessionID = strings.Trim(sessionID, "/")
	relPath := r.URL.Query().Get("path")
	if sessionID == "" {
		writeJSON(w, 400, resp(1001, "缺少 session_id", "", "", nil))
		return
	}
	if relPath == "" {
		writeJSON(w, 400, resp(1001, "缺少 path 参数", "", "", nil))
		return
	}

	session, _ := h.store.GetSession(sessionID)
	if session == nil {
		writeJSON(w, 404, resp(1001, "会话不存在", "", "", nil))
		return
	}

	base := filepath.Base(relPath)
	ext := strings.ToLower(filepath.Ext(base))
	ext = strings.TrimPrefix(ext, ".")
	isWord := ext == "doc" || ext == "docx"
	isPdf := ext == "pdf"
	if !isWord && !isPdf {
		writeJSON(w, 415, resp(1001, "该文件类型不支持原始 PDF 预览", "", "", nil))
		return
	}

	// 拉取原始文件字节：本机直读，远端经 runner file-download。
	var fileBuf []byte
	if session.RunnerID != "" && h.queue.Dispatcher() != nil {
		fileBuf = h.downloadFromRunner(session, relPath)
		if fileBuf == nil {
			writeJSON(w, 502, resp(1001, "从 runner 下载文件失败", "", "", nil))
			return
		}
	} else {
		workDir := h.sessionWorkDir(session)
		fullPath, ok := h.safeWorkPath(workDir, relPath)
		if !ok {
			writeJSON(w, 403, resp(1001, "路径非法", "", "", nil))
			return
		}
		info, err := os.Lstat(fullPath)
		if err != nil || info.IsDir() {
			writeJSON(w, 404, resp(1001, "文件不存在", "", "", nil))
			return
		}
		if info.Size() > 20*1024*1024 {
			writeJSON(w, 413, resp(1001, "文件过大，请使用下载", "", "", nil))
			return
		}
		fileBuf, err = os.ReadFile(fullPath)
		if err != nil {
			writeJSON(w, 415, resp(1001, "无法读取文件", "", "", nil))
			return
		}
	}

	// Word 文档 → 转 PDF；原生 PDF 直接下发。
	pdfBuf := fileBuf
	engine := "direct"
	if isWord {
		docUtilURL, ok := h.store.GetConfigPlain("doc.doc_util_url")
		if !ok || docUtilURL == "" {
			writeJSON(w, 400, resp(1001, "未配置 doc.doc_util_url，无法在线预览 Word 文档", "", "", nil))
			return
		}
		var err error
		pdfBuf, err = convertViaDocUtil(fileBuf, base, docUtilURL, "/convert/pdf", "application/pdf")
		if err != nil {
			writeJSON(w, 502, resp(1001, "预览失败: "+err.Error(), "", "", nil))
			return
		}
		engine = "libreoffice"
	}

	slog.Info("file_preview_engine", "engine", engine, "session_id", sessionID, "path", relPath, "src_size", len(fileBuf), "pdf_size", len(pdfBuf))

	asAttachment := r.URL.Query().Get("download") == "1" || r.URL.Query().Get("download") == "true"
	pdfName := strings.TrimSuffix(base, filepath.Ext(base)) + ".pdf"
	w.Header().Set("Content-Type", "application/pdf")
	disp := "inline"
	if asAttachment {
		disp = "attachment"
	}
	w.Header().Set("Content-Disposition", disp+"; filename*=UTF-8''"+url.PathEscape(pdfName))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(pdfBuf)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdfBuf)
}

// downloadFromRunner 从持有该 session 的 runner 下载文件原始字节（不走 JSON 解析）。
func (h *AdminHandler) downloadFromRunner(session *store.Session, relPath string) []byte {
	d := h.queue.Dispatcher()
	if d == nil {
		return nil
	}
	runner := d.GetRunnerByID(session.RunnerID)
	if runner == nil || runner.Status != "up" {
		return nil
	}
	code, body, err := d.ProxyGet(runner.Addr, "/session/"+url.PathEscape(session.SessionID)+"/file-download?path="+url.QueryEscape(relPath))
	if err != nil || code != http.StatusOK {
		return nil
	}
	return body
}

// convertViaDocUtil 调 doc-util 的 multipart 文件转换接口，返回二进制结果字节。
func convertViaDocUtil(fileBuf []byte, filename, docUtilURL, convertPath, acceptType string) ([]byte, error) {
	target, err := url.Parse(strings.TrimRight(docUtilURL, "/") + convertPath)
	if err != nil {
		return nil, fmt.Errorf("doc-util 地址非法: %w", err)
	}

	// 构造 multipart/form-data
	boundary := "----DocUtilBoundary" + strconv.FormatInt(time.Now().UnixNano(), 10)
	header := []byte("--" + boundary + "\r\nContent-Disposition: form-data; name=\"file\"; filename=\"" + filename + "\"\r\nContent-Type: application/octet-stream\r\n\r\n")
	footer := []byte("\r\n--" + boundary + "--\r\n")
	body := append(append(header, fileBuf...), footer...)

	req, err := http.NewRequest(http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	req.Header.Set("Accept", acceptType)

	// doc-util 使用自签名 HTTPS 证书，禁用证书校验（与 Agent 侧 curl -k 一致）。
	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		Timeout:   60 * time.Second,
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		msg := string(data)
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, fmt.Errorf("doc-util 返回 %d: %s", resp.StatusCode, msg)
	}
	return data, nil
}

// safeWorkPath 校验相对路径并拼接为工作目录下的绝对路径，防止路径穿越。
func (h *AdminHandler) safeWorkPath(workDir, relPath string) (string, bool) {
	full := filepath.Join(workDir, filepath.Clean(relPath))
	workDirAbs, _ := filepath.Abs(workDir)
	fullAbs, _ := filepath.Abs(full)
	if fullAbs != workDirAbs && !strings.HasPrefix(fullAbs, workDirAbs+string(filepath.Separator)) {
		return "", false
	}
	return full, true
}

// isTextFile 粗略判断内容是否可作为 UTF-8 文本预览（不含 NUL 字节）。
func isTextFile(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	return !bytes.Contains(data, []byte{0})
}

// previewKindForName 判断文件可预览类型（image/text/空=不可预览）。
func previewKindForName(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if ext == "" {
		return ""
	}
	ext = strings.TrimPrefix(ext, ".")
	switch ext {
	case "png", "jpg", "jpeg", "gif", "webp", "bmp", "ico":
		return "image"
	case "md", "txt", "json", "yml", "yaml", "log", "csv", "tsv",
		"html", "htm", "xml", "js", "ts", "jsx", "tsx", "css", "scss", "less",
		"sh", "bat", "py", "java", "c", "cpp", "h", "go", "rs", "sql",
		"toml", "ini", "env", "conf", "properties":
		return "text"
	}
	return ""
}

// imageMime 图片扩展名 → MIME。
func imageMime(ext string) string {
	switch strings.ToLower(ext) {
	case "png":
		return "image/png"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	case "bmp":
		return "image/bmp"
	case "ico":
		return "image/x-icon"
	}
	return "application/octet-stream"
}

// HandleSessionChat 会话续聊（debug 用）：复用原 session 上下文，派发回持有该 session 的 runner 执行。
func (h *AdminHandler) HandleSessionChat(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	// path = /admin/sessions/:session_id/chat
	parts := strings.Split(strings.TrimPrefix(path, "/admin/sessions/"), "/")
	if len(parts) < 2 || parts[1] != "chat" {
		writeJSON(w, 400, resp(1001, "缺少 session_id", "", "", nil))
		return
	}
	sessionID := parts[0]

	var body struct {
		Message string `json:"message"`
	}
	if err := readJSON(r, &body); err != nil || body.Message == "" {
		writeJSON(w, 400, resp(1001, "缺少 message", "", "", nil))
		return
	}

	session, _ := h.store.GetSession(sessionID)
	if session == nil {
		writeJSON(w, 404, resp(1001, "会话不存在", "", "", nil))
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, 500, resp(5000, "SSE not supported", "", "", nil))
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// 续聊必须派回持有该 session 的 runner：session 历史与 workdir 都在那台 runner 本地。
	h.streamChatOnRunner(w, flusher, r, sessionID, session.SessionKey, session.RunnerID, sessionID, body.Message)
}

// HandleChatNew 新建聊天：不绑定公文，发送首条消息并流式返回。新 session 在 runner 上创建。
func (h *AdminHandler) HandleChatNew(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Message string `json:"message"`
	}
	if err := readJSON(r, &body); err != nil || body.Message == "" {
		writeJSON(w, 400, resp(1001, "缺少 message", "", "", nil))
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, 500, resp(5000, "SSE not supported", "", "", nil))
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	linkid := "chat-" + newToken()[:8]
	sessionID := "s-" + linkid

	// 新聊天会话不复用业务上下文：session_key 为空，每次独立会话。
	h.streamChatOnRunner(w, flusher, r, sessionID, "", "", "", body.Message)
}

// streamChatOnRunner 把聊天（新建/续聊）派发到 runner 并流式转发为前端可渲染的 SSE。
//
//   - sessionID 为控制面预生成的会话 id（新建与续聊都复用该 id 作为 runner 工作目录名）。
//   - resumeID 非空时，runner 先 session/resume 恢复历史上下文；为空则新建。
//   - runnerID 非空表示会话亲和（续聊），优先派回该 runner。
func (h *AdminHandler) streamChatOnRunner(w http.ResponseWriter, flusher http.Flusher, r *http.Request, sessionID, sessionKey, preferredRunnerID, resumeID, message string) {
	d := h.queue.Dispatcher()
	if d == nil {
		sendSSEEvent(w, flusher, map[string]interface{}{"type": "error", "message": "未配置 runner 调度器"})
		return
	}
	selected := d.SelectRunner(preferredRunnerID)
	if selected == nil {
		sendSSEEvent(w, flusher, map[string]interface{}{"type": "error", "message": "无可用 runner"})
		return
	}

	// 新建聊天需要下发 CLAUDE.md 内容（runner 侧仅在文件缺失时写盘）；
	// 续聊不覆盖既有 CLAUDE.md。
	claudeMd := ""
	if resumeID == "" {
		claudeMd = engine.BuildClaudeMdContent(h.store, h.cfg.RawConfig(), h.cfg.Sys.DataDir)
	}

	req := runner.RunRequest{
		TaskID:          "chat-" + newToken()[:8],
		LinkID:          sessionID,
		SessionID:       sessionID,
		Prompt:          message,
		ClaudeMd:        claudeMd,
		ResumeSessionID: resumeID,
		WorkdirHint:     runner.SanitizeDirName(sessionID),
		SDKOptions: runner.SDKOptions{
			Model:                      h.cfg.LLM.Model,
			TimeoutMs:                  h.cfg.LLM.TimeoutMs,
			DisableNonessentialTraffic: h.cfg.LLM.DisableNonessentialTraffic,
		},
		Env: h.queue.BuildRunnerEnv(),
	}

	d.MarkDispatched(selected.ID)
	defer d.MarkFinished(selected.ID)

	// onFrame 与 onEnd 由 StreamRun 的同一读取 goroutine 串行调用，无需加锁。
	endSessionID := ""
	resultErr := ""

	done := make(chan struct{})
	abort := d.StreamRun(selected.Addr, req, func(frame runner.RunFrame) {
		switch frame.Type {
		case "session":
			if frame.SessionID != "" {
				endSessionID = frame.SessionID
				_ = h.store.UpsertSessionByKey(frame.SessionID, sessionKey, selected.ID)
			}
		case "resume_gone":
			if frame.SessionID != "" {
				_ = h.store.CloseSession(frame.SessionID)
			}
		case "msg":
			var n harness.Notification
			if err := json.Unmarshal(frame.Notification, &n); err == nil {
				for _, m := range notificationToFrontend(n) {
					sendSSEEvent(w, flusher, m)
				}
			}
		case "result":
			if frame.Result != nil {
				if frame.Result.SessionID != "" {
					endSessionID = frame.Result.SessionID
				}
				if frame.Result.ErrorMessage != "" {
					resultErr = frame.Result.ErrorMessage
				}
			}
		}
	}, func(err error) {
		defer close(done)
		if resultErr != "" {
			sendSSEEvent(w, flusher, map[string]interface{}{"type": "error", "message": resultErr})
			return
		}
		if err != nil {
			sendSSEEvent(w, flusher, map[string]interface{}{"type": "error", "message": err.Error()})
			return
		}
		sendSSEEvent(w, flusher, map[string]interface{}{"type": "end", "session_id": endSessionID})
	})

	// 等待流结束；客户端断开则中止 runner 上的任务并等其收尾。
	select {
	case <-r.Context().Done():
		abort()
		<-done
	case <-done:
	}
}

// ── 服务器信息（公开） ──

func (h *AdminHandler) HandleInfo(w http.ResponseWriter, r *http.Request) {
	name := h.store.GetConfig("sys.name")
	if name == "" {
		name = "AI 数字员工"
	}
	writeJSON(w, 200, map[string]interface{}{"code": 0, "data": map[string]interface{}{
		"sys_name": name,
	}})
}

// ── helpers ──

func sendSSEEvent(w http.ResponseWriter, flusher http.Flusher, v map[string]interface{}) {
	data, _ := json.Marshal(v)
	fmt.Fprintf(w, "data: %s\n\n", string(data))
	flusher.Flush()
}

func maskIfPresent(s string) string {
	if s == "" {
		return ""
	}
	if len(s) <= 8 {
		return "****"
	}
	return s[:4] + "****" + s[len(s)-4:]
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return def
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func boolToStr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// extractTitle 从 request_body JSON 中提取标题
func extractTitle(requestBody string) string {
	if requestBody == "" {
		return "-"
	}
	var obj map[string]interface{}
	if err := json.Unmarshal([]byte(requestBody), &obj); err != nil {
		return "-"
	}
	if fd, ok := obj["form_data"].(map[string]interface{}); ok {
		if t, _ := fd["title"].(string); t != "" {
			return t
		}
		if t, _ := fd["标题"].(string); t != "" {
			return t
		}
	}
	if t, _ := obj["title"].(string); t != "" {
		return t
	}
	if t, _ := obj["标题"].(string); t != "" {
		return t
	}
	return "-"
}

func mustParseJSON(s string) interface{} {
	if s == "" {
		return nil
	}
	var v interface{}
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return s
	}
	return v
}

// extractArchive 解压 .tar / .tar.gz / .tgz / .zip 包，返回 {filename: content}。
// 顶层固定前缀 "prompts/" 会被剥离。失败时返回错误信息（files 为 nil 表示格式错误，为空表示可解压但无 .md）。
func extractArchive(buf []byte, origName string) (map[string]string, string) {
	entries, errMsg := extractArchiveWithMtime(buf, origName)
	if errMsg != "" {
		return nil, errMsg
	}
	if entries == nil {
		return nil, ""
	}
	files := make(map[string]string, len(entries))
	for name, e := range entries {
		files[name] = e.content
	}
	return files, ""
}

// archiveEntry 携带归档内文件的原始修改时间（毫秒时间戳；0 = 未提供）。
type archiveEntry struct {
	content string
	mtimeMs int64
}

// extractArchiveWithMtime 解压 .tar / .tar.gz / .tgz / .zip 包（仅 .md），
// 返回 {filename: {content, mtimeMs}}；保留归档内原始修改时间。
func extractArchiveWithMtime(buf []byte, origName string) (map[string]archiveEntry, string) {
	lower := strings.ToLower(origName)

	// ── Zip ──
	if strings.HasSuffix(lower, ".zip") || (len(buf) >= 2 && buf[0] == 0x50 && buf[1] == 0x4b) {
		zr, err := zip.NewReader(bytes.NewReader(buf), int64(len(buf)))
		if err != nil {
			return nil, "无法解压 zip 文件"
		}
		files := make(map[string]archiveEntry)
		for _, entry := range zr.File {
			if entry.FileInfo().IsDir() || !strings.HasSuffix(entry.Name, ".md") {
				continue
			}
			rc, err := entry.Open()
			if err != nil {
				continue
			}
			data, _ := io.ReadAll(rc)
			rc.Close()
			// zip 的修改时间精度仅到 2 秒（DOS 格式）。
			var mtimeMs int64
			if entry.Modified.After(time.Unix(0, 0)) {
				mtimeMs = entry.Modified.UnixMilli()
			}
			files[strings.TrimPrefix(entry.Name, "prompts/")] = archiveEntry{content: string(data), mtimeMs: mtimeMs}
		}
		return files, ""
	}

	// ── Tar / Tar.gz ──
	var raw io.Reader = bytes.NewReader(buf)
	if strings.HasSuffix(lower, ".gz") || strings.HasSuffix(lower, ".tgz") ||
		(len(buf) >= 2 && buf[0] == 0x1f && buf[1] == 0x8b) {
		gzr, err := gzip.NewReader(bytes.NewReader(buf))
		if err != nil {
			return nil, "无法解压 gzip 文件"
		}
		defer gzr.Close()
		raw = gzr
	}

	tr := tar.NewReader(raw)
	files := make(map[string]archiveEntry)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "无法解压 tar 文件"
		}
		if hdr.Typeflag == tar.TypeDir || !strings.HasSuffix(hdr.Name, ".md") {
			continue
		}
		data, _ := io.ReadAll(tr)
		// tar 的 mtime 为秒级时间戳。
		var mtimeMs int64
		if !hdr.ModTime.IsZero() {
			mtimeMs = hdr.ModTime.UnixMilli()
		}
		files[strings.TrimPrefix(hdr.Name, "prompts/")] = archiveEntry{content: string(data), mtimeMs: mtimeMs}
	}
	return files, ""
}

var _ = bytes.NewReader
var _ = zip.Reader{}
var _ = io.EOF
var _ = fmt.Sprintf

// extractMemoryArchive 解压记忆库压缩包（.zip / .tar / .tar.gz / .tgz），返回
// []{name, content}，其中 .md 为 utf8 文本，.db 为 base64 编码二进制。
type memoryArchiveEntry struct {
	name    string
	content string
}

func extractMemoryArchive(buf []byte, origName string) ([]memoryArchiveEntry, string) {
	lower := strings.ToLower(origName)

	// ── Zip ──
	if strings.HasSuffix(lower, ".zip") || (len(buf) >= 2 && buf[0] == 0x50 && buf[1] == 0x4b) {
		zr, err := zip.NewReader(bytes.NewReader(buf), int64(len(buf)))
		if err != nil {
			return nil, "无法解压 zip 文件"
		}
		var files []memoryArchiveEntry
		for _, entry := range zr.File {
			if entry.FileInfo().IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(entry.Name))
			if ext != ".md" && ext != ".db" {
				continue
			}
			rc, err := entry.Open()
			if err != nil {
				continue
			}
			data, _ := io.ReadAll(rc)
			rc.Close()
			name := strings.TrimPrefix(entry.Name, "prompts/")
			if ext == ".db" {
				files = append(files, memoryArchiveEntry{name: name, content: base64.StdEncoding.EncodeToString(data)})
			} else {
				files = append(files, memoryArchiveEntry{name: name, content: string(data)})
			}
		}
		return files, ""
	}

	// ── Tar / Tar.gz ──
	var raw io.Reader = bytes.NewReader(buf)
	if strings.HasSuffix(lower, ".gz") || strings.HasSuffix(lower, ".tgz") ||
		(len(buf) >= 2 && buf[0] == 0x1f && buf[1] == 0x8b) {
		gzr, err := gzip.NewReader(bytes.NewReader(buf))
		if err != nil {
			return nil, "无法解压 gzip 文件"
		}
		defer gzr.Close()
		raw = gzr
	}

	tr := tar.NewReader(raw)
	var files []memoryArchiveEntry
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "无法解压 tar 文件"
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		ext := strings.ToLower(filepath.Ext(hdr.Name))
		if ext != ".md" && ext != ".db" {
			continue
		}
		data, _ := io.ReadAll(tr)
		name := strings.TrimPrefix(hdr.Name, "prompts/")
		if ext == ".db" {
			files = append(files, memoryArchiveEntry{name: name, content: base64.StdEncoding.EncodeToString(data)})
		} else {
			files = append(files, memoryArchiveEntry{name: name, content: string(data)})
		}
	}
	return files, ""
}
