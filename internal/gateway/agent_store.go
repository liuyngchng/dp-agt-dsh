package gateway

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"dp-agt-dsh/internal/engine"
)

// ═══════════════════════════════════════════════════════════════════════════
// Agent 数据共享路由（/api/store/*）— 供 Agent 在任务中通过 curl 读写的跨任务持久化 KV
//
// 控制面是唯一权威源。Agent 实际跑在 runner 上，通过对外的 curl 读写本接口；
// 鉴权走独立的 Bearer token（prompt_config 的 agent_store.api_token）。
//
// 接口：
//
//	POST   /api/store/set         body: { ns, key, value, value_type? }
//	GET    /api/store/get?ns=...&key=...
//	GET    /api/store/list?ns=...
//	DELETE /api/store/delete?ns=...&key=...
// ═══════════════════════════════════════════════════════════════════════════

// HandleAgentStore 是 /api/store 子树的路由入口。
func (h *AdminHandler) HandleAgentStore(w http.ResponseWriter, r *http.Request) {
	sub := strings.TrimPrefix(r.URL.Path, "/api/store")
	sub = strings.Trim(sub, "/")

	// 鉴权：Bearer token 必须匹配 prompt_config 的 agent_store.api_token。
	if !h.verifyStoreToken(r) {
		writeJSON(w, http.StatusUnauthorized, resp(1003, "Unauthorized", "", "", nil))
		return
	}

	switch {
	case sub == "set" && r.Method == http.MethodPost:
		h.handleAgentStoreSet(w, r)
	case sub == "get" && r.Method == http.MethodGet:
		h.handleAgentStoreGet(w, r)
	case sub == "list" && r.Method == http.MethodGet:
		h.handleAgentStoreList(w, r)
	case sub == "delete" && r.Method == http.MethodDelete:
		h.handleAgentStoreDelete(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (h *AdminHandler) verifyStoreToken(r *http.Request) bool {
	tokenPlain, ok := h.store.GetConfigPlain("agent_store.api_token")
	if !ok || tokenPlain == "" {
		return false
	}
	token := extractAPIToken(r)
	if token == "" {
		return false
	}
	providedHash := sha256.Sum256([]byte(token))
	expectedHash := sha256.Sum256([]byte(tokenPlain))
	return subtle.ConstantTimeCompare(providedHash[:], expectedHash[:]) == 1
}

// storeIdentifierRe 校验 ns / key 是合法标识符（防止路径穿越、SQL 注入）。
var storeIdentifierRe = regexp.MustCompile(`^[\w.\-/]+$`)

func validateStoreIdentifier(v string) string {
	if v == "" {
		return "参数不能为空"
	}
	if len(v) > 256 {
		return "参数超过 256 字符上限"
	}
	if !storeIdentifierRe.MatchString(v) {
		return "参数包含非法字符，仅允许字母、数字、下划线、点号、连字符、斜线"
	}
	return ""
}

// normalizeStoreValue 校验并规范化 value，返回 { value, valueType } 或错误信息字符串。
func normalizeStoreValue(rawValue json.RawMessage, rawType string) (value string, valueType engine.AgentStoreValueType, errMsg string) {
	trimmed := strings.TrimSpace(string(rawValue))
	if trimmed == "" {
		return "", "", "value 不能为空"
	}

	// 对象/数组 → 直接按 JSON 存（value_type=json）。
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		var v interface{}
		if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
			return "", "", "value 不是合法 JSON"
		}
		if len(trimmed) > 100*1024 {
			return "", "", "value 超过 100KB 上限"
		}
		return trimmed, engine.AgentStoreJSON, ""
	}

	// 字符串：去掉首尾引号（如果是 JSON 字符串）。
	var str string
	if err := json.Unmarshal([]byte(trimmed), &str); err != nil {
		// 不是 JSON 字符串：可能是裸字符串，直接按原样存 text。
		if len(trimmed) > 100*1024 {
			return "", "", "value 超过 100KB 上限"
		}
		if rawType == "json" {
			return "", "", "value_type=json 时 value 必须是合法 JSON"
		}
		return trimmed, engine.AgentStoreText, ""
	}
	if len(str) > 100*1024 {
		return "", "", "value 超过 100KB 上限"
	}
	if rawType == "json" {
		return str, engine.AgentStoreJSON, ""
	}
	return str, engine.AgentStoreText, ""
}

func (h *AdminHandler) handleAgentStoreSet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Ns        string          `json:"ns"`
		Key       string          `json:"key"`
		Value     json.RawMessage `json:"value"`
		ValueType string          `json:"value_type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, resp(1001, "无效的请求体", "", "", nil))
		return
	}
	if msg := validateStoreIdentifier(body.Ns); msg != "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "ns: "+msg, "", "", nil))
		return
	}
	if msg := validateStoreIdentifier(body.Key); msg != "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "key: "+msg, "", "", nil))
		return
	}
	value, valueType, errMsg := normalizeStoreValue(body.Value, body.ValueType)
	if errMsg != "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "value: "+errMsg, "", "", nil))
		return
	}

	entry, err := engine.AgentStoreSet(h.cfg.Sys.DataDir, body.Ns, body.Key, value, valueType)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, resp(5000, err.Error(), "", "", nil))
		return
	}
	slog.Info("agent_store_set", "ns", body.Ns, "key", body.Key, "value_type", valueType, "value_len", len(value))
	writeJSON(w, http.StatusOK, resp(0, "success", "", "", map[string]interface{}{
		"ns": entry.Ns, "key": entry.Key, "value_type": entry.ValueType, "updated_at": entry.UpdatedAt,
	}))
}

func (h *AdminHandler) handleAgentStoreGet(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	key := r.URL.Query().Get("key")
	if msg := validateStoreIdentifier(ns); msg != "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "ns: "+msg, "", "", nil))
		return
	}
	if msg := validateStoreIdentifier(key); msg != "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "key: "+msg, "", "", nil))
		return
	}
	entry, err := engine.AgentStoreGet(h.cfg.Sys.DataDir, ns, key)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, resp(5000, err.Error(), "", "", nil))
		return
	}
	if entry == nil {
		writeJSON(w, http.StatusNotFound, resp(1001, "数据不存在: "+ns+"/"+key, "", "", nil))
		return
	}
	writeJSON(w, http.StatusOK, resp(0, "success", "", "", map[string]interface{}{
		"ns": entry.Ns, "key": entry.Key, "value": entry.Value, "value_type": entry.ValueType, "updated_at": entry.UpdatedAt,
	}))
}

func (h *AdminHandler) handleAgentStoreList(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	if msg := validateStoreIdentifier(ns); msg != "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "ns: "+msg, "", "", nil))
		return
	}
	items, err := engine.AgentStoreList(h.cfg.Sys.DataDir, ns)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, resp(5000, err.Error(), "", "", nil))
		return
	}
	writeJSON(w, http.StatusOK, resp(0, "success", "", "", map[string]interface{}{
		"ns": ns, "items": items, "count": len(items),
	}))
}

func (h *AdminHandler) handleAgentStoreDelete(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	key := r.URL.Query().Get("key")
	if msg := validateStoreIdentifier(ns); msg != "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "ns: "+msg, "", "", nil))
		return
	}
	if msg := validateStoreIdentifier(key); msg != "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "key: "+msg, "", "", nil))
		return
	}
	ok, err := engine.AgentStoreDelete(h.cfg.Sys.DataDir, ns, key)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, resp(5000, err.Error(), "", "", nil))
		return
	}
	slog.Info("agent_store_delete", "ns", ns, "key", key, "deleted", ok)
	writeJSON(w, http.StatusOK, resp(0, "success", "", "", map[string]interface{}{"deleted": ok}))
}

// ── 管理后台浏览 ──

func (h *AdminHandler) HandleAgentStoreOverview(w http.ResponseWriter, r *http.Request) {
	overview, err := engine.AgentStoreOverview(h.cfg.Sys.DataDir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, resp(5000, err.Error(), "", "", nil))
		return
	}
	writeJSON(w, http.StatusOK, resp(0, "success", "", "", map[string]interface{}{
		"overview":       overview,
		"retention_days": h.cfg.Sys.AgentStoreRetentionDays,
	}))
}

func (h *AdminHandler) HandleAgentStoreHelp(w http.ResponseWriter, r *http.Request) {
	content, err := os.ReadFile(filepath.Join("web", "agent-store-help.md"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, resp(1001, "使用说明文件不存在", "", "", nil))
		return
	}
	writeJSON(w, http.StatusOK, resp(0, "success", "", "", map[string]interface{}{"content": string(content)}))
}

func (h *AdminHandler) HandleAgentStorePreview(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	page := atoiDefault(r.URL.Query().Get("page"), 1)
	pageSize := atoiDefault(r.URL.Query().Get("page_size"), 10)
	data, err := engine.AgentStorePreview(h.cfg.Sys.DataDir, ns, page, pageSize)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, resp(1001, "无法预览数据共享库: "+err.Error(), "", "", nil))
		return
	}
	writeJSON(w, http.StatusOK, resp(0, "success", "", "", data))
}

func (h *AdminHandler) HandleAgentStoreEntryDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Ns  string `json:"ns"`
		Key string `json:"key"`
	}
	if err := readJSON(r, &body); err != nil || body.Ns == "" || body.Key == "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "缺少 ns 或 key", "", "", nil))
		return
	}
	ok, err := engine.AgentStoreDelete(h.cfg.Sys.DataDir, body.Ns, body.Key)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, resp(5000, err.Error(), "", "", nil))
		return
	}
	username, _ := currentUser(r)
	slog.Info("agent_store_entry_deleted", "by", username, "from_ip", clientIP(r), "ns", body.Ns, "key", body.Key, "deleted", ok)
	writeJSON(w, http.StatusOK, resp(0, "success", "", "", map[string]interface{}{"deleted": ok}))
}
