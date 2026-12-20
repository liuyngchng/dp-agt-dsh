package runner

import (
	"encoding/json"
)

// ─────────────────────────────────────────────────────────────────────
// 控制面 ↔ runner 派发协议
//
// 控制面 POST /run 后，runner 以 NDJSON（每行一个 JSON）回传下列帧之一：
//   { "type": "session", "session_id": "..." }
//   { "type": "msg",    "notification": {...} }   ← 原始 DSH notification
//   { "type": "result", "result": {...} }
//
// 与 dp-agt 的 runner-protocol 对齐，但事件粒度沿用 DSH 的 Notification
// 而非逐条 SDK message。
// ─────────────────────────────────────────────────────────────────────

// RunRequest 控制面一次性下发给 runner 的任务执行上下文。
type RunRequest struct {
	TaskID   string `json:"task_id"`
	LinkID   string `json:"linkid"`
	SessionID string `json:"session_id"` // 控制面算好的 sessionID（新任务="s-"+taskID，resume=已有 sessionID）
	Prompt   string `json:"prompt"`
	ClaudeMd string `json:"claude_md"` // 完整 CLAUDE.md 内容（resume 时可为空）

	ResumeSessionID string            `json:"resume_session_id"` // 非空表示需要先 session/resume
	WorkdirHint     string            `json:"workdir_hint"`      // runner 本地会话工作目录名（sanitize(sessionID)）
	SDKOptions      SDKOptions        `json:"sdk_options"`
	Env             map[string]string `json:"env"` // 注入 DSH 子进程的机密/业务变量
}

// SDKOptions DSH SDK 需要透传的模型/超时配置（取自 cfg.llm）。
type SDKOptions struct {
	Model                      string `json:"model"`
	TimeoutMs                  int    `json:"timeout_ms"`
	DisableNonessentialTraffic bool   `json:"disable_nonessential_traffic"`
}

// RunResult runner 回传的最终结果（对齐 harness.RunResult + 取消标记）。
type RunResult struct {
	Success       bool   `json:"success"`
	SessionID     string `json:"session_id"`
	FinalResponse string `json:"final_response"`
	FinishReason  string `json:"finish_reason"`
	Events        string `json:"events"` // 全量 SDK 事件（session.event 的 type/data/time）序列化 JSON
	ErrorMessage  string `json:"error_message"`
	DurationMs    int64  `json:"duration_ms"`
	Cancelled     bool   `json:"cancelled"`
}

// RunFrame 是 /run 响应流里的一帧。
type RunFrame struct {
	Type         string          `json:"type"`                   // session | resume_gone | msg | result
	SessionID    string          `json:"session_id,omitempty"`   // type==session / resume_gone
	Notification json.RawMessage `json:"notification,omitempty"` // type==msg（原始 DSH notification）
	Result       *RunResult      `json:"result,omitempty"`       // type==result
}

// EncodeFrame 序列化一帧为单行 JSON（不含换行）。
func EncodeFrame(f RunFrame) ([]byte, error) {
	return json.Marshal(f)
}

// DecodeFrame 解析单行 NDJSON 为帧；无法解析返回 error（坏行由调用方决定跳过）。
func DecodeFrame(line []byte) (RunFrame, error) {
	var f RunFrame
	if err := json.Unmarshal(line, &f); err != nil {
		return RunFrame{}, err
	}
	return f, nil
}

// RunnerStatusInfo runner /status 上报的信息。
type RunnerStatusInfo struct {
	Capacity     int   `json:"capacity"`
	RunningCount int   `json:"running_count"`
	UptimeMs     int64 `json:"uptime_ms"`
}
