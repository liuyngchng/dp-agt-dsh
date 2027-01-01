package engine

import (
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func nowTs() int64 {
	return time.Now().UnixMilli()
}

func timeFmt(ms int64) string {
	return time.UnixMilli(ms).Format("2006-01-02 15:04:05")
}

// ═══════════════════════════════════════════════════════════════════════════
// Agent 数据共享（data/agent-store.db）— 独立 SQLite 文件
//
// 与 app.db 解耦：Agent 跨任务读写的数据（高变动、可能含敏感内容、滚动过期）
// 不应污染核心业务库。控制面是唯一权威源，Agent 在 runner 中通过 curl 读写
// /api/store。
//
// 表结构：ns | key | value | value_type | updated_at | updated_ts
// 清理策略：每次写入时顺带清理 updated_ts 超过 retention_days 天的记录。
// ═══════════════════════════════════════════════════════════════════════════

type AgentStoreValueType string

const (
	AgentStoreText AgentStoreValueType = "text"
	AgentStoreJSON AgentStoreValueType = "json"
)

type AgentStoreEntry struct {
	Ns        string `json:"ns"`
	Key       string `json:"key"`
	Value     string `json:"value"`
	ValueType string `json:"value_type"`
	UpdatedAt string `json:"updated_at"`
	UpdatedTs int64  `json:"updated_ts"`
}

var (
	agentStoreMu   sync.Mutex
	agentStoreDB   *sql.DB
	agentStoreFile string
	retentionDays  = 7
)

// InitAgentStore 设置 agent-store.db 路径与滚动过期天数（需在首次读写前调用）。
func InitAgentStore(dataDir string, days int) {
	agentStoreMu.Lock()
	defer agentStoreMu.Unlock()
	agentStoreFile = filepath.Join(dataDir, "agent-store.db")
	if days > 0 {
		retentionDays = days
	}
	// 目录可能在首次写入时才存在，这里不强制 mkdir；getAgentStoreDB 会兜底。
}

func agentStoreDBPath(dataDir string) string {
	agentStoreMu.Lock()
	f := agentStoreFile
	agentStoreMu.Unlock()
	if f != "" {
		return f
	}
	return filepath.Join(dataDir, "agent-store.db")
}

// getAgentStoreDB 打开（lazy 单例）agent-store.db。maxOpenConns=1 与 app.db 一致，
// 避免 SQLite 写锁竞争。
func getAgentStoreDB(dataDir string) (*sql.DB, error) {
	agentStoreMu.Lock()
	defer agentStoreMu.Unlock()
	if agentStoreDB != nil {
		return agentStoreDB, nil
	}
	file := agentStoreFile
	if file == "" {
		file = filepath.Join(dataDir, "agent-store.db")
		agentStoreFile = file
	}
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", file+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS agent_store (
			ns         TEXT NOT NULL,
			key        TEXT NOT NULL,
			value      TEXT NOT NULL,
			value_type TEXT NOT NULL DEFAULT 'text',
			updated_at TEXT,
			updated_ts INTEGER,
			PRIMARY KEY (ns, key)
		);
		CREATE INDEX IF NOT EXISTS idx_agent_store_updated_ts ON agent_store(updated_ts);
	`); err != nil {
		db.Close()
		return nil, err
	}
	agentStoreDB = db
	return db, nil
}

// CloseAgentStore 关闭连接（进程退出时调用）。
func CloseAgentStore() {
	agentStoreMu.Lock()
	defer agentStoreMu.Unlock()
	if agentStoreDB != nil {
		_ = agentStoreDB.Close()
		agentStoreDB = nil
	}
}

// pruneAgentStore 删除超过 retention_days 天的记录（每次写入时顺带执行）。
func pruneAgentStore(db *sql.DB) {
	if retentionDays <= 0 {
		return
	}
	cutoff := nowTs() - int64(retentionDays*24*3600*1000)
	res, err := db.Exec(`DELETE FROM agent_store WHERE updated_ts < ?`, cutoff)
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		_ = n
	}
}

// AgentStoreSet 写入/更新一条共享数据。
func AgentStoreSet(dataDir, ns, key, value string, valueType AgentStoreValueType) (AgentStoreEntry, error) {
	db, err := getAgentStoreDB(dataDir)
	if err != nil {
		return AgentStoreEntry{}, err
	}
	now := nowTs()
	at := timeFmt(now)
	vt := string(valueType)
	if vt == "" {
		vt = string(AgentStoreText)
	}
	if _, err := db.Exec(
		`INSERT INTO agent_store (ns, key, value, value_type, updated_at, updated_ts)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(ns, key) DO UPDATE SET
		   value = excluded.value,
		   value_type = excluded.value_type,
		   updated_at = excluded.updated_at,
		   updated_ts = excluded.updated_ts`,
		ns, key, value, vt, at, now,
	); err != nil {
		return AgentStoreEntry{}, err
	}
	go func() { pruneAgentStore(db) }()
	return AgentStoreEntry{Ns: ns, Key: key, Value: value, ValueType: vt, UpdatedAt: at, UpdatedTs: now}, nil
}

// AgentStoreGet 读取一条共享数据（不存在返回 nil）。
func AgentStoreGet(dataDir, ns, key string) (*AgentStoreEntry, error) {
	db, err := getAgentStoreDB(dataDir)
	if err != nil {
		return nil, err
	}
	var e AgentStoreEntry
	err = db.QueryRow(
		`SELECT ns, key, value, value_type, COALESCE(updated_at,''), COALESCE(updated_ts,0)
		 FROM agent_store WHERE ns = ? AND key = ?`, ns, key,
	).Scan(&e.Ns, &e.Key, &e.Value, &e.ValueType, &e.UpdatedAt, &e.UpdatedTs)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// AgentStoreDelete 删除一条共享数据，返回是否真的删除。
func AgentStoreDelete(dataDir, ns, key string) (bool, error) {
	db, err := getAgentStoreDB(dataDir)
	if err != nil {
		return false, err
	}
	res, err := db.Exec(`DELETE FROM agent_store WHERE ns = ? AND key = ?`, ns, key)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// AgentStoreList 列出某命名空间下所有 key（不含 value，避免误泄）。
func AgentStoreList(dataDir, ns string) ([]AgentStoreEntry, error) {
	db, err := getAgentStoreDB(dataDir)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(
		`SELECT ns, key, '', value_type, COALESCE(updated_at,''), COALESCE(updated_ts,0)
		 FROM agent_store WHERE ns = ? ORDER BY key`, ns)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentStoreEntry
	for rows.Next() {
		var e AgentStoreEntry
		if err := rows.Scan(&e.Ns, &e.Key, &e.Value, &e.ValueType, &e.UpdatedAt, &e.UpdatedTs); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// AgentStoreListNs 列出所有命名空间（去重）。
func AgentStoreListNs(dataDir string) ([]string, error) {
	db, err := getAgentStoreDB(dataDir)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT DISTINCT ns FROM agent_store ORDER BY ns`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var ns string
		if err := rows.Scan(&ns); err != nil {
			return nil, err
		}
		out = append(out, ns)
	}
	return out, nil
}

