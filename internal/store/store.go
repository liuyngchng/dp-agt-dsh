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
			session_id  TEXT PRIMARY KEY,
			linkid      TEXT NOT NULL UNIQUE,
			status      TEXT NOT NULL DEFAULT 'active',
			created_at  TEXT,
			updated_at  TEXT,
			created_ts  INTEGER,
			updated_ts  INTEGER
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

func (s *Store) UpsertInterface(id, name, p, prompt string) error {
	now := time.Now().UnixMilli()
	ts := timeFmt(now)
	_, err := s.db.Exec(
		`INSERT INTO agent_interfaces (id, name, path, prompt, created_at, updated_at, created_ts, updated_ts)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(path) DO UPDATE SET name=excluded.name, prompt=excluded.prompt,
		 updated_at=excluded.updated_at, updated_ts=excluded.updated_ts`,
		id, name, p, prompt, ts, ts, now, now,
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
	RequestBody     string     `json:"request_body"`
	RequestResponse string     `json:"request_response"`
	Prompt          string     `json:"prompt"`
	SdkOutput       string     `json:"sdk_output"`
	ErrorMessage    string     `json:"error_message"`
	CreatedAt       string     `json:"created_at"`
	StartAt         string     `json:"start_at"`
	FinishedAt      string     `json:"finished_at"`
	CreatedTs       int64      `json:"created_ts"`
	StartTs         int64      `json:"start_ts"`
	FinishedTs      int64      `json:"finished_ts"`
}

func (s *Store) CreateTaskLog(t *TaskLog) error {
	_, err := s.db.Exec(
		`INSERT INTO task_logs (task_id, linkid, session_id, path, interface_id, status,
		 request_body, request_response, prompt, sdk_output,
		 error_message,
		 created_at, start_at, finished_at, created_ts, start_ts, finished_ts)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.TaskID, t.LinkID, t.SessionID, t.Path, t.InterfaceID, t.Status,
		t.RequestBody, t.RequestResponse, t.Prompt, t.SdkOutput,
		t.ErrorMessage,
		t.CreatedAt, t.StartAt, t.FinishedAt, t.CreatedTs, t.StartTs, t.FinishedTs,
	)
	return err
}

func (s *Store) GetTaskLog(taskID string) (*TaskLog, error) {
	row := s.db.QueryRow(`SELECT task_id, COALESCE(linkid,''), COALESCE(session_id,''),
		COALESCE(path,''), COALESCE(interface_id,''), COALESCE(status,''),
		COALESCE(request_body,''), COALESCE(request_response,''), COALESCE(prompt,''),
		COALESCE(sdk_output,''), COALESCE(error_message,''),
		COALESCE(created_at,''), COALESCE(start_at,''), COALESCE(finished_at,''), COALESCE(created_ts,0), COALESCE(start_ts,0), COALESCE(finished_ts,0)
		FROM task_logs WHERE task_id = ?`, taskID)
	var t TaskLog
	err := row.Scan(&t.TaskID, &t.LinkID, &t.SessionID, &t.Path, &t.InterfaceID, &t.Status,
		&t.RequestBody, &t.RequestResponse, &t.Prompt, &t.SdkOutput,
		&t.ErrorMessage,
		&t.CreatedAt, &t.StartAt, &t.FinishedAt, &t.CreatedTs, &t.StartTs, &t.FinishedTs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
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
	row := s.db.QueryRow(`SELECT task_id, COALESCE(linkid,''), COALESCE(session_id,''),
		COALESCE(path,''), COALESCE(interface_id,''), COALESCE(status,''),
		COALESCE(request_body,''), COALESCE(request_response,''), COALESCE(prompt,''),
		COALESCE(sdk_output,''), COALESCE(error_message,''),
		COALESCE(created_at,''), COALESCE(start_at,''), COALESCE(finished_at,''), COALESCE(created_ts,0), COALESCE(start_ts,0), COALESCE(finished_ts,0)
		FROM task_logs WHERE `+where, args...)
	var t TaskLog
	err := row.Scan(&t.TaskID, &t.LinkID, &t.SessionID, &t.Path, &t.InterfaceID, &t.Status,
		&t.RequestBody, &t.RequestResponse, &t.Prompt, &t.SdkOutput,
		&t.ErrorMessage,
		&t.CreatedAt, &t.StartAt, &t.FinishedAt, &t.CreatedTs, &t.StartTs, &t.FinishedTs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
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
	var count int
	s.db.QueryRow("SELECT COUNT(*) FROM task_logs WHERE linkid = ? AND status IN ('pending', 'processing')", linkID).Scan(&count)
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

	dataQ := "SELECT task_id, COALESCE(linkid,''), COALESCE(session_id,''), COALESCE(path,''), COALESCE(interface_id,''), COALESCE(status,''), COALESCE(request_body,''), COALESCE(request_response,''), COALESCE(prompt,''), COALESCE(sdk_output,''), COALESCE(error_message,''), COALESCE(created_at,''), COALESCE(start_at,''), COALESCE(finished_at,''), COALESCE(created_ts,0), COALESCE(start_ts,0), COALESCE(finished_ts,0) FROM task_logs " + where + " ORDER BY created_at DESC LIMIT ? OFFSET ?"
	dataArgs := append(append([]interface{}{}, args...), limit, offset)
	rows, err := s.db.Query(dataQ, dataArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	tasks, err := scanTasks(rows)
	return tasks, total, err
}

// ListLatestTasks 返回最新 N 条任务（SDK Trace tab 默认列表用）。
func (s *Store) ListLatestTasks(limit int) ([]TaskLog, error) {
	if limit <= 0 {
		limit = 5
	}
	return s.queryTasks("ORDER BY created_at DESC LIMIT ?", limit)
}

func (s *Store) queryTasks(where string, args ...interface{}) ([]TaskLog, error) {
	rows, err := s.db.Query(`SELECT task_id, COALESCE(linkid,''), COALESCE(session_id,''),
		COALESCE(path,''), COALESCE(interface_id,''), COALESCE(status,''),
		COALESCE(request_body,''), COALESCE(request_response,''), COALESCE(prompt,''),
		COALESCE(sdk_output,''), COALESCE(error_message,''),
		COALESCE(created_at,''), COALESCE(start_at,''), COALESCE(finished_at,''), COALESCE(created_ts,0), COALESCE(start_ts,0), COALESCE(finished_ts,0)
		FROM task_logs `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTasks(rows)
}

func scanTasks(rows *sql.Rows) ([]TaskLog, error) {
	var out []TaskLog
	for rows.Next() {
		var t TaskLog
		if err := rows.Scan(&t.TaskID, &t.LinkID, &t.SessionID, &t.Path, &t.InterfaceID, &t.Status,
			&t.RequestBody, &t.RequestResponse, &t.Prompt, &t.SdkOutput,
			&t.ErrorMessage,
			&t.CreatedAt, &t.StartAt, &t.FinishedAt, &t.CreatedTs, &t.StartTs, &t.FinishedTs); err != nil {
			return nil, err
		}
		out = append(out, t)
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
	SessionID string `json:"session_id"`
	LinkID    string `json:"linkid"`
	Status    string `json:"status"`
	RunnerID  string `json:"runner_id"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	CreatedTs int64  `json:"created_ts"`
	UpdatedTs int64  `json:"updated_ts"`
}

func (s *Store) GetSessionByLinkid(linkID string) (*Session, error) {
	row := s.db.QueryRow(`SELECT session_id, linkid, status, COALESCE(runner_id,''),
		COALESCE(created_at,''), COALESCE(updated_at,''), COALESCE(created_ts,0), COALESCE(updated_ts,0)
		FROM sessions WHERE linkid = ? AND status = 'active'`, linkID)
	var sess Session
	err := row.Scan(&sess.SessionID, &sess.LinkID, &sess.Status, &sess.RunnerID, &sess.CreatedAt, &sess.UpdatedAt, &sess.CreatedTs, &sess.UpdatedTs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &sess, err
}

// UpsertSession 写入或更新 session。runnerID 为空时保留已有 runner_id（复用场景不变）。
func (s *Store) UpsertSession(sessionID, linkID string, runnerID ...string) error {
	now := time.Now().UnixMilli()
	ts := timeFmt(now)
	rid := ""
	if len(runnerID) > 0 {
		rid = runnerID[0]
	}
	// 以 linkid 为唯一键：同一 linkid 复用会话时，无论旧行是 active 还是 closed，
	// 都覆盖为当前新的 session_id，避免 UNIQUE(linkid) 冲突。
	// runner_id 仅在显式传入时覆盖（新建/换 runner）；复用场景由调用方控制。
	_, err := s.db.Exec(
		`INSERT INTO sessions (session_id, linkid, status, runner_id, created_at, updated_at, created_ts, updated_ts)
		 VALUES (?, ?, 'active', ?, ?, ?, ?, ?)
		 ON CONFLICT(linkid) DO UPDATE SET
		   session_id = excluded.session_id,
		   status = 'active',
		   runner_id = CASE WHEN excluded.runner_id != '' THEN excluded.runner_id ELSE sessions.runner_id END,
		   updated_at = excluded.updated_at,
		   updated_ts = excluded.updated_ts`,
		sessionID, linkID, rid, ts, ts, now, now,
	)
	return err
}

func (s *Store) ListAllSessions() ([]Session, error) {
	rows, err := s.db.Query(`SELECT session_id, linkid, status, COALESCE(runner_id,''),
		COALESCE(created_at,''), COALESCE(updated_at,''), COALESCE(created_ts,0), COALESCE(updated_ts,0)
		FROM sessions ORDER BY updated_ts DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var sess Session
		if err := rows.Scan(&sess.SessionID, &sess.LinkID, &sess.Status, &sess.RunnerID, &sess.CreatedAt, &sess.UpdatedAt, &sess.CreatedTs, &sess.UpdatedTs); err != nil {
			continue
		}
		out = append(out, sess)
	}
	return out, nil
}

func (s *Store) GetSession(sessionID string) (*Session, error) {
	row := s.db.QueryRow(`SELECT session_id, linkid, status, COALESCE(runner_id,''),
		COALESCE(created_at,''), COALESCE(updated_at,''), COALESCE(created_ts,0), COALESCE(updated_ts,0)
		FROM sessions WHERE session_id = ?`, sessionID)
	var sess Session
	err := row.Scan(&sess.SessionID, &sess.LinkID, &sess.Status, &sess.RunnerID, &sess.CreatedAt, &sess.UpdatedAt, &sess.CreatedTs, &sess.UpdatedTs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &sess, err
}

// TouchSession 有新任务命中该 session 时刷新「更新时间」（保持 status 为 active）
func (s *Store) TouchSession(sessionID string) bool {
	now := time.Now().UnixMilli()
	ts := timeFmt(now)
	result, err := s.db.Exec(
		"UPDATE sessions SET status = 'active', updated_at = ?, updated_ts = ? WHERE session_id = ?",
		ts, now, sessionID,
	)
	if err != nil {
		return false
	}
	n, _ := result.RowsAffected()
	return n > 0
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

// CancelByLinkid 取消某 linkid 下所有未完成任务
func (s *Store) CancelByLinkid(linkID string) int {
	now := time.Now().UnixMilli()
	ts := timeFmt(now)
	result, err := s.db.Exec(
		"UPDATE task_logs SET status = 'cancelled', finished_at = ?, finished_ts = ? WHERE linkid = ? AND status IN ('pending', 'processing')",
		ts, now, linkID,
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
// 才写入 session，导致部分失败任务无 session_id。这里按 linkid 分组，为每个缺少
// session_id 的 linkid 创建一条 session（session_id = "s-"+task_id），并把该 linkid
// 下所有任务的 session_id 回填。返回补齐的 linkid 数量。
func (s *Store) BackfillTaskSessions() int {
	rows, err := s.db.Query(`SELECT DISTINCT linkid FROM task_logs
		WHERE COALESCE(session_id,'') = '' AND COALESCE(linkid,'') != ''`)
	if err != nil {
		return 0
	}
	var linkIDs []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			linkIDs = append(linkIDs, id)
		}
	}
	rows.Close()

	backfilled := 0
	for _, linkID := range linkIDs {
		// 该 linkid 若已有 session 则直接复用其 session_id
		var existingSid string
		err := s.db.QueryRow("SELECT session_id FROM sessions WHERE linkid = ? LIMIT 1", linkID).Scan(&existingSid)
		sessionID := existingSid
		if err != nil || sessionID == "" {
			var taskID string
			if err := s.db.QueryRow("SELECT task_id FROM task_logs WHERE linkid = ? ORDER BY created_ts ASC LIMIT 1", linkID).Scan(&taskID); err != nil || taskID == "" {
				continue
			}
			sessionID = "s-" + taskID
			_ = s.UpsertSession(sessionID, linkID)
		}
		if _, err := s.db.Exec("UPDATE task_logs SET session_id = ? WHERE linkid = ? AND COALESCE(session_id,'') = ''", sessionID, linkID); err == nil {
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
	rows, err := s.db.Query(`SELECT session_id, linkid, status, COALESCE(runner_id,''),
		COALESCE(created_at,''), COALESCE(updated_at,''), COALESCE(created_ts,0), COALESCE(updated_ts,0)
		FROM sessions WHERE updated_ts < ?`, cutoffMs)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var sess Session
			if err := rows.Scan(&sess.SessionID, &sess.LinkID, &sess.Status, &sess.RunnerID, &sess.CreatedAt, &sess.UpdatedAt, &sess.CreatedTs, &sess.UpdatedTs); err != nil {
				continue
			}
			expiredSessions = append(expiredSessions, sess)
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
