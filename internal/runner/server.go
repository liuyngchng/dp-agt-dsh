package runner

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Server 是 runner 进程的 HTTP 服务端。
//
// 只暴露内网接口，供控制面派发任务：
//
//	POST /run              长连接，NDJSON 回传 SDK 消息流 + 结果
//	POST /cancel           取消某个任务
//	POST /sync-memory      全量同步记忆库 .md 文件
//	GET  /status           心跳/容量上报
//	GET  /session/:sid/*   会话历史 / 文件浏览 / 下载
//	DELETE /session/:sid   取消该 linkid 任务 + 删 workdir + 删会话历史
//
// runner 不读 SQLite、不读 prompts/、不读 prompt_config、不读 secrets.key。
type Server struct {
	Executor  *Executor
	Token     string // 空则跳过鉴权（开发环境）
	Capacity  int
	MemoryDir string // 记忆库落盘目录（需与控制面注入的绝对路径一致）
	started   time.Time
}

// NewServer 创建 runner 服务端。
func NewServer(exec *Executor, token string, capacity int) *Server {
	return &Server{
		Executor:  exec,
		Token:     token,
		Capacity:  capacity,
		MemoryDir: os.Getenv("MEMORY_DIR"),
		started:   time.Now(),
	}
}

// Handler 返回 runner 的 HTTP 路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/status", s.auth(s.handleStatus))
	mux.HandleFunc("/run", s.auth(s.handleRun))
	mux.HandleFunc("/cancel", s.auth(s.handleCancel))
	mux.HandleFunc("/sync-memory", s.auth(s.handleSyncMemory))
	mux.HandleFunc("/session/", s.auth(s.handleSession))
	return mux
}

// ── 认证 ──

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Token == "" {
			next(w, r)
			return
		}
		token := ""
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			token = strings.TrimPrefix(h, "Bearer ")
		}
		got := sha256.Sum256([]byte(token))
		want := sha256.Sum256([]byte(s.Token))
		if token == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]interface{}{"error": "invalid token"})
			return
		}
		next(w, r)
	}
}

// ── 健康 / 状态 ──

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{"status": "ok", "timestamp": time.Now().Format(time.RFC3339)})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, RunnerStatusInfo{
		Capacity:     s.Capacity,
		RunningCount: RunningCount(),
		UptimeMs:     time.Since(s.started).Milliseconds(),
	})
}

// ── 主派发 ──

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	var req RunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid request"})
		return
	}
	if req.TaskID == "" || req.LinkID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "缺少 task_id 或 linkid"})
		return
	}

	if RunningCount() >= s.Capacity {
		slog.Warn("runner capacity full", "task", req.TaskID, "linkid", req.LinkID, "capacity", s.Capacity)
		writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{"error": "runner 容量已满"})
		return
	}

	slog.Info("runner_run_start", "task", req.TaskID, "linkid", req.LinkID, "resume", req.ResumeSessionID)

	// 长连接：立即写头，之后逐帧 NDJSON。
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	buf := bufio.NewWriter(w)

	emit := func(f RunFrame) error {
		b, err := EncodeFrame(f)
		if err != nil {
			return err
		}
		if _, err := buf.Write(append(b, '\n')); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	result, err := s.Executor.Run(r.Context(), req, emit)
	if err != nil {
		slog.Error("runner_execute_error", "task", req.TaskID, "linkid", req.LinkID, "err", err)
		_ = emit(RunFrame{Type: "result", Result: &RunResult{
			Success:      false,
			ErrorMessage: err.Error(),
		}})
		return
	}

	_ = emit(RunFrame{Type: "result", Result: result})
	_ = buf.Flush()
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TaskID string `json:"task_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.TaskID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "缺少 task_id"})
		return
	}
	ok := CancelTask(body.TaskID)
	slog.Info("runner_cancel_task", "task", body.TaskID, "ok", ok)
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": ok})
}

// handleSyncMemory 全量同步记忆库：清空目标目录，写入控制面下发的 .md 文件。
func (s *Server) handleSyncMemory(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dir   string            `json:"dir"`
		Files map[string]string `json:"files"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid request"})
		return
	}
	targetDir := body.Dir
	if targetDir == "" {
		targetDir = s.MemoryDir
	}
	if targetDir == "" {
		targetDir = filepath.Join(os.Getenv("DATA_DIR"), "memory")
	}
	if targetDir == "" || targetDir == string(filepath.Separator) {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "缺少 dir"})
		return
	}

	if _, err := os.Stat(targetDir); err == nil {
		_ = os.RemoveAll(targetDir)
	}
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": "mkdir: " + err.Error()})
		return
	}

	written := 0
	for name, content := range body.Files {
		safe := filepath.Base(strings.ReplaceAll(name, "\\", "/"))
		if safe == "." || safe == ".." || !strings.HasSuffix(strings.ToLower(safe), ".md") {
			continue
		}
		if err := os.WriteFile(filepath.Join(targetDir, safe), []byte(content), 0644); err == nil {
			written++
		}
	}
	slog.Info("runner_memory_synced", "dir", targetDir, "files", written)
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "files": written})
}

// ── 会话代理（历史 / 文件 / 删除） ──

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/session/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "缺少 session_id"})
		return
	}
	sessionID := parts[0]
	sub := parts[1]

	switch {
	case sub == "messages" && r.Method == "GET":
		s.handleSessionMessages(w, r, sessionID)
	case sub == "files" && r.Method == "GET":
		s.handleSessionFiles(w, r, sessionID)
	case sub == "file-content" && r.Method == "GET":
		s.handleSessionFileContent(w, r, sessionID)
	case sub == "file-download" && r.Method == "GET":
		s.handleSessionFileDownload(w, r, sessionID)
	case r.Method == "DELETE":
		s.handleSessionDelete(w, r, sessionID)
	default:
		http.NotFound(w, r)
	}
}

