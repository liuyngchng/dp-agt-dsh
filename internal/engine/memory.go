package engine

import (
	"database/sql"
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

// MemoryItem 记忆库文件条目
type MemoryItem struct {
	Filename    string `json:"filename"`    // 文件名，如 xxx.md / historical_opinions.db
	Title       string `json:"title"`       // .md：从文件第一行 # 提取；.db：用文件名
	Description string `json:"description"` // .md：标题后第一个非空段落；.db：标注文件类型
	Size        int64  `json:"size"`        // 文件字节数
	UpdatedAt   string `json:"updated_at"`  // 文件修改时间（ISO 字符串）
	Kind        string `json:"kind"`        // md | db
}

// MemoryDir 返回记忆库目录
func MemoryDir(dataDir string) string {
	return filepath.Join(dataDir, "memory")
}

// EnsureMemoryDir 确保记忆库目录存在
func EnsureMemoryDir(dataDir string) string {
	dir := MemoryDir(dataDir)
	_ = os.MkdirAll(dir, 0755)
	return dir
}

// parseMemory 解析单个 .md 文件的标题与说明；.db 文件用文件名作标题、标注文件类型。
func parseMemory(filePath, filename string) MemoryItem {
	ext := strings.ToLower(filepath.Ext(filename))
	var size int64
	var updatedAt string
	if st, err := os.Stat(filePath); err == nil {
		size = st.Size()
		updatedAt = st.ModTime().UTC().Format("2006-01-02T15:04:05.000Z")
	}

	if ext == ".db" {
		return MemoryItem{
			Filename:    filename,
			Title:       strings.TrimSuffix(filename, filepath.Ext(filename)),
			Description: "SQLite 数据库文件",
			Size:        size,
			UpdatedAt:   updatedAt,
			Kind:        "db",
		}
	}

	title := strings.TrimSuffix(filename, ".md")
	description := ""
	data, err := os.ReadFile(filePath)
	if err != nil {
		return MemoryItem{Filename: filename, Title: title, Description: description, Size: size, UpdatedAt: updatedAt, Kind: "md"}
	}
	lines := strings.Split(string(data), "\n")
	reTitle := regexp.MustCompile(`^#\s+(.+)`)
	for _, line := range lines {
		if m := reTitle.FindStringSubmatch(line); m != nil {
			title = strings.TrimSpace(m[1])
			break
		}
	}
	// 说明：标题行之后第一个非空、非纯标题段落
	afterTitle := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if afterTitle && trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			description = strings.NewReplacer(">", "", "-", "", "*", "", "|", "", "#", "", "`", "").Replace(trimmed)
			description = strings.TrimSpace(description)
			break
		}
		if strings.HasPrefix(trimmed, "#") {
			afterTitle = true
		}
	}
	return MemoryItem{Filename: filename, Title: title, Description: description, Size: size, UpdatedAt: updatedAt, Kind: "md"}
}

// ListMemories 列出所有记忆文件（.md + .db）
func ListMemories(dataDir string) []MemoryItem {
	dir := MemoryDir(dataDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var items []MemoryItem
	for _, entry := range entries {
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if entry.IsDir() || (ext != ".md" && ext != ".db") {
			continue
		}
		full := filepath.Join(dir, entry.Name())
		if st, err := os.Stat(full); err != nil || !st.Mode().IsRegular() {
			continue
		}
		items = append(items, parseMemory(full, entry.Name()))
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Filename < items[j].Filename })
	return items
}

// GetMemory 读取单个记忆文件内容。.md 返回 utf8 文本；.db 返回 base64 字符串。
func GetMemory(dataDir, filename string) (string, bool) {
	safe := sanitizeMemoryFilename(filename)
	if safe == "" {
		return "", false
	}
	full := filepath.Join(MemoryDir(dataDir), safe)
	data, err := os.ReadFile(full)
	if err != nil {
		return "", false
	}
	if strings.EqualFold(filepath.Ext(safe), ".db") {
		return base64.StdEncoding.EncodeToString(data), true
	}
	return string(data), true
}

// SaveMemory 写入记忆文件（同名覆盖），返回安全文件名。.md 按 utf8 文本写；.db 按 base64 解码后写二进制。
func SaveMemory(dataDir, filename, content string) (string, error) {
	EnsureMemoryDir(dataDir)
	safe := sanitizeMemoryFilename(filename)
	if safe == "" {
		return "", os.ErrInvalid
	}
	full := filepath.Join(MemoryDir(dataDir), safe)
	if strings.EqualFold(filepath.Ext(safe), ".db") {
		bin, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return "", os.ErrInvalid
		}
		if err := os.WriteFile(full, bin, 0644); err != nil {
			return "", err
		}
		return safe, nil
	}
	if err := os.WriteFile(full, []byte(content), 0644); err != nil {
		return "", err
	}
	return safe, nil
}

// DeleteMemory 删除记忆文件
func DeleteMemory(dataDir, filename string) bool {
	safe := sanitizeMemoryFilename(filename)
	if safe == "" {
		return false
	}
	full := filepath.Join(MemoryDir(dataDir), safe)
	if err := os.Remove(full); err != nil {
		return false
	}
	return true
}

