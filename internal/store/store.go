package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/crypto/bcrypt"
)

// Store SQLite 持久化存储
type Store struct {
	db *sql.DB
}

func Open(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return nil, fmt.Errorf("mkdir data: %w", err)
	}

	dbPath := filepath.Join(dataDir, "app.db")
	db, err := sql.Open("sqlite3", dbPath+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) DB() *sql.DB {
	return s.db
}

func (s *Store) migrate() error {
	ddl := []string{
		`CREATE TABLE IF NOT EXISTS agent_interfaces (
			id          TEXT PRIMARY KEY,
			name        TEXT NOT NULL,
			path        TEXT NOT NULL UNIQUE,
			prompt      TEXT NOT NULL DEFAULT '',
			created_at  TEXT,
			updated_at  TEXT,
			created_ts  INTEGER,
			updated_ts  INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS prompt_config (
			key         TEXT PRIMARY KEY,
			value_enc   TEXT NOT NULL DEFAULT '',
			iv          TEXT NOT NULL DEFAULT '',
			tag         TEXT NOT NULL DEFAULT '',
			is_secret   INTEGER NOT NULL DEFAULT 0,
			note        TEXT DEFAULT '',
			updated_at  TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS task_logs (
			task_id          TEXT PRIMARY KEY,
			linkid           TEXT,
			session_id       TEXT,
			path             TEXT,
			interface_id     TEXT,
			status           TEXT,
			request_body     TEXT,
			request_response TEXT,
			prompt           TEXT,
			sdk_output       TEXT,
			error_message    TEXT,
			created_at       TEXT,
			start_at         TEXT,
			finished_at      TEXT,
			created_ts       INTEGER,
			start_ts         INTEGER,
			finished_ts      INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS sdk_traces (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			task_id    TEXT NOT NULL UNIQUE,
			sdk_trace  TEXT NOT NULL,
			created_ts INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			session_id   TEXT PRIMARY KEY,
			session_key  TEXT,
			status       TEXT NOT NULL DEFAULT 'active',
			resume_count INTEGER NOT NULL DEFAULT 0,
			runner_id    TEXT,
			created_at   TEXT,
			updated_at   TEXT,
			created_ts   INTEGER,
			updated_ts   INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS users (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			username        TEXT UNIQUE NOT NULL,
			password_hash   TEXT NOT NULL,
			role            INTEGER DEFAULT 0,
			note            TEXT DEFAULT '',
			must_change_pwd INTEGER DEFAULT 0,
			user_version    INTEGER DEFAULT 1,
			created_at      TEXT,
			created_ts      INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS config (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			note  TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS runners (
			id                TEXT PRIMARY KEY,
			name              TEXT NOT NULL UNIQUE,
			addr              TEXT NOT NULL,
			capacity          INTEGER NOT NULL DEFAULT 5,
			status            TEXT NOT NULL DEFAULT 'up',
			last_heartbeat_ts INTEGER,
			created_at        TEXT,
			updated_at        TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS export_jobs (
			id          TEXT PRIMARY KEY,
			type        TEXT NOT NULL,
			status      TEXT NOT NULL DEFAULT 'running',
			format      TEXT NOT NULL,
			start_at    TEXT,
			end_at      TEXT,
			start_ts    INTEGER,
			end_ts      INTEGER,
			file_name   TEXT,
			file_path   TEXT,
			size_bytes  INTEGER NOT NULL DEFAULT 0,
			row_count   INTEGER NOT NULL DEFAULT 0,
			error       TEXT NOT NULL DEFAULT '',
			created_at  TEXT,
			created_ts  INTEGER,
			finished_at TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS prompt_versions (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			file         TEXT NOT NULL,
			version      INTEGER NOT NULL,
			content      TEXT NOT NULL,
			content_hash TEXT NOT NULL,
			prev_hash    TEXT,
			batch_id     TEXT,
			batch_label  TEXT,
			source       TEXT NOT NULL DEFAULT 'edit',
			stage        TEXT,
			by           TEXT,
			from_ip      TEXT,
			created_ts   INTEGER NOT NULL,
			created_at   TEXT
		)`,
	}
	for _, d := range ddl {
		if _, err := s.db.Exec(d); err != nil {
			return fmt.Errorf("ddl: %w", err)
		}
	}

	// 兼容旧库：补列
	_, _ = s.db.Exec(`ALTER TABLE users ADD COLUMN user_version INTEGER DEFAULT 1`)

	// 兼容旧库：补 start_at / start_ts（任务开始执行时间，与 created_at 提交入队时间区分）
	if !s.columnExists("task_logs", "start_at") {
		_, _ = s.db.Exec(`ALTER TABLE task_logs ADD COLUMN start_at TEXT`)
	}
	if !s.columnExists("task_logs", "start_ts") {
		_, _ = s.db.Exec(`ALTER TABLE task_logs ADD COLUMN start_ts INTEGER`)
	}

	// 兼容旧库：控制面 ↔ runner 拆分，补 runner_id 列
	if !s.columnExists("sessions", "runner_id") {
		_, _ = s.db.Exec(`ALTER TABLE sessions ADD COLUMN runner_id TEXT`)
	}
	if !s.columnExists("task_logs", "runner_id") {
		_, _ = s.db.Exec(`ALTER TABLE task_logs ADD COLUMN runner_id TEXT`)
	}

	// 迁移：sessions 从 linkid 主键改为 session_key 主键（对齐 dp-agt 的会话分组语义）。
	// 老库用 linkid 唯一键区分会话；这里把 linkid 迁移成 session_key（老数据按 linkid 复用），
	// 同时用 linkid 回填 task_logs.session_key，让历史任务仍可被检索/续跑。
	if s.columnExists("sessions", "linkid") {
		if !s.columnExists("sessions", "session_key") {
			_, _ = s.db.Exec(`ALTER TABLE sessions ADD COLUMN session_key TEXT`)
		}
		// 老库 session_key 为空：回填 linkid 作为 session_key。
		_, _ = s.db.Exec(`UPDATE sessions SET session_key = linkid WHERE COALESCE(session_key,'') = '' AND linkid IS NOT NULL AND linkid != ''`)
		// 回填 task_logs.session_key（老任务以 linkid 为分组）。
		_, _ = s.db.Exec(`UPDATE task_logs SET session_key = linkid WHERE COALESCE(session_key,'') = '' AND linkid IS NOT NULL AND linkid != ''`)
		// 尝试重建表去掉 linkid 列（SQLite 不支持直接 DROP 唯一列，这里尽力而为，失败不影响启动）。
		_ = s.rebuildSessionsTable()
	}
	if !s.columnExists("sessions", "session_key") {
		_, _ = s.db.Exec(`ALTER TABLE sessions ADD COLUMN session_key TEXT`)
	}
	_, _ = s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_active_key ON sessions(session_key) WHERE status = 'active' AND session_key IS NOT NULL AND session_key != ''`)

	// 兼容旧库：session 复用上限 + 任务展示字段快照
	if !s.columnExists("sessions", "resume_count") {
		_, _ = s.db.Exec(`ALTER TABLE sessions ADD COLUMN resume_count INTEGER NOT NULL DEFAULT 0`)
	}
	if !s.columnExists("task_logs", "title") {
		_, _ = s.db.Exec(`ALTER TABLE task_logs ADD COLUMN title TEXT`)
	}
	if !s.columnExists("task_logs", "session_key") {
		_, _ = s.db.Exec(`ALTER TABLE task_logs ADD COLUMN session_key TEXT`)
	}

	// 迁移：把旧 task_logs.sdk_trace 搬到独立 sdk_traces 表。
	// 老库的 task_logs 仍带 sdk_trace 列（CREATE TABLE IF NOT EXISTS 不会改动既有表），
	// 迁移完成后 DROP COLUMN 掉，避免列表查询拖大。
	if s.columnExists("task_logs", "sdk_trace") {
		_, _ = s.db.Exec(`INSERT OR IGNORE INTO sdk_traces (task_id, sdk_trace)
			SELECT task_id, sdk_trace FROM task_logs
			WHERE sdk_trace IS NOT NULL AND sdk_trace != ''`)
		_, _ = s.db.Exec(`ALTER TABLE task_logs DROP COLUMN sdk_trace`)
	}
	if s.columnExists("task_logs", "sdk_stream") {
		_, _ = s.db.Exec(`ALTER TABLE task_logs DROP COLUMN sdk_stream`)
	}

	// 兼容旧库：为 sdk_traces 补 created_ts 列（用于独立过期删除），并从 task_logs 回填。
	if !s.columnExists("sdk_traces", "created_ts") {
		_, _ = s.db.Exec(`ALTER TABLE sdk_traces ADD COLUMN created_ts INTEGER`)
		_, _ = s.db.Exec(`UPDATE sdk_traces SET created_ts =
			(SELECT created_ts FROM task_logs WHERE task_logs.task_id = sdk_traces.task_id)`)
	}

	// 索引
	for _, idx := range []string{
		`CREATE INDEX IF NOT EXISTS idx_task_logs_created_ts ON task_logs(created_ts DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_task_logs_created_ts_task_id ON task_logs(created_ts, task_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_updated_ts ON sessions(updated_ts DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_task_logs_title ON task_logs(title)`,
		`CREATE INDEX IF NOT EXISTS idx_task_logs_session_key ON task_logs(session_key)`,
		`CREATE INDEX IF NOT EXISTS idx_prompt_versions_file ON prompt_versions(file, version DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_prompt_versions_batch ON prompt_versions(batch_id)`,
	} {
		if _, err := s.db.Exec(idx); err != nil {
			return fmt.Errorf("index: %w", err)
		}
	}

	// 种子 admin
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM users").Scan(&count); err != nil {
		count = 0
	}
	if count == 0 {
		hash, _ := HashPassword("admin")
		now := time.Now().UnixMilli()
		_, _ = s.db.Exec(
			"INSERT INTO users (username, password_hash, role, note, must_change_pwd, user_version, created_at, created_ts) VALUES (?, ?, ?, ?, ?, 1, ?, ?)",
			"admin", hash, 1, "默认管理员", 1, timeFmt(now), now,
		)
		slog.Info("seeded default admin user (admin/admin)")
	}

	// 系统级默认值：仅在 key 不存在时写入，不覆盖管理员已保存的值。
	// task_max_duration_ms：任务自进入 processing 起的最大执行时长（毫秒），1800000 = 30 分钟；取值 10~60 分钟。
	_, _ = s.db.Exec(
		`INSERT OR IGNORE INTO config (key, value, note) VALUES (?, ?, ?)`,
		"sys.task_max_duration_ms", "1800000", "任务最大执行时长（毫秒，10~60 分钟）",
	)
	return nil
}

// ── AgentInterface ──

type AgentInterface struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	Prompt    string `json:"prompt"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	CreatedTs int64  `json:"created_ts"`
	UpdatedTs int64  `json:"updated_ts"`
}

func (s *Store) GetInterfaceByPath(path string) (*AgentInterface, error) {
	row := s.db.QueryRow(`SELECT id, name, path, prompt,
		COALESCE(created_at,''), COALESCE(updated_at,''), COALESCE(created_ts,0), COALESCE(updated_ts,0)
		FROM agent_interfaces WHERE path = ?`, path)
	var iface AgentInterface
	err := row.Scan(&iface.ID, &iface.Name, &iface.Path, &iface.Prompt,
		&iface.CreatedAt, &iface.UpdatedAt, &iface.CreatedTs, &iface.UpdatedTs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &iface, nil
}

// UpsertInterface 写入/更新访问路径映射。
// mtimeMs 为文件系统修改时间（Unix 毫秒）；0 表示未提供，退化为当前时间。
// 「更新时间」以文件 mtime 为准（与用户电脑上看到的一致）；只有 name 或 mtime 真正
// 变化才更新 updated_at/updated_ts，避免每次启动/扫描误刷所有路径。
func (s *Store) UpsertInterface(id, name, p, prompt string, mtimeMs int64) error {
	if mtimeMs <= 0 {
		mtimeMs = time.Now().UnixMilli()
	}
	ts := timeFmt(mtimeMs)

	// 已有行：仅当 name 或 mtime 变化才更新。
	var prevName string
	var prevUpdatedTs int64
	err := s.db.QueryRow(`SELECT COALESCE(name,''), COALESCE(updated_ts,0) FROM agent_interfaces WHERE path = ?`, p).
		Scan(&prevName, &prevUpdatedTs)
	if err == nil {
		if prevName == name && prevUpdatedTs == mtimeMs {
			return nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	_, err = s.db.Exec(
		`INSERT INTO agent_interfaces (id, name, path, prompt, created_at, updated_at, created_ts, updated_ts)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(path) DO UPDATE SET name=excluded.name, prompt=excluded.prompt,
		 updated_at=excluded.updated_at, updated_ts=excluded.updated_ts`,
		id, name, p, prompt, ts, ts, mtimeMs, mtimeMs,
	)
	return err
}

func (s *Store) ListInterfaces() ([]AgentInterface, error) {
	rows, err := s.db.Query(`SELECT id, name, path, prompt,
		COALESCE(created_at,''), COALESCE(updated_at,''), COALESCE(created_ts,0), COALESCE(updated_ts,0)
		FROM agent_interfaces ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentInterface
	for rows.Next() {
		var iface AgentInterface
		if err := rows.Scan(&iface.ID, &iface.Name, &iface.Path, &iface.Prompt,
			&iface.CreatedAt, &iface.UpdatedAt, &iface.CreatedTs, &iface.UpdatedTs); err != nil {
			return nil, err
		}
		out = append(out, iface)
	}
	return out, nil
}

// ── TaskLog ──

type TaskStatus string

const (
	StatusPending    TaskStatus = "pending"
	StatusProcessing TaskStatus = "processing"
	StatusFailed     TaskStatus = "failed"
	StatusCompleted  TaskStatus = "completed"
	StatusCancelled  TaskStatus = "cancelled"
)

type TaskLog struct {
	TaskID          string     `json:"task_id"`
	LinkID          string     `json:"linkid"`
	SessionID       string     `json:"session_id"`
	Path            string     `json:"path"`
	InterfaceID     string     `json:"interface_id"`
	Status          TaskStatus `json:"status"`
	Title           string     `json:"title"`
	SessionKey      string     `json:"session_key"`
	RequestBody     string     `json:"request_body"`
	RequestResponse string     `json:"request_response"`
	Prompt          string     `json:"prompt"`
	SdkOutput       string     `json:"sdk_output"`
	ErrorMessage    string     `json:"error_message"`
	RunnerID        string     `json:"runner_id"`
	CreatedAt       string     `json:"created_at"`
	StartAt         string     `json:"start_at"`
	FinishedAt      string     `json:"finished_at"`
	CreatedTs       int64      `json:"created_ts"`
	StartTs         int64      `json:"start_ts"`
	FinishedTs      int64      `json:"finished_ts"`
}

// taskLogCols 统一的任务列顺序（含 title/session_key/runner_id），供所有 SELECT 与 scan 复用。
const taskLogCols = `task_id, COALESCE(linkid,''), COALESCE(session_id,''),
	COALESCE(path,''), COALESCE(interface_id,''), COALESCE(status,''),
	COALESCE(title,''), COALESCE(session_key,''),
	COALESCE(request_body,''), COALESCE(request_response,''), COALESCE(prompt,''),
	COALESCE(sdk_output,''), COALESCE(error_message,''), COALESCE(runner_id,''),
	COALESCE(created_at,''), COALESCE(start_at,''), COALESCE(finished_at,''),
	COALESCE(created_ts,0), COALESCE(start_ts,0), COALESCE(finished_ts,0)`

// rowScanner 兼容 *sql.Row 与 *sql.Rows 的 Scan。
type rowScanner interface {
	Scan(dest ...interface{}) error
}

func scanTask(sc rowScanner) (*TaskLog, error) {
	var t TaskLog
	err := sc.Scan(&t.TaskID, &t.LinkID, &t.SessionID, &t.Path, &t.InterfaceID, &t.Status,
		&t.Title, &t.SessionKey,
		&t.RequestBody, &t.RequestResponse, &t.Prompt, &t.SdkOutput,
		&t.ErrorMessage, &t.RunnerID,
		&t.CreatedAt, &t.StartAt, &t.FinishedAt, &t.CreatedTs, &t.StartTs, &t.FinishedTs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *Store) CreateTaskLog(t *TaskLog) error {
	_, err := s.db.Exec(
		`INSERT INTO task_logs (task_id, linkid, session_id, path, interface_id, status,
		 title, session_key, request_body, request_response, prompt, sdk_output,
		 error_message, runner_id,
		 created_at, start_at, finished_at, created_ts, start_ts, finished_ts)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.TaskID, t.LinkID, t.SessionID, t.Path, t.InterfaceID, t.Status,
		t.Title, t.SessionKey, t.RequestBody, t.RequestResponse, t.Prompt, t.SdkOutput,
		t.ErrorMessage, t.RunnerID,
		t.CreatedAt, t.StartAt, t.FinishedAt, t.CreatedTs, t.StartTs, t.FinishedTs,
	)
	return err
}

func (s *Store) GetTaskLog(taskID string) (*TaskLog, error) {
	return scanTask(s.db.QueryRow(`SELECT `+taskLogCols+` FROM task_logs WHERE task_id = ?`, taskID))
}

func (s *Store) GetLatestTaskByLinkid(linkID string) (*TaskLog, error) {
	return s.getTaskByWhere("linkid = ? ORDER BY created_at DESC LIMIT 1", linkID)
}

// GetTaskBySessionID 按 session_id 查询任务（一个 session 可能对应多个 task，取最新）
func (s *Store) GetTaskBySessionID(sessionID string) (*TaskLog, error) {
	return s.getTaskByWhere("session_id = ? ORDER BY created_at DESC LIMIT 1", sessionID)
}

// ListTasksBySessionID 按 session_id 列出所有任务，按创建时间升序（会话历史用）
func (s *Store) ListTasksBySessionID(sessionID string) ([]TaskLog, error) {
	return s.queryTasks("WHERE session_id = ? ORDER BY created_ts ASC", sessionID)
}

// ListTasksByLinkid 按 linkid 列出所有任务，按 finished_ts 升序（历史时间线用）
func (s *Store) ListTasksByLinkid(linkID string, limit int) ([]TaskLog, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.queryTasks("WHERE linkid = ? ORDER BY finished_ts DESC LIMIT ?", linkID, limit)
}

func (s *Store) getTaskByWhere(where string, args ...interface{}) (*TaskLog, error) {
	return scanTask(s.db.QueryRow(`SELECT `+taskLogCols+` FROM task_logs WHERE `+where, args...))
}

func (s *Store) UpdateTaskResult(taskID string, fields map[string]interface{}) error {
	if len(fields) == 0 {
		return nil
	}
	query := "UPDATE task_logs SET "
	var vals []interface{}
	first := true
	for k, v := range fields {
		if !first {
			query += ", "
		}
		query += k + " = ?"
		vals = append(vals, v)
		first = false
	}
	query += " WHERE task_id = ?"
	vals = append(vals, taskID)
	_, err := s.db.Exec(query, vals...)
	return err
}

func (s *Store) HasActiveByLinkid(linkID string) bool {
	return s.HasActiveBySessionKey(linkID)
}

// HasActiveBySessionKey 判断某 session_key 是否有未完成任务。
// session_key 为空返回 false（空 = 不复用，不阻塞并发）。
func (s *Store) HasActiveBySessionKey(sessionKey string) bool {
	if sessionKey == "" {
		return false
	}
	var count int
	s.db.QueryRow("SELECT COUNT(*) FROM task_logs WHERE session_key = ? AND status IN ('pending', 'processing')", sessionKey).Scan(&count)
	return count > 0
}

func (s *Store) CountActiveTasks() int {
	var count int
	s.db.QueryRow("SELECT COUNT(*) FROM task_logs WHERE status IN ('pending', 'processing')").Scan(&count)
	return count
}

func (s *Store) ListActiveTasks() ([]TaskLog, error) {
	return s.queryTasks("WHERE status IN ('pending', 'processing') ORDER BY created_at ASC")
}

func (s *Store) ListTasksPaged(taskID, linkID string, offset, limit int) ([]TaskLog, int, error) {
	where := ""
	var args []interface{}
	if taskID != "" {
		where = "WHERE task_id LIKE ?"
		args = append(args, "%"+taskID+"%")
	}
	if linkID != "" {
		if where == "" {
			where = "WHERE linkid LIKE ?"
		} else {
			where += " AND linkid LIKE ?"
		}
		args = append(args, "%"+linkID+"%")
	}

	var total int
	countQ := "SELECT COUNT(*) FROM task_logs " + where
	s.db.QueryRow(countQ, args...).Scan(&total)

	dataQ := "SELECT " + taskLogCols + " FROM task_logs " + where + " ORDER BY created_at DESC LIMIT ? OFFSET ?"
	dataArgs := append(append([]interface{}{}, args...), limit, offset)
	rows, err := s.db.Query(dataQ, dataArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	tasks, err := scanTasks(rows)
	return tasks, total, err
}

// ListTasksPagedByTitle 按 title 精确查询（title 为入队时提取的 display_field 快照）。
func (s *Store) ListTasksPagedByTitle(title string, offset, limit int) ([]TaskLog, int, error) {
	var total int
	s.db.QueryRow("SELECT COUNT(*) FROM task_logs WHERE title = ?", title).Scan(&total)
	rows, err := s.db.Query("SELECT "+taskLogCols+" FROM task_logs WHERE title = ? ORDER BY created_ts DESC LIMIT ? OFFSET ?", title, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	tasks, err := scanTasks(rows)
	return tasks, total, err
}

// ListTasksPagedBySessionKey 按 session_key 精确查询（入队时提取的快照）。
func (s *Store) ListTasksPagedBySessionKey(sessionKey string, offset, limit int) ([]TaskLog, int, error) {
	var total int
	s.db.QueryRow("SELECT COUNT(*) FROM task_logs WHERE session_key = ?", sessionKey).Scan(&total)
	rows, err := s.db.Query("SELECT "+taskLogCols+" FROM task_logs WHERE session_key = ? ORDER BY created_ts DESC LIMIT ? OFFSET ?", sessionKey, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	tasks, err := scanTasks(rows)
	return tasks, total, err
}

// GetLightByTaskID 按 task_id 精确查询（limit 1）。
func (s *Store) GetLightByTaskID(taskID string) (*TaskLog, error) {
	return s.GetTaskLog(taskID)
}

// ListLatestTasks 返回最新 N 条任务（SDK Trace tab 默认列表用）。
func (s *Store) ListLatestTasks(limit int) ([]TaskLog, error) {
	if limit <= 0 {
		limit = 5
	}
	return s.queryTasks("ORDER BY created_at DESC LIMIT ?", limit)
}

// ListLatestCompleted 返回最新 N 条已完成任务（SDK Trace 默认列表用；处理中任务尚无 sdk_trace）。
func (s *Store) ListLatestCompleted(limit int) ([]TaskLog, error) {
	if limit <= 0 {
		limit = 5
	}
	return s.queryTasks("WHERE status = 'completed' ORDER BY created_ts DESC LIMIT ?", limit)
}

func (s *Store) queryTasks(where string, args ...interface{}) ([]TaskLog, error) {
	rows, err := s.db.Query("SELECT "+taskLogCols+" FROM task_logs "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTasks(rows)
}

func scanTasks(rows *sql.Rows) ([]TaskLog, error) {
	var out []TaskLog
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, nil
}

// ── SdkTrace（独立表，避免大字段拖慢 task_logs 列表查询） ──

type SdkTrace struct {
	ID       int    `json:"id"`
	TaskID   string `json:"task_id"`
	SdkTrace string `json:"sdk_trace"`
}

// UpsertSdkTrace 写入或覆盖某任务的 sdk_trace。
func (s *Store) UpsertSdkTrace(taskID, sdkTrace string) error {
	_, err := s.db.Exec(
		`INSERT INTO sdk_traces (task_id, sdk_trace, created_ts) VALUES (?, ?, ?)
		 ON CONFLICT(task_id) DO UPDATE SET sdk_trace = excluded.sdk_trace`,
		taskID, sdkTrace, time.Now().UnixMilli(),
	)
	return err
}

// GetSdkTrace 返回某任务的 sdk_trace（无则空字符串）。
func (s *Store) GetSdkTrace(taskID string) string {
	var v string
	if err := s.db.QueryRow("SELECT sdk_trace FROM sdk_traces WHERE task_id = ?", taskID).Scan(&v); err != nil {
		return ""
	}
	return v
}

// ListSdkTracesBySession 返回某 session 名下所有任务的 sdk_trace（按 task 创建时间升序）。
// 会话历史快照需要把同一 session 被 resume 复用后拆到多条 task 的 trace 合并。
func (s *Store) ListSdkTracesBySession(sessionID string) ([]SdkTrace, error) {
	rows, err := s.db.Query(
		`SELECT st.id, st.task_id, st.sdk_trace
		 FROM sdk_traces st
		 JOIN task_logs t ON t.task_id = st.task_id
		 WHERE t.session_id = ?
		 ORDER BY t.created_ts ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SdkTrace
	for rows.Next() {
		var st SdkTrace
		if err := rows.Scan(&st.ID, &st.TaskID, &st.SdkTrace); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

// DeleteSdkTracesByTaskIDs 删除一批任务的 sdk_trace（清理过期任务用）。
func (s *Store) DeleteSdkTracesByTaskIDs(taskIDs []string) error {
	if len(taskIDs) == 0 {
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(taskIDs)), ",")
	args := make([]interface{}, len(taskIDs))
	for i, id := range taskIDs {
		args[i] = id
	}
	_, err := s.db.Exec("DELETE FROM sdk_traces WHERE task_id IN ("+placeholders+")", args...)
	return err
}

// ClearSdkTraces 清空 sdk_traces 表（数据管理用）。
func (s *Store) ClearSdkTraces() error {
	_, err := s.db.Exec("DELETE FROM sdk_traces")
	return err
}

// CountSdkTraces 返回 sdk_traces 表行数（数据管理用）。
func (s *Store) CountSdkTraces() int {
	var c int
	s.db.QueryRow("SELECT COUNT(*) FROM sdk_traces").Scan(&c)
	return c
}

// CountSessions 返回 sessions 表行数（数据管理用）。
func (s *Store) CountSessions() int {
	var c int
	s.db.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&c)
	return c
}

// ClearSessions 清空 sessions 表（数据管理用）。
func (s *Store) ClearSessions() error {
	_, err := s.db.Exec("DELETE FROM sessions")
	return err
}

// CountTasks 返回 task_logs 表行数（数据管理用）。
func (s *Store) CountTasks() int {
	var c int
	s.db.QueryRow("SELECT COUNT(*) FROM task_logs").Scan(&c)
	return c
}

// ClearTasks 清空 task_logs 表（数据管理用）。
func (s *Store) ClearTasks() error {
	_, err := s.db.Exec("DELETE FROM task_logs")
	return err
}

// ── Runner ──

type Runner struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Addr            string `json:"addr"`
	Capacity        int    `json:"capacity"`
	Status          string `json:"status"`
	LastHeartbeatTs int64  `json:"last_heartbeat_ts"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

// SyncRunners 用静态列表同步 runners 表（INSERT OR REPLACE），返回同步后的全部 runner。
func (s *Store) SyncRunners(runners []Runner) ([]Runner, error) {
	for _, r := range runners {
		now := time.Now().UnixMilli()
		ts := timeFmt(now)
		_, err := s.db.Exec(
			`INSERT INTO runners (id, name, addr, capacity, status, last_heartbeat_ts, created_at, updated_at)
			 VALUES (?, ?, ?, ?, 'up', NULL, ?, ?)
			 ON CONFLICT(name) DO UPDATE SET
			   addr = excluded.addr,
			   capacity = excluded.capacity,
			   updated_at = excluded.updated_at`,
			r.ID, r.Name, r.Addr, r.Capacity, ts, now,
		)
		if err != nil {
			return nil, err
		}
	}
	return s.ListRunners()
}

// ListRunners 返回全部 runner（按 name 排序）。
func (s *Store) ListRunners() ([]Runner, error) {
	rows, err := s.db.Query(`SELECT id, name, addr, capacity, status,
		COALESCE(last_heartbeat_ts,0), COALESCE(created_at,''), COALESCE(updated_at,'')
		FROM runners ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Runner
	for rows.Next() {
		var r Runner
		if err := rows.Scan(&r.ID, &r.Name, &r.Addr, &r.Capacity, &r.Status, &r.LastHeartbeatTs, &r.CreatedAt, &r.UpdatedAt); err != nil {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// GetRunner 按 id 取 runner。
func (s *Store) GetRunner(id string) (*Runner, error) {
	row := s.db.QueryRow(`SELECT id, name, addr, capacity, status,
		COALESCE(last_heartbeat_ts,0), COALESCE(created_at,''), COALESCE(updated_at,'')
		FROM runners WHERE id = ?`, id)
	var r Runner
	err := row.Scan(&r.ID, &r.Name, &r.Addr, &r.Capacity, &r.Status, &r.LastHeartbeatTs, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &r, err
}

// HeartbeatRunner 更新 runner 心跳（status=up + 时间戳）。
func (s *Store) HeartbeatRunner(id string) {
	now := time.Now().UnixMilli()
	_, _ = s.db.Exec("UPDATE runners SET status='up', last_heartbeat_ts=?, updated_at=? WHERE id=?", now, timeFmt(now), id)
}

// MarkRunnerDown 标记 runner 不可用。
func (s *Store) MarkRunnerDown(id string) {
	now := time.Now().UnixMilli()
	_, _ = s.db.Exec("UPDATE runners SET status='down', updated_at=? WHERE id=?", timeFmt(now), id)
}

// ── Session ──

type Session struct {
	SessionID   string `json:"session_id"`
	SessionKey  string `json:"session_key"`
	Status      string `json:"status"`
	RunnerID    string `json:"runner_id"`
	ResumeCount int    `json:"resume_count"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	CreatedTs   int64  `json:"created_ts"`
	UpdatedTs   int64  `json:"updated_ts"`
}

const sessionCols = `session_id, COALESCE(session_key,''), status, COALESCE(runner_id,''), COALESCE(resume_count,0),
	COALESCE(created_at,''), COALESCE(updated_at,''), COALESCE(created_ts,0), COALESCE(updated_ts,0)`

func scanSession(sc rowScanner) (*Session, error) {
	var sess Session
	err := sc.Scan(&sess.SessionID, &sess.SessionKey, &sess.Status, &sess.RunnerID, &sess.ResumeCount,
		&sess.CreatedAt, &sess.UpdatedAt, &sess.CreatedTs, &sess.UpdatedTs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sess, nil
}

// GetSessionByKey 返回某 session_key 下仍 active 的会话。
// session_key 为空返回 nil（空 = 不复用，每次新建）。
func (s *Store) GetSessionByKey(sessionKey string) (*Session, error) {
	if sessionKey == "" {
		return nil, nil
	}
	return scanSession(s.db.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE session_key = ? AND status = 'active'`, sessionKey))
}

// GetSessionByLinkid 兼容旧调用：等同 GetSessionByKey（老数据已把 linkid 迁为 session_key）。
func (s *Store) GetSessionByLinkid(linkID string) (*Session, error) {
	return s.GetSessionByKey(linkID)
}

// UpsertSessionByKey 写入或更新一个以 session_key 分组的会话。
// 新建时关闭该 key 下仍 active 的旧会话；复用（同 session_id）时保留 resume_count。
func (s *Store) UpsertSessionByKey(sessionID, sessionKey string, runnerID ...string) error {
	now := time.Now().UnixMilli()
	ts := timeFmt(now)
	rid := ""
	if len(runnerID) > 0 {
		rid = runnerID[0]
	}

	// 同一 session_key 至多一条 active；新建前先关闭该 key 下仍 active 的旧会话。
	if sessionKey != "" {
		_, _ = s.db.Exec(
			`UPDATE sessions SET status = 'closed', updated_at = ?, updated_ts = ? WHERE session_key = ? AND status = 'active' AND session_id != ?`,
			ts, now, sessionKey, sessionID,
		)
	}

	_, err := s.db.Exec(
		`INSERT INTO sessions (session_id, session_key, status, runner_id, resume_count, created_at, updated_at, created_ts, updated_ts)
		 VALUES (?, ?, 'active', ?, 0, ?, ?, ?, ?)
		 ON CONFLICT(session_id) DO UPDATE SET
		   session_key = excluded.session_key,
		   status = 'active',
		   resume_count = CASE WHEN excluded.session_id = sessions.session_id THEN sessions.resume_count ELSE 0 END,
		   runner_id = CASE WHEN excluded.runner_id != '' THEN excluded.runner_id ELSE sessions.runner_id END,
		   updated_at = excluded.updated_at,
		   updated_ts = excluded.updated_ts`,
		sessionID, sessionKey, rid, ts, ts, now, now,
	)
	return err
}

// UpsertSession 兼容旧调用：以 linkid 作为 session_key 分组。
func (s *Store) UpsertSession(sessionID, linkID string, runnerID ...string) error {
	return s.UpsertSessionByKey(sessionID, linkID, runnerID...)
}

func (s *Store) ListAllSessions() ([]Session, error) {
	rows, err := s.db.Query(`SELECT ` + sessionCols + ` FROM sessions ORDER BY updated_ts DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		if sess, err := scanSession(rows); err == nil && sess != nil {
			out = append(out, *sess)
		}
	}
	return out, nil
}

// ListSessionsPaged 分页列出会话（按 updated_ts 倒序）。
func (s *Store) ListSessionsPaged(offset, limit int) ([]Session, int, error) {
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(`SELECT `+sessionCols+` FROM sessions ORDER BY updated_ts DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		if sess, err := scanSession(rows); err == nil && sess != nil {
			out = append(out, *sess)
		}
	}
	return out, total, nil
}

func (s *Store) GetSession(sessionID string) (*Session, error) {
	return scanSession(s.db.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE session_id = ?`, sessionID))
}

// TouchSession 有新任务命中该 session 时刷新「更新时间」（保持 status 为 active）并累计复用次数。
func (s *Store) TouchSession(sessionID string) bool {
	now := time.Now().UnixMilli()
	ts := timeFmt(now)
	result, err := s.db.Exec(
		"UPDATE sessions SET status = 'active', resume_count = resume_count + 1, updated_at = ?, updated_ts = ? WHERE session_id = ?",
		ts, now, sessionID,
	)
	if err != nil {
		return false
	}
	n, _ := result.RowsAffected()
	return n > 0
}

// CloseIdleSessions 关闭已闲置超过 idleDays 天（自 updated_ts 起算）仍为 active 的会话。
// 仅改 status，不动 updated_at/updated_ts，避免重置 retention 时钟。返回关闭的会话。
func (s *Store) CloseIdleSessions(idleDays int) []Session {
	if idleDays <= 0 {
		return nil
	}
	cutoffMs := time.Now().UnixMilli() - int64(idleDays*24*3600*1000)
	rows, err := s.db.Query(`SELECT `+sessionCols+` FROM sessions WHERE status = 'active' AND updated_ts < ?`, cutoffMs)
	if err != nil {
		return nil
	}
	var expired []Session
	for rows.Next() {
		if sess, err := scanSession(rows); err == nil && sess != nil {
			expired = append(expired, *sess)
		}
	}
	rows.Close()
	if len(expired) > 0 {
		_, _ = s.db.Exec(`UPDATE sessions SET status = 'closed' WHERE status = 'active' AND updated_ts < ?`, cutoffMs)
	}
	return expired
}

// CountByCreatedRange 统计 created_ts ∈ [startTs, endTs) 的任务数（导出校验用）。
func (s *Store) CountByCreatedRange(startTs, endTs int64) int {
	var c int
	s.db.QueryRow(`SELECT COUNT(*) FROM task_logs WHERE created_ts >= ? AND created_ts < ?`, startTs, endTs).Scan(&c)
	return c
}

// ListByCreatedRange 按 created_ts 半开区间 [startTs, endTs) 做 keyset 分页导出。
func (s *Store) ListByCreatedRange(startTs, endTs, afterTs int64, afterTaskID string, limit int) ([]TaskLog, error) {
	return s.queryTasks(
		`WHERE created_ts >= ? AND created_ts < ? AND (created_ts > ? OR (created_ts = ? AND task_id > ?))
		 ORDER BY created_ts ASC, task_id ASC LIMIT ?`,
		startTs, endTs, afterTs, afterTs, afterTaskID, limit,
	)
}

// CloseSession 将会话标记为 closed
func (s *Store) CloseSession(sessionID string) bool {
	now := time.Now().UnixMilli()
	ts := timeFmt(now)
	result, err := s.db.Exec(
		"UPDATE sessions SET status = 'closed', updated_at = ?, updated_ts = ? WHERE session_id = ?",
		ts, now, sessionID,
	)
	if err != nil {
		return false
	}
	n, _ := result.RowsAffected()
	return n > 0
}

// CancelByLinkid 兼容旧调用：取消某 linkid 下所有未完成任务。
func (s *Store) CancelByLinkid(linkID string) int {
	return s.CancelBySessionKey(linkID)
}

// CancelBySessionKey 取消某 session_key 下所有未完成任务。
func (s *Store) CancelBySessionKey(sessionKey string) int {
	if sessionKey == "" {
		return 0
	}
	now := time.Now().UnixMilli()
	ts := timeFmt(now)
	result, err := s.db.Exec(
		"UPDATE task_logs SET status = 'cancelled', finished_at = ?, finished_ts = ? WHERE session_key = ? AND status IN ('pending', 'processing')",
		ts, now, sessionKey,
	)
	if err != nil {
		return 0
	}
	n, _ := result.RowsAffected()
	return int(n)
}

func (s *Store) RemoveSession(sessionID string) bool {
	result, err := s.db.Exec("DELETE FROM sessions WHERE session_id = ?", sessionID)
	if err != nil {
		return false
	}
	n, _ := result.RowsAffected()
	return n > 0
}

// BackfillTaskSessions 为历史遗留任务补齐 session：老版本只有在 dsh 启动成功后
// 才写入 session，导致部分失败任务无 session_id。这里按 session_key（老数据为 linkid）
// 分组，为每个缺少 session_id 的分组创建一条 session（session_id = "s-"+task_id），
// 并把该分组下所有任务的 session_id 回填。返回补齐的分组数量。
func (s *Store) BackfillTaskSessions() int {
	rows, err := s.db.Query(`SELECT DISTINCT COALESCE(session_key, linkid) AS grp FROM task_logs
		WHERE COALESCE(session_id,'') = '' AND COALESCE(session_key, linkid) IS NOT NULL AND COALESCE(session_key, linkid) != ''`)
	if err != nil {
		return 0
	}
	var groups []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			groups = append(groups, id)
		}
	}
	rows.Close()

	backfilled := 0
	for _, key := range groups {
		// 该分组若已有 active session 则直接复用其 session_id
		var existingSid string
		err := s.db.QueryRow("SELECT session_id FROM sessions WHERE session_key = ? AND status = 'active' LIMIT 1", key).Scan(&existingSid)
		sessionID := existingSid
		if err != nil || sessionID == "" {
			var taskID string
			if err := s.db.QueryRow("SELECT task_id FROM task_logs WHERE COALESCE(session_key, linkid) = ? ORDER BY created_ts ASC LIMIT 1", key).Scan(&taskID); err != nil || taskID == "" {
				continue
			}
			sessionID = "s-" + taskID
			_ = s.UpsertSessionByKey(sessionID, key)
		}
		if _, err := s.db.Exec("UPDATE task_logs SET session_id = ? WHERE COALESCE(session_key, linkid) = ? AND COALESCE(session_id,'') = ''", sessionID, key); err == nil {
			backfilled++
		}
	}
	return backfilled
}

// ── PromptConfig（加密 KV） ──

var secretKey []byte

func InitCrypto(dataDir string) error {
	keyFile := filepath.Join(dataDir, "secrets.key")
	key, err := os.ReadFile(keyFile)
	if err != nil || len(key) != 32 {
		key = make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, key); err != nil {
			return fmt.Errorf("rand: %w", err)
		}
		if err := os.WriteFile(keyFile, key, 0600); err != nil {
			return fmt.Errorf("write secrets.key: %w", err)
		}
	}
	secretKey = key
	return nil
}

func encryptValue(plain string) (enc, iv, tag string) {
	if secretKey == nil || plain == "" {
		return plain, "", ""
	}
	block, err := aes.NewCipher(secretKey)
	if err != nil {
		return plain, "", ""
	}
	aesgcm, err := cipher.NewGCM(block)
	if err != nil {
		return plain, "", ""
	}
	nonce := make([]byte, aesgcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return plain, "", ""
	}
	ciphertext := aesgcm.Seal(nil, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(ciphertext), base64.StdEncoding.EncodeToString(nonce), ""
}

// EncryptPlain 加密一段明文（供 gateway 存储 api_auth_token 加密副本用）。
func EncryptPlain(plain string) (enc, iv, tag string) {
	return encryptValue(plain)
}

// DecryptPlain 解密一段密文（失败返回空串）。
func DecryptPlain(enc, iv, tag string) string {
	return decryptValue(enc, iv, tag)
}

func decryptValue(enc, iv, tag string) string {
	if secretKey == nil || enc == "" {
		return enc
	}
	_ = tag
	block, err := aes.NewCipher(secretKey)
	if err != nil {
		return enc
	}
	aesgcm, err := cipher.NewGCM(block)
	if err != nil {
		return enc
	}
	ciphertext, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return enc
	}
	nonce, err := base64.StdEncoding.DecodeString(iv)
	if err != nil {
		return enc
	}
	plain, err := aesgcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return enc
	}
	return string(plain)
}

type ConfigRow struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	IsSecret  bool   `json:"is_secret"`
	Note      string `json:"note"`
	UpdatedAt string `json:"updated_at"`
}

func (s *Store) ImportConfigRows(rows []ConfigRow) error {
	now := timeFmt(time.Now().UnixMilli())
	for _, row := range rows {
		enc, iv, tag := encryptValue(row.Value)
		isSecret := 0
		if row.IsSecret {
			isSecret = 1
		}
		_, err := s.db.Exec(
			`INSERT INTO prompt_config (key, value_enc, iv, tag, is_secret, note, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value_enc=excluded.value_enc, iv=excluded.iv,
			 tag=excluded.tag, is_secret=excluded.is_secret, note=excluded.note, updated_at=excluded.updated_at`,
			row.Key, enc, iv, tag, isSecret, row.Note, now,
		)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) GetConfigPlain(key string) (string, bool) {
	var enc, iv, tag string
	err := s.db.QueryRow("SELECT value_enc, iv, tag FROM prompt_config WHERE key = ?", key).Scan(&enc, &iv, &tag)
	if err != nil {
		return "", false
	}
	return decryptValue(enc, iv, tag), true
}

func (s *Store) GetAllConfigPlain() map[string]string {
	out := make(map[string]string)
	rows, err := s.db.Query("SELECT key, value_enc, iv, tag FROM prompt_config")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k, enc, iv, tag string
		if err := rows.Scan(&k, &enc, &iv, &tag); err != nil {
			continue
		}
		if val := decryptValue(enc, iv, tag); val != "" {
			out[k] = val
		}
	}
	return out
}

// IsSensitiveKey 判断 key 是否为敏感项：以 .token/.key/.secret/.password 或
// _token/_key/_secret/_password 结尾视为敏感（与 CSV 导入、dp-agt 的判定规则一致）。
func IsSensitiveKey(key string) bool {
	for _, suffix := range []string{"token", "secret", "password", "key"} {
		if strings.HasSuffix(key, "_"+suffix) || strings.HasSuffix(key, "."+suffix) {
			return true
		}
	}
	return false
}

// UpsertConfigItem 单条新增/更新 prompt_config（页面直接添加环境变量用）。
func (s *Store) UpsertConfigItem(key, value, note string) error {
	enc, iv, tag := encryptValue(value)
	isSecret := 0
	if IsSensitiveKey(key) {
		isSecret = 1
	}
	_, err := s.db.Exec(
		`INSERT INTO prompt_config (key, value_enc, iv, tag, is_secret, note, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_enc=excluded.value_enc, iv=excluded.iv,
		 tag=excluded.tag, is_secret=excluded.is_secret, note=excluded.note, updated_at=excluded.updated_at`,
		key, enc, iv, tag, isSecret, note, timeFmt(time.Now().UnixMilli()),
	)
	return err
}

// DeleteConfigItem 删除单个 prompt_config 项，返回是否真的删除了一行。
func (s *Store) DeleteConfigItem(key string) bool {
	result, err := s.db.Exec("DELETE FROM prompt_config WHERE key = ?", key)
	if err != nil {
		return false
	}
	n, _ := result.RowsAffected()
	return n > 0
}

func (s *Store) ListConfigRows(reveal bool) []ConfigRow {
	rows, err := s.db.Query("SELECT key, value_enc, iv, tag, is_secret, COALESCE(note,''), COALESCE(updated_at,'') FROM prompt_config ORDER BY key")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []ConfigRow
	for rows.Next() {
		var k, enc, iv, tag, note, updatedAt string
		var isSecret int
		if err := rows.Scan(&k, &enc, &iv, &tag, &isSecret, &note, &updatedAt); err != nil {
			continue
		}
		plain := decryptValue(enc, iv, tag)
		if isSecret == 1 && !reveal {
			plain = maskValue(plain)
		}
		out = append(out, ConfigRow{Key: k, Value: plain, IsSecret: isSecret == 1, Note: note, UpdatedAt: updatedAt})
	}
	return out
}

func (s *Store) ListConfigKeys() []string {
	rows, err := s.db.Query("SELECT key FROM prompt_config ORDER BY key")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		rows.Scan(&k)
		out = append(out, k)
	}
	return out
}

func (s *Store) AllConfigKeysSet() map[string]bool {
	set := make(map[string]bool)
	for _, k := range s.ListConfigKeys() {
		set[k] = true
	}
	return set
}

func (s *Store) ClearConfigRows() error {
	_, err := s.db.Exec("DELETE FROM prompt_config")
	return err
}

// ── Config KV ──

func (s *Store) GetConfig(key string) string {
	var val string
	s.db.QueryRow("SELECT value FROM config WHERE key = ?", key).Scan(&val)
	return val
}

func (s *Store) SetConfig(key, value, note string) error {
	_, err := s.db.Exec("INSERT INTO config (key, value, note) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, note=excluded.note", key, value, note)
	return err
}

// DelConfig 删除配置项
func (s *Store) DelConfig(key string) error {
	_, err := s.db.Exec("DELETE FROM config WHERE key = ?", key)
	return err
}

// ── Users ──

type User struct {
	ID            int    `json:"id"`
	Username      string `json:"username"`
	PasswordHash  string `json:"-"`
	Role          int    `json:"role"`
	Note          string `json:"note"`
	MustChangePwd bool   `json:"must_change_pwd"`
	UserVersion   int    `json:"user_version"`
	CreatedAt     string `json:"created_at"`
	CreatedTs     int64  `json:"created_ts"`
}

func (s *Store) GetUser(username string) (*User, error) {
	row := s.db.QueryRow("SELECT id, username, password_hash, role, COALESCE(note,''), COALESCE(must_change_pwd,0), COALESCE(user_version,1), COALESCE(created_at,''), COALESCE(created_ts,0) FROM users WHERE username = ?", username)
	var u User
	err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.Note, &u.MustChangePwd, &u.UserVersion, &u.CreatedAt, &u.CreatedTs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &u, err
}

func (s *Store) ListUsers() ([]User, error) {
	rows, err := s.db.Query("SELECT id, username, password_hash, role, COALESCE(note,''), COALESCE(must_change_pwd,0), COALESCE(user_version,1), COALESCE(created_at,''), COALESCE(created_ts,0) FROM users ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.Note, &u.MustChangePwd, &u.UserVersion, &u.CreatedAt, &u.CreatedTs); err != nil {
			continue
		}
		out = append(out, u)
	}
	return out, nil
}

func (s *Store) CreateUser(username, hash string, role int, note string) (bool, error) {
	now := time.Now().UnixMilli()
	_, err := s.db.Exec(
		"INSERT INTO users (username, password_hash, role, note, must_change_pwd, user_version, created_at, created_ts) VALUES (?, ?, ?, ?, 0, 1, ?, ?)",
		username, hash, role, note, timeFmt(now), now,
	)
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) DeleteUser(username string) bool {
	result, err := s.db.Exec("DELETE FROM users WHERE username = ?", username)
	if err != nil {
		return false
	}
	n, _ := result.RowsAffected()
	return n > 0
}

func (s *Store) UpdatePassword(username, hash string) bool {
	result, err := s.db.Exec("UPDATE users SET password_hash = ?, user_version = user_version + 1 WHERE username = ?", hash, username)
	if err != nil {
		return false
	}
	n, _ := result.RowsAffected()
	return n > 0
}

func (s *Store) ClearMustChangePwd(username string) bool {
	result, err := s.db.Exec("UPDATE users SET must_change_pwd = 0 WHERE username = ?", username)
	if err != nil {
		return false
	}
	n, _ := result.RowsAffected()
	return n > 0
}

func (s *Store) IncrementUserVersion(username string) {
	_, _ = s.db.Exec("UPDATE users SET user_version = user_version + 1 WHERE username = ?", username)
}

// ── PromptVersion（提示词历史版本，供回溯） ──

type PromptVersion struct {
	ID          int64  `json:"id"`
	File        string `json:"file"`
	Version     int    `json:"version"`
	Content     string `json:"content"`
	ContentHash string `json:"content_hash"`
	PrevHash    string `json:"prev_hash"`
	BatchID     string `json:"batch_id"`
	BatchLabel  string `json:"batch_label"`
	Source      string `json:"source"`
	Stage       string `json:"stage"`
	By          string `json:"by"`
	FromIP      string `json:"from_ip"`
	CreatedTs   int64  `json:"created_ts"`
	CreatedAt   string `json:"created_at"`
}

const (
	promptVersionMaxPerFile = 100
	promptVersionMaxBatches = 50
	promptVersionMaxAgeMs   = 180 * 24 * 3600 * 1000
)

// AddPromptVersion 记录一个版本快照；内容与上一版一致且非 force 时跳过（去重）。
func (s *Store) AddPromptVersion(p PromptVersion, force bool) (*PromptVersion, error) {
	var lastHash string
	var lastVersion int
	row := s.db.QueryRow(`SELECT content_hash, MAX(version) FROM prompt_versions WHERE file = ?`, p.File)
	_ = row.Scan(&lastHash, &lastVersion)

	if !force && lastHash == p.ContentHash {
		return nil, nil
	}

	p.Version = lastVersion + 1
	now := time.Now().UnixMilli()
	nowStr := timeFmt(now)
	p.CreatedTs = now
	p.CreatedAt = nowStr

	res, err := s.db.Exec(
		`INSERT INTO prompt_versions (file, version, content, content_hash, prev_hash, batch_id, batch_label, source, stage, by, from_ip, created_ts, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.File, p.Version, p.Content, p.ContentHash, lastHash, p.BatchID, p.BatchLabel, p.Source, p.Stage, p.By, p.FromIP, p.CreatedTs, p.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	p.ID = id
	s.prunePromptVersions(p.File, p.BatchID)
	return &p, nil
}

func (s *Store) prunePromptVersions(file, batchID string) {
	// 单文件超过上限 → 裁最旧
	_, _ = s.db.Exec(
		`DELETE FROM prompt_versions WHERE file = ? AND id NOT IN (
		   SELECT id FROM prompt_versions WHERE file = ? ORDER BY version DESC LIMIT ?)`,
		file, file, promptVersionMaxPerFile,
	)
	// 上传批次超过上限 → 整批裁最旧
	if batchID != "" {
		var excess []string
		rows, _ := s.db.Query(`SELECT batch_id FROM prompt_versions WHERE batch_id IS NOT NULL GROUP BY batch_id ORDER BY MIN(created_ts) DESC`)
		for rows.Next() {
			var b string
			if rows.Scan(&b) == nil {
				excess = append(excess, b)
			}
		}
		rows.Close()
		if len(excess) > promptVersionMaxBatches {
			for _, b := range excess[promptVersionMaxBatches:] {
				_, _ = s.db.Exec(`DELETE FROM prompt_versions WHERE batch_id = ?`, b)
			}
		}
	}
	// 全表时间窗兜底：仅裁非最新版本
	cutoff := time.Now().UnixMilli() - promptVersionMaxAgeMs
	_, _ = s.db.Exec(
		`DELETE FROM prompt_versions WHERE created_ts < ? AND id NOT IN (
		   SELECT pv.id FROM prompt_versions pv
		   WHERE pv.id = (SELECT pv2.id FROM prompt_versions pv2 WHERE pv2.file = pv.file ORDER BY pv2.version DESC LIMIT 1))`,
		cutoff,
	)
}

func (s *Store) ListPromptVersionsMeta(file string) []PromptVersion {
	rows, err := s.db.Query(`SELECT id, file, version, '', content_hash, COALESCE(prev_hash,''), COALESCE(batch_id,''), COALESCE(batch_label,''), source, COALESCE(stage,''), COALESCE(by,''), COALESCE(from_ip,''), created_ts, created_at
		FROM prompt_versions WHERE file = ? ORDER BY version DESC`, file)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []PromptVersion
	for rows.Next() {
		var v PromptVersion
		if rows.Scan(&v.ID, &v.File, &v.Version, &v.Content, &v.ContentHash, &v.PrevHash, &v.BatchID, &v.BatchLabel, &v.Source, &v.Stage, &v.By, &v.FromIP, &v.CreatedTs, &v.CreatedAt) == nil {
			out = append(out, v)
		}
	}
	return out
}

func (s *Store) GetPromptVersion(id int64) *PromptVersion {
	row := s.db.QueryRow(`SELECT id, file, version, content, content_hash, COALESCE(prev_hash,''), COALESCE(batch_id,''), COALESCE(batch_label,''), source, COALESCE(stage,''), COALESCE(by,''), COALESCE(from_ip,''), created_ts, created_at
		FROM prompt_versions WHERE id = ?`, id)
	var v PromptVersion
	if err := row.Scan(&v.ID, &v.File, &v.Version, &v.Content, &v.ContentHash, &v.PrevHash, &v.BatchID, &v.BatchLabel, &v.Source, &v.Stage, &v.By, &v.FromIP, &v.CreatedTs, &v.CreatedAt); err != nil {
		return nil
	}
	return &v
}

func (s *Store) ListPromptVersionsForBatch(batchID string) []PromptVersion {
	rows, err := s.db.Query(`SELECT id, file, version, content, content_hash, COALESCE(prev_hash,''), COALESCE(batch_id,''), COALESCE(batch_label,''), source, COALESCE(stage,''), COALESCE(by,''), COALESCE(from_ip,''), created_ts, created_at
		FROM prompt_versions WHERE batch_id = ? ORDER BY file, version DESC`, batchID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []PromptVersion
	for rows.Next() {
		var v PromptVersion
		if rows.Scan(&v.ID, &v.File, &v.Version, &v.Content, &v.ContentHash, &v.PrevHash, &v.BatchID, &v.BatchLabel, &v.Source, &v.Stage, &v.By, &v.FromIP, &v.CreatedTs, &v.CreatedAt) == nil {
			out = append(out, v)
		}
	}
	return out
}

// PromptVersionBatch 上传批次摘要。
type PromptVersionBatch struct {
	BatchID    string `json:"batch_id"`
	BatchLabel string `json:"batch_label"`
	FileCount  int    `json:"file_count"`
	CreatedTs  int64  `json:"created_ts"`
	CreatedAt  string `json:"created_at"`
}

func (s *Store) ListPromptVersionBatches() []PromptVersionBatch {
	rows, err := s.db.Query(`SELECT batch_id, MAX(COALESCE(batch_label,'')), COUNT(*), MIN(created_ts), MIN(created_at)
		FROM prompt_versions WHERE batch_id IS NOT NULL GROUP BY batch_id ORDER BY created_ts DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []PromptVersionBatch
	for rows.Next() {
		var b PromptVersionBatch
		if rows.Scan(&b.BatchID, &b.BatchLabel, &b.FileCount, &b.CreatedTs, &b.CreatedAt) == nil {
			out = append(out, b)
		}
	}
	return out
}

// ── ExportJob（异步导出 task_logs → CSV） ──

type ExportJob struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Status     string `json:"status"`
	Format     string `json:"format"`
	StartAt    string `json:"start_at"`
	EndAt      string `json:"end_at"`
	StartTs    int64  `json:"start_ts"`
	EndTs      int64  `json:"end_ts"`
	FileName   string `json:"file_name"`
	FilePath   string `json:"file_path"`
	SizeBytes  int64  `json:"size_bytes"`
	RowCount   int64  `json:"row_count"`
	Error      string `json:"error"`
	CreatedAt  string `json:"created_at"`
	CreatedTs  int64  `json:"created_ts"`
	FinishedAt string `json:"finished_at"`
}

func (s *Store) CreateExportJob(j *ExportJob) error {
	_, err := s.db.Exec(
		`INSERT INTO export_jobs (id, type, status, format, start_at, end_at, start_ts, end_ts, file_name, file_path, size_bytes, row_count, error, created_at, created_ts, finished_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.Type, j.Status, j.Format, j.StartAt, j.EndAt, j.StartTs, j.EndTs, j.FileName, j.FilePath, j.SizeBytes, j.RowCount, j.Error, j.CreatedAt, j.CreatedTs, j.FinishedAt,
	)
	return err
}

func (s *Store) GetExportJob(id string) *ExportJob {
	row := s.db.QueryRow(`SELECT id, type, status, format, COALESCE(start_at,''), COALESCE(end_at,''), COALESCE(start_ts,0), COALESCE(end_ts,0), COALESCE(file_name,''), COALESCE(file_path,''), COALESCE(size_bytes,0), COALESCE(row_count,0), COALESCE(error,''), COALESCE(created_at,''), COALESCE(created_ts,0), COALESCE(finished_at,'')
		FROM export_jobs WHERE id = ?`, id)
	var j ExportJob
	if err := row.Scan(&j.ID, &j.Type, &j.Status, &j.Format, &j.StartAt, &j.EndAt, &j.StartTs, &j.EndTs, &j.FileName, &j.FilePath, &j.SizeBytes, &j.RowCount, &j.Error, &j.CreatedAt, &j.CreatedTs, &j.FinishedAt); err != nil {
		return nil
	}
	return &j
}

func (s *Store) UpdateExportJob(id string, fields map[string]interface{}) error {
	if len(fields) == 0 {
		return nil
	}
	query := "UPDATE export_jobs SET "
	var vals []interface{}
	first := true
	for k, v := range fields {
		if !first {
			query += ", "
		}
		query += k + " = ?"
		vals = append(vals, v)
		first = false
	}
	query += " WHERE id = ?"
	vals = append(vals, id)
	_, err := s.db.Exec(query, vals...)
	return err
}

func (s *Store) ListRecentExportJobs(limit int) []ExportJob {
	rows, err := s.db.Query(`SELECT id, type, status, format, COALESCE(start_at,''), COALESCE(end_at,''), COALESCE(start_ts,0), COALESCE(end_ts,0), COALESCE(file_name,''), COALESCE(file_path,''), COALESCE(size_bytes,0), COALESCE(row_count,0), COALESCE(error,''), COALESCE(created_at,''), COALESCE(created_ts,0), COALESCE(finished_at,'')
		FROM export_jobs ORDER BY created_ts DESC LIMIT ?`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []ExportJob
	for rows.Next() {
		var j ExportJob
		if rows.Scan(&j.ID, &j.Type, &j.Status, &j.Format, &j.StartAt, &j.EndAt, &j.StartTs, &j.EndTs, &j.FileName, &j.FilePath, &j.SizeBytes, &j.RowCount, &j.Error, &j.CreatedAt, &j.CreatedTs, &j.FinishedAt) == nil {
			out = append(out, j)
		}
	}
	return out
}

func (s *Store) DeleteExportJob(id string) bool {
	res, err := s.db.Exec(`DELETE FROM export_jobs WHERE id = ?`, id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// DeleteExpiredExportJobs 删除过期导出任务（返回被删 job，用于清理产物文件）。
func (s *Store) DeleteExpiredExportJobs(cutoffMs int64) []ExportJob {
	rows, err := s.db.Query(`SELECT id, type, status, format, COALESCE(start_at,''), COALESCE(end_at,''), COALESCE(start_ts,0), COALESCE(end_ts,0), COALESCE(file_name,''), COALESCE(file_path,''), COALESCE(size_bytes,0), COALESCE(row_count,0), COALESCE(error,''), COALESCE(created_at,''), COALESCE(created_ts,0), COALESCE(finished_at,'')
		FROM export_jobs WHERE created_ts < ?`, cutoffMs)
	if err != nil {
		return nil
	}
	var expired []ExportJob
	for rows.Next() {
		var j ExportJob
		if rows.Scan(&j.ID, &j.Type, &j.Status, &j.Format, &j.StartAt, &j.EndAt, &j.StartTs, &j.EndTs, &j.FileName, &j.FilePath, &j.SizeBytes, &j.RowCount, &j.Error, &j.CreatedAt, &j.CreatedTs, &j.FinishedAt) == nil {
			expired = append(expired, j)
		}
	}
	rows.Close()
	if len(expired) > 0 {
		_, _ = s.db.Exec(`DELETE FROM export_jobs WHERE created_ts < ?`, cutoffMs)
	}
	return expired
}

// ── Cleanup ──

func (s *Store) CleanupExpired(retentionDays int) (deletedTasks int, expiredSessions []Session) {
	cutoffMs := time.Now().UnixMilli() - int64(retentionDays*24*3600*1000)

	// 先取出过期任务 id，删除 task_logs 后一并清理其 sdk_trace。
	rows0, err := s.db.Query("SELECT task_id FROM task_logs WHERE created_ts < ? AND status NOT IN ('pending', 'processing')", cutoffMs)
	var expiredTaskIDs []string
	if err == nil {
		for rows0.Next() {
			var id string
			if rows0.Scan(&id) == nil {
				expiredTaskIDs = append(expiredTaskIDs, id)
			}
		}
		rows0.Close()
	}

	// 过期任务
	result, err := s.db.Exec("DELETE FROM task_logs WHERE created_ts < ? AND status NOT IN ('pending', 'processing')", cutoffMs)
	if err == nil {
		n, _ := result.RowsAffected()
		deletedTasks = int(n)
	}
	_ = s.DeleteSdkTracesByTaskIDs(expiredTaskIDs)

	// sdk_traces 独立过期删除：按自身 created_ts 清理，但保留仍 pending/processing 的任务的 trace。
	_, _ = s.db.Exec(`DELETE FROM sdk_traces
		WHERE created_ts IS NOT NULL AND created_ts < ?
		  AND task_id NOT IN (SELECT task_id FROM task_logs WHERE status IN ('pending', 'processing'))`, cutoffMs)

	// 读过期 session（删除前先读出来方便外部清理磁盘）
	rows, err := s.db.Query(`SELECT ` + sessionCols + ` FROM sessions WHERE updated_ts < ?`, cutoffMs)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			if sess, err := scanSession(rows); err == nil && sess != nil {
				expiredSessions = append(expiredSessions, *sess)
			}
		}
	}
	for _, sess := range expiredSessions {
		s.db.Exec("DELETE FROM sessions WHERE session_id = ?", sess.SessionID)
	}

	return
}

// ActiveSessionIDs 返回所有 active session 的 session_id 集合（供磁盘清理用）。
func (s *Store) ActiveSessionIDs() map[string]bool {
	rows, err := s.db.Query("SELECT session_id FROM sessions WHERE status = 'active'")
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		rows.Scan(&id)
		out[id] = true
	}
	return out
}

// ── 辅助 ──

// columnExists 判断某表是否还存在指定列（迁移时探测旧 schema 用）。
func (s *Store) columnExists(table, column string) bool {
	rows, err := s.db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull int
		var dflt interface{}
		var pk int
		if rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk) == nil && name == column {
			return true
		}
	}
	return false
}

func timeFmt(ms int64) string {
	return time.UnixMilli(ms).Format("2006-01-02 15:04:05.000")
}

// TimeFmt 导出时间格式化，供 gateway 等外部包使用。
func TimeFmt(ms int64) string {
	return timeFmt(ms)
}

// rebuildSessionsTable 把旧 linkid 主键的 sessions 表重建为 session_key 语义。
// 迁移失败不影响启动（老数据仍可读，只是无法启用 session_key 复用）。
func (s *Store) rebuildSessionsTable() error {
	// 已有 session_key 唯一索引说明已重建过，跳过。
	var idxCount int
	s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_sessions_active_key'`).Scan(&idxCount)
	if idxCount > 0 {
		return nil
	}

	_, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS sessions_new (
			session_id   TEXT PRIMARY KEY,
			session_key  TEXT,
			status       TEXT NOT NULL DEFAULT 'active',
			resume_count INTEGER NOT NULL DEFAULT 0,
			runner_id    TEXT,
			created_at   TEXT,
			updated_at   TEXT,
			created_ts   INTEGER,
			updated_ts   INTEGER
		);
		INSERT INTO sessions_new (session_id, session_key, status, resume_count, runner_id, created_at, updated_at, created_ts, updated_ts)
			SELECT session_id, COALESCE(session_key, linkid), status, COALESCE(resume_count,0), runner_id, created_at, updated_at, created_ts, updated_ts
			FROM sessions;
		DROP TABLE sessions;
		ALTER TABLE sessions_new RENAME TO sessions;
	`)
	return err
}

func maskValue(plain string) string {
	if len(plain) <= 4 {
		return "****"
	}
	return plain[:2] + "****" + plain[len(plain)-2:]
}

func HashPassword(pw string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

func CheckPassword(hash, pw string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}

func TimeNowFmt() string {
	return timeFmt(time.Now().UnixMilli())
}

func TimeNowMs() int64 {
	return time.Now().UnixMilli()
}
