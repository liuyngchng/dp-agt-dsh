package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"dp-agt-dsh/internal/config"
	"dp-agt-dsh/internal/harness"
)

// Executor 是 runner 本地任务执行器：每任务独立 DSH 子进程，跑 session 并回传帧。
//
// 与 dp-agt 的 runner-executor 对齐，但取消/隔离策略不同：
//   - 每个任务独占一个 harness.Client（独立 DSH 子进程），跑完 Close 回收；
//   - 取消走协议内 session/cancel（无需强杀进程树）；
//   - 连接断开（ctx.Done）→ CancelSession + Close，不留孤儿子进程。
type Executor struct {
	TasksDir string // RUNTIME_DIR/tasks，会话工作目录根
	DshHome  string // RUNTIME_DIR/dsh-home，DSH 会话历史落盘目录
}

// NewExecutor 创建执行器，确保目录存在。
func NewExecutor(runtimeDir string) (*Executor, error) {
	tasksDir := filepath.Join(runtimeDir, "tasks")
	dshHome := filepath.Join(runtimeDir, "dsh-home")
	for _, dir := range []string{tasksDir, dshHome} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	return &Executor{TasksDir: tasksDir, DshHome: dshHome}, nil
}

// activeTask 记录一个正在执行的任务，供 /cancel 与连接断开清理使用。
type activeTask struct {
	linkID    string
	sessionID string
	client    *harness.Client
}

var (
	activeMu sync.Mutex
	active   = map[string]*activeTask{}
)

func setActive(taskID string, at *activeTask) {
	activeMu.Lock()
	active[taskID] = at
	activeMu.Unlock()
}

func getActive(taskID string) *activeTask {
	activeMu.Lock()
	defer activeMu.Unlock()
	return active[taskID]
}

func deleteActive(taskID string) {
	activeMu.Lock()
	delete(active, taskID)
	activeMu.Unlock()
}

// RunningCount 返回当前在跑的任务数（/status 上报用）。
func RunningCount() int {
	activeMu.Lock()
	defer activeMu.Unlock()
	return len(active)
}

// CancelTask 取消某个任务（协议内 session/cancel），不关连接。
func CancelTask(taskID string) bool {
	at := getActive(taskID)
	if at == nil || at.client == nil {
		return false
	}
	if err := at.client.CancelSession(at.sessionID); err != nil {
		slog.Warn("cancel session failed", "task", taskID, "session", at.sessionID, "err", err)
		return false
	}
	return true
}

// CancelByLinkid 取消某 linkid 下所有在跑任务（删除会话用），返回取消的任务数。
func CancelByLinkid(linkID string) int {
	activeMu.Lock()
	defer activeMu.Unlock()
	n := 0
	for taskID, at := range active {
		if at.linkID == linkID && at.client != nil && at.sessionID != "" {
			_ = at.client.CancelSession(at.sessionID)
			slog.Info("runner_cancel_by_linkid", "task", taskID, "linkid", linkID, "session", at.sessionID)
			n++
		}
	}
	return n
}

// CancelBySessionID 取消某 session 的在跑任务（删除会话用），返回取消的任务数。
func CancelBySessionID(sessionID string) int {
	activeMu.Lock()
	defer activeMu.Unlock()
	n := 0
	for taskID, at := range active {
		if at.sessionID == sessionID && at.client != nil {
			_ = at.client.CancelSession(at.sessionID)
			slog.Info("runner_cancel_by_session", "task", taskID, "session", sessionID)
			n++
		}
	}
	return n
}