// ReadAllMemories 读取全部记忆文件内容（用于控制面 → runner 全量同步），返回 文件名 → 内容。
// .md 用 utf8 文本；.db 用 base64 编码。
func ReadAllMemories(dataDir string) map[string]string {
	out := make(map[string]string)
	dir := MemoryDir(dataDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, entry := range entries {
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if entry.IsDir() || (ext != ".md" && ext != ".db") {
			continue
		}
		full := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		if ext == ".db" {
			out[entry.Name()] = base64.StdEncoding.EncodeToString(data)
		} else {
			out[entry.Name()] = string(data)
		}
	}
	return out
}

// sanitizeMemoryFilename 仅保留 basename，拒绝路径穿越，且必须以 .md 或 .db 结尾。
func sanitizeMemoryFilename(filename string) string {
	base := filepath.Base(strings.ReplaceAll(filename, "\\", "/"))
	if base == "." || base == ".." {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(base))
	if ext != ".md" && ext != ".db" {
		return ""
	}
	return base
}

// ── DB 只读预览 ──

type MemoryDbTableInfo struct {
	Name     string                   `json:"name"`
	Columns  []MemoryDbColumn         `json:"columns"`
	RowCount int                      `json:"rowCount"`
}

type MemoryDbColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type MemoryDbPreviewPage struct {
	Tables       []MemoryDbTableInfo      `json:"tables"`
	CurrentTable string                   `json:"currentTable"`
	Columns      []MemoryDbColumn         `json:"columns"`
	Rows         []map[string]interface{} `json:"rows"`
	Total        int                      `json:"total"`
	Page         int                      `json:"page"`
	PageSize     int                      `json:"pageSize"`
}

// PreviewMemoryDb 以只读模式打开记忆库 .db 文件，返回表清单 + 当前表的分页数据。
// 每次请求独立打开/关闭；tableName 必须命中实际表名白名单，防止 SQL 注入。
func PreviewMemoryDb(dataDir, filename, tableName string, page, pageSize int) (*MemoryDbPreviewPage, error) {
	safe := sanitizeMemoryFilename(filename)
	if safe == "" || !strings.EqualFold(filepath.Ext(safe), ".db") {
		return nil, os.ErrInvalid
	}
	full := filepath.Join(MemoryDir(dataDir), safe)
	if _, err := os.Stat(full); err != nil {
		return nil, os.ErrNotExist
	}

	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 10
	}
	if pageSize > 100 {
		pageSize = 100
	}

	db, err := sql.Open("sqlite3", full+"?mode=ro")
	if err != nil {
		return nil, err
	}
	defer db.Close()

	// 1. 获取所有用户表（白名单）
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var tables []MemoryDbTableInfo
	var tableNames []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			continue
		}
		tableNames = append(tableNames, name)
	}
	rows.Close()

	for _, name := range tableNames {
		ti := MemoryDbTableInfo{Name: name}
		colRows, err := db.Query(`PRAGMA table_info(` + quoteIdent(name) + `)`)
		if err != nil {
			continue
		}
		for colRows.Next() {
			var cid int
			var cname, ctype string
			var notnull, pk int
			var dflt interface{}
			if err := colRows.Scan(&cid, &cname, &ctype, &notnull, &dflt, &pk); err != nil {
				continue
			}
			ti.Columns = append(ti.Columns, MemoryDbColumn{Name: cname, Type: ctype})
		}
		colRows.Close()
		_ = db.QueryRow(`SELECT COUNT(*) FROM ` + quoteIdent(name)).Scan(&ti.RowCount)
		tables = append(tables, ti)
	}

	// 2. 当前表：必须命中白名单，否则默认第一个表
	effectiveTable := tableName
	if !contains(tableNames, effectiveTable) {
		if len(tables) > 0 {
			effectiveTable = tables[0].Name
		} else {
			effectiveTable = ""
		}
	}

	page2 := MemoryDbPreviewPage{Tables: tables, CurrentTable: effectiveTable, Page: page, PageSize: pageSize}
	if effectiveTable == "" {
		page2.Rows = []map[string]interface{}{}
		return &page2, nil
	}

	// 3. 当前表列信息
	colRows, err := db.Query(`PRAGMA table_info(` + quoteIdent(effectiveTable) + `)`)
	if err != nil {
		return nil, err
	}
	var columns []MemoryDbColumn
	var colNames []string
	for colRows.Next() {
		var cid int
		var cname, ctype string
		var notnull, pk int
		var dflt interface{}
		if err := colRows.Scan(&cid, &cname, &ctype, &notnull, &dflt, &pk); err != nil {
			continue
		}
		columns = append(columns, MemoryDbColumn{Name: cname, Type: ctype})
		colNames = append(colNames, cname)
	}
	colRows.Close()

	var total int
	_ = db.QueryRow(`SELECT COUNT(*) FROM ` + quoteIdent(effectiveTable)).Scan(&total)
	page2.Columns = columns
	page2.Total = total

	// 4. 分页取数据
	offset := (page - 1) * pageSize
	selectCols := make([]string, 0, len(colNames))
	for _, c := range colNames {
		selectCols = append(selectCols, quoteIdent(c))
	}
	query := `SELECT ` + strings.Join(selectCols, ", ") + ` FROM ` + quoteIdent(effectiveTable) + ` LIMIT ? OFFSET ?`
	dataRows, err := db.Query(query, pageSize, offset)
	if err != nil {
		return nil, err
	}
	defer dataRows.Close()

	outRows := make([]map[string]interface{}, 0, pageSize)
	for dataRows.Next() {
		vals := make([]interface{}, len(colNames))
		ptrs := make([]interface{}, len(colNames))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := dataRows.Scan(ptrs...); err != nil {
			continue
		}
		m := make(map[string]interface{}, len(colNames))
		for i, c := range colNames {
			m[c] = vals[i]
		}
		outRows = append(outRows, m)
	}
	page2.Rows = outRows
	return &page2, nil
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