// AgentStoreOverview 返回每个 ns 的 key 数与总大小（供页面概览）。
type AgentStoreNsOverview struct {
	Ns        string `json:"ns"`
	KeyCount  int    `json:"keyCount"`
	TotalSize int64  `json:"totalSize"`
}

func AgentStoreOverview(dataDir string) ([]AgentStoreNsOverview, error) {
	db, err := getAgentStoreDB(dataDir)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT ns, COUNT(*) AS kc, SUM(LENGTH(value)) AS sz FROM agent_store GROUP BY ns ORDER BY ns`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentStoreNsOverview
	for rows.Next() {
		var o AgentStoreNsOverview
		if err := rows.Scan(&o.Ns, &o.KeyCount, &o.TotalSize); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

// AgentStorePreview 分页预览（ns 为空则全部）。
type AgentStorePreviewPage struct {
	Columns  []AgentStoreColumn `json:"columns"`
	Rows     []AgentStoreEntry  `json:"rows"`
	Total    int                `json:"total"`
	Page     int                `json:"page"`
	PageSize int                `json:"pageSize"`
}

type AgentStoreColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

func AgentStorePreview(dataDir, ns string, page, pageSize int) (AgentStorePreviewPage, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 10
	}
	if pageSize > 100 {
		pageSize = 100
	}
	db, err := getAgentStoreDB(dataDir)
	if err != nil {
		return AgentStorePreviewPage{}, err
	}

	var total int
	if ns != "" {
		err = db.QueryRow(`SELECT COUNT(*) FROM agent_store WHERE ns = ?`, ns).Scan(&total)
	} else {
		err = db.QueryRow(`SELECT COUNT(*) FROM agent_store`).Scan(&total)
	}
	if err != nil {
		return AgentStorePreviewPage{}, err
	}

	offset := (page - 1) * pageSize
	var rows *sql.Rows
	if ns != "" {
		rows, err = db.Query(
			`SELECT ns, key, value, value_type, COALESCE(updated_at,''), COALESCE(updated_ts,0)
			 FROM agent_store WHERE ns = ? ORDER BY key LIMIT ? OFFSET ?`, ns, pageSize, offset)
	} else {
		rows, err = db.Query(
			`SELECT ns, key, value, value_type, COALESCE(updated_at,''), COALESCE(updated_ts,0)
			 FROM agent_store ORDER BY ns, key LIMIT ? OFFSET ?`, pageSize, offset)
	}
	if err != nil {
		return AgentStorePreviewPage{}, err
	}
	defer rows.Close()

	out := make([]AgentStoreEntry, 0, pageSize)
	for rows.Next() {
		var e AgentStoreEntry
		if err := rows.Scan(&e.Ns, &e.Key, &e.Value, &e.ValueType, &e.UpdatedAt, &e.UpdatedTs); err != nil {
			return AgentStorePreviewPage{}, err
		}
		out = append(out, e)
	}

	return AgentStorePreviewPage{
		Columns: []AgentStoreColumn{
			{Name: "ns", Type: "TEXT"},
			{Name: "key", Type: "TEXT"},
			{Name: "value", Type: "TEXT"},
			{Name: "value_type", Type: "TEXT"},
			{Name: "updated_at", Type: "TEXT"},
		},
		Rows:     out,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	}, nil
}

// AgentStorePrune 定时清理过期数据，返回删除行数。
func AgentStorePrune(dataDir string) int {
	db, err := getAgentStoreDB(dataDir)
	if err != nil {
		return 0
	}
	if retentionDays <= 0 {
		return 0
	}
	cutoff := nowTs() - int64(retentionDays*24*3600*1000)
	res, err := db.Exec(`DELETE FROM agent_store WHERE updated_ts < ?`, cutoff)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return int(n)
}