// handleSessionMessages 读会话历史（解压本地 zstd），并转换为前端可渲染的消息列表。
func (s *Server) handleSessionMessages(w http.ResponseWriter, r *http.Request, sessionID string) {
	events, err := ReadSessionHistory(s.Executor.DshHome, sessionID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": "读取会话历史失败: " + err.Error()})
		return
	}
	messages := ConvertSessionEventsToFrontend(events)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"code": 0,
		"data": map[string]interface{}{
			"session_id": sessionID,
			"messages":   messages,
			// 保留原始事件，便于诊断或后续扩展（含 raw 原始 JSON）。
			"events": events,
		},
	})
}

// sessionWorkDir 返回某 session 的工作目录。
func (s *Server) sessionWorkDir(sessionID string) string {
	return filepath.Join(s.Executor.TasksDir, SanitizeDirName(sessionID))
}

// handleSessionFiles 递归列出会话工作目录下的所有文件。
func (s *Server) handleSessionFiles(w http.ResponseWriter, r *http.Request, sessionID string) {
	workDir := s.sessionWorkDir(sessionID)
	if _, err := os.Stat(workDir); err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "data": map[string]interface{}{"workDir": workDir, "files": []interface{}{}}})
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
				continue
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

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return entries[i].Path < entries[j].Path
	})

	writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "data": map[string]interface{}{"workDir": workDir, "files": entries}})
}

// safeWorkPath 校验相对路径并拼接为工作目录下的绝对路径，防止路径穿越。
func (s *Server) safeWorkPath(workDir, relPath string) (string, bool) {
	full := filepath.Join(workDir, filepath.Clean(relPath))
	workDirAbs, _ := filepath.Abs(workDir)
	fullAbs, _ := filepath.Abs(full)
	if fullAbs != workDirAbs && !strings.HasPrefix(fullAbs, workDirAbs+string(filepath.Separator)) {
		return "", false
	}
	return full, true
}

func (s *Server) handleSessionFileContent(w http.ResponseWriter, r *http.Request, sessionID string) {
	relPath := r.URL.Query().Get("path")
	if relPath == "" {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "缺少 path 参数"})
		return
	}
	workDir := s.sessionWorkDir(sessionID)
	fullPath, ok := s.safeWorkPath(workDir, relPath)
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]interface{}{"error": "路径非法"})
		return
	}
	info, err := os.Lstat(fullPath)
	if err != nil || info.IsDir() {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "文件不存在"})
		return
	}
	if info.Size() > 2*1024*1024 {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]interface{}{"error": "文件过大，请使用下载"})
		return
	}

	base := filepath.Base(fullPath)
	kind := previewKindForName(base)
	if kind == "" {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]interface{}{"error": "该文件类型不支持预览"})
		return
	}

	if kind == "image" {
		data, err := os.ReadFile(fullPath)
		if err != nil {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]interface{}{"error": "无法读取文件"})
			return
		}
		mime := imageMime(strings.TrimPrefix(strings.ToLower(filepath.Ext(base)), "."))
		dataURL := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
		writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "data": map[string]interface{}{
			"path": relPath, "size": info.Size(), "kind": kind, "mime": mime, "content": dataURL,
		}})
		return
	}

	data, err := os.ReadFile(fullPath)
	if err != nil || !isTextFile(data) {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]interface{}{"error": "无法读取为文本文件"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "data": map[string]interface{}{
		"path": relPath, "size": info.Size(), "kind": kind, "content": string(data),
	}})
}

func (s *Server) handleSessionFileDownload(w http.ResponseWriter, r *http.Request, sessionID string) {
	relPath := r.URL.Query().Get("path")
	if relPath == "" {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "缺少 path 参数"})
		return
	}
	workDir := s.sessionWorkDir(sessionID)
	fullPath, ok := s.safeWorkPath(workDir, relPath)
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]interface{}{"error": "路径非法"})
		return
	}
	info, err := os.Lstat(fullPath)
	if err != nil || info.IsDir() {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "文件不存在"})
		return
	}
	basename := filepath.Base(fullPath)
	w.Header().Set("Content-Disposition", `attachment; filename="`+url.PathEscape(basename)+`"`)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", info.Size()))
	http.ServeFile(w, r, fullPath)
}

func (s *Server) handleSessionDelete(w http.ResponseWriter, r *http.Request, sessionID string) {
	// 取消该 session 的在跑任务（runner 的 active map 里有 sessionID）。
	aborted := CancelBySessionID(sessionID)

	// 删 workdir + 删 DSH 会话历史。
	workDir := s.sessionWorkDir(sessionID)
	if _, err := os.Stat(workDir); err == nil {
		_ = os.RemoveAll(workDir)
	}

	// 删 DSH 会话历史（按 sessionID 扫描 sessions/ 目录）。
	if s.Executor.DshHome != "" {
		sessionsRoot := filepath.Join(s.Executor.DshHome, "sessions")
		_ = filepath.Walk(sessionsRoot, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if info.IsDir() && info.Name() == sessionID {
				_ = os.RemoveAll(path)
				return filepath.SkipAll
			}
			return nil
		})
	}

	slog.Info("runner_session_deleted", "session", sessionID, "aborted_tasks", aborted)
	writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "message": "已删除", "aborted": aborted})
}

// isTextFile 粗略判断内容是否可作为 UTF-8 文本预览（不含 NUL 字节）。
func isTextFile(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	for _, b := range data {
		if b == 0 {
			return false
		}
	}
	return true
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

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