// Run 执行一个 RunRequest，通过 emit 逐帧回传，返回最终 RunResult。
//
// ctx 用于连接断开检测：ctx 取消时主动 CancelSession 中断 SDK。
func (e *Executor) Run(ctx context.Context, req RunRequest, emit func(RunFrame) error) (*RunResult, error) {
	workDir := filepath.Join(e.TasksDir, req.WorkdirHint)
	if err := os.MkdirAll(workDir, 0755); err != nil {
		return nil, fmt.Errorf("mkdir workdir: %w", err)
	}

	// 任务彻底结束（正常/异常/取消/超时都汇聚到这里）后清理本任务隔离的临时目录
	// workDir/tmp。这里注册在 cli.Close 之前，使清理在 cli.Close（先杀子进程树）之后执行。
	defer func() {
		tmpDir := filepath.Join(workDir, "tmp")
		if st, err := os.Stat(tmpDir); err == nil && st.IsDir() {
			if err := os.RemoveAll(tmpDir); err != nil {
				slog.Warn("runner_cleanup_tmp_error", "task", req.TaskID, "session", req.SessionID, "err", err)
			}
		}
	}()

	// 写 CLAUDE.md（仅在文件缺失时，等价于现有 BuildTaskDir 的 resume 语义；
	// 控制面总是下发内容，runner 据此在 workdir 丢失重建时也能补齐）。
	if req.ClaudeMd != "" {
		claudeMdPath := filepath.Join(workDir, "CLAUDE.md")
		if _, err := os.Stat(claudeMdPath); os.IsNotExist(err) {
			if err := os.WriteFile(claudeMdPath, []byte(req.ClaudeMd), 0644); err != nil {
				return nil, fmt.Errorf("write CLAUDE.md: %w", err)
			}
		}
	}

	// 每任务独立 DSH 子进程。
	cli := harness.NewClient(e.buildLLMConfig(req))
	cli.SetExtraEnv(extraEnvFrom(req.Env))
	if err := cli.Start(); err != nil {
		return nil, fmt.Errorf("start dsh: %w", err)
	}
	defer cli.Close()

	// 注册 active，供取消/连接断开清理。
	at := &activeTask{linkID: req.LinkID, client: cli}
	setActive(req.TaskID, at)
	defer deleteActive(req.TaskID)

	// 连接断开：取消 SDK。
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			_ = cli.CancelSession(at.sessionID)
		case <-stopWatch:
		}
	}()

	// resume 或新建：sessionID 由控制面下发（runtime 0.0.1 无 session/new，
	// session 由 session/prompt 的 sessionID 参数隐式创建）。
	sessionID := req.SessionID
	if sessionID == "" {
		sessionID = req.ResumeSessionID
	}
	if sessionID == "" {
		sessionID = "s-" + req.TaskID
	}
	at.sessionID = sessionID

	// resume：仅当控制面明确给 resume_session_id 时调用 session/resume。
	if req.ResumeSessionID != "" {
		if err := cli.ResumeSession(sessionID); err != nil {
			slog.Warn("resume failed, starting fresh", "task", req.TaskID, "session", sessionID, "err", err)
			// 控制面据此关闭 DB 记录；本次由 runner 降级为新建继续。
			if eerr := emit(RunFrame{Type: "resume_gone", SessionID: sessionID}); eerr != nil {
				return nil, fmt.Errorf("emit resume_gone frame: %w", eerr)
			}
		}
	}

	// 兜底切换 session 的工作目录（与现有控制面 processItem 一致）。
	if err := cli.SetWorkingDirectory(sessionID, workDir); err != nil {
		slog.Warn("set working directory failed", "task", req.TaskID, "session", sessionID, "workdir", workDir, "err", err)
	}

	// 首帧：session_id。
	if err := emit(RunFrame{Type: "session", SessionID: sessionID}); err != nil {
		return nil, fmt.Errorf("emit session frame: %w", err)
	}

	// 跑 SDK，把每个 notification 逐条回传。
	var cancelled bool
	var lastErr error
	start := time.Now()
	result, err := cli.Run(sessionID, req.Prompt, func(n harness.Notification) {
		b, merr := json.Marshal(n)
		if merr != nil {
			return
		}
		if eerr := emit(RunFrame{Type: "msg", Notification: b}); eerr != nil {
			// 连接断开：标记取消并中断 SDK
			cancelled = true
			lastErr = eerr
			_ = cli.CancelSession(sessionID)
		}
	})

	runResult := &RunResult{
		DurationMs: time.Since(start).Milliseconds(),
		Cancelled:  cancelled,
	}
	if result != nil {
		runResult.SessionID = result.SessionID
		runResult.FinalResponse = result.FinalResponse
		runResult.FinishReason = result.FinishReason
		if evJSON, merr := json.Marshal(result.Events); merr == nil {
			runResult.Events = string(evJSON)
		}
	}
	if err != nil {
		runResult.Success = false
		runResult.ErrorMessage = err.Error()
		if cancelled {
			runResult.ErrorMessage = "连接已断开，任务被中断"
		}
	} else if cancelled && lastErr != nil {
		runResult.Success = false
		runResult.ErrorMessage = "连接已断开，任务被中断"
	} else {
		runResult.Success = true
	}

	return runResult, nil
}

// buildLLMConfig 从 RunRequest 构建 runner 本地的 LLMConfig。
func (e *Executor) buildLLMConfig(req RunRequest) config.LLMConfig {
	cfg := config.LLMConfig{
		BaseURL:                    req.Env["DEEPSEEK_BASE_URL"],
		AuthToken:                  req.Env["DEEPSEEK_API_KEY"],
		Model:                      req.SDKOptions.Model,
		TimeoutMs:                  req.SDKOptions.TimeoutMs,
		DisableNonessentialTraffic: req.SDKOptions.DisableNonessentialTraffic,
		Provider:                   "deepseek-official",
		DSHome:                     e.DshHome,
		RuntimeDir:                 e.TasksDir,
	}
	return cfg
}

// extraEnvFrom 从 RunRequest.Env 剔除由 harness.Client.Start 自己管理的环境变量，
// 其余（DP_*、DP_*_AUTH 等业务变量）作为额外 env 注入。
func extraEnvFrom(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		switch k {
		case "DEEPSEEK_BASE_URL", "DEEPSEEK_API_KEY", "DSH_HOME", "DSH_PERMISSION_MODE":
			continue
		default:
			out[k] = v
		}
	}
	return out
}
