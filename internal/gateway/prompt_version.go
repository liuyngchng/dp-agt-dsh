package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"log/slog"

	"dp-agt-dsh/internal/engine"
	"dp-agt-dsh/internal/store"
)

// promptsBaseDir 返回提示词根目录（cwd 相对 prompts/，与 engine 扫描一致）。
func promptsBaseDir() string {
	if st, err := os.Stat("prompts"); err == nil && st.IsDir() {
		return "prompts"
	}
	return "prompts"
}

// resolveEditablePromptFile 校验 file 参数并返回绝对路径。
// 仅允许访问路径下的 .md（排除 claude-md.md 与 sections/、_ 前缀）。
func resolveEditablePromptFile(file string) (string, bool) {
	if file == "" || strings.HasSuffix(file, "/") {
		return "", false
	}
	clean := filepath.Clean(file)
	if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return "", false
	}
	parts := strings.Split(clean, string(filepath.Separator))
	for _, p := range parts {
		if p == "sections" || strings.HasPrefix(p, "_") {
			return "", false
		}
	}
	if !strings.HasSuffix(clean, ".md") {
		return "", false
	}
	base := strings.TrimSuffix(filepath.Base(clean), ".md")
	if base == "claude-md" {
		return "", false
	}
	return filepath.Join(promptsBaseDir(), clean), true
}

// HandlePromptFile 在线读取单个 .md 文件内容 + 哈希。
func (h *AdminHandler) HandlePromptFile(w http.ResponseWriter, r *http.Request) {
	file := r.URL.Query().Get("file")
	fullPath, ok := resolveEditablePromptFile(file)
	if !ok {
		writeJSON(w, http.StatusNotFound, resp(1001, "文件不存在或不可编辑", "", "", nil))
		return
	}
	data, err := os.ReadFile(fullPath)
	if err != nil {
		writeJSON(w, http.StatusNotFound, resp(1001, "文件不存在或不可编辑", "", "", nil))
		return
	}
	content := string(data)
	writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "data": map[string]interface{}{
		"file":    file,
		"content": content,
		"hash":    contentHash(content),
	}})
}

// HandlePromptFileSave 在线保存单个 .md（新建或更新；乐观锁 base_hash，force 强制覆盖）。
func (h *AdminHandler) HandlePromptFileSave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		File     string `json:"file"`
		Content  string `json:"content"`
		BaseHash string `json:"base_hash"`
		Force    bool   `json:"force"`
	}
	if err := readJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, resp(1001, "无效的请求体", "", "", nil))
		return
	}
	fullPath, ok := resolveEditablePromptFile(body.File)
	if !ok {
		writeJSON(w, http.StatusBadRequest, resp(1001, "仅支持编辑访问路径下的 .md 文件", "", "", nil))
		return
	}
	if body.Content == "" && !strings.HasSuffix(body.File, ".md") {
		writeJSON(w, http.StatusBadRequest, resp(1001, "缺少 content", "", "", nil))
		return
	}

	current, err := os.ReadFile(fullPath)
	isNew := os.IsNotExist(err)
	currentStr := ""
	if err != nil && !isNew {
		writeJSON(w, http.StatusInternalServerError, resp(5000, "读取文件失败: "+err.Error(), "", "", nil))
		return
	}
	if !isNew {
		currentStr = string(current)
	}

	// 已存在文件：必须带 base_hash（编辑流程）才能更新，避免「新建」静默覆盖
	if !isNew && !body.Force && body.BaseHash == "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "文件已存在: "+body.File, "", "", nil))
		return
	}
	if !isNew && !body.Force && body.BaseHash != "" {
		currentHash := contentHash(currentStr)
		if body.BaseHash != currentHash {
			writeJSON(w, http.StatusConflict, resp(1001, "文件已被他人修改，保存失败", "", "", map[string]interface{}{
				"file": body.File, "content": currentStr, "hash": currentHash,
			}))
			return
		}
	}

	// 新建文件：确保父目录存在
	if isNew {
		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			slog.Error("prompt_file_mkdir_failed", "file", body.File, "err", err)
			writeJSON(w, http.StatusInternalServerError, resp(1001, "无法创建目录，请检查服务端权限", "", "", nil))
			return
		}
	}

	if err := os.WriteFile(fullPath, []byte(body.Content), 0644); err != nil {
		slog.Error("prompt_file_write_failed", "file", body.File, "err", err)
		writeJSON(w, http.StatusInternalServerError, resp(1001, "写入失败，请检查服务端目录权限", "", "", nil))
		return
	}

	// 刷新缓存 + 同步 DB 标题
	engine.InitPrompts(h.cfg.Sys.DataDir)
	h.syncInterfacesFromPrompts()

	username := ""
	if u, _ := currentUser(r); u != "" {
		username = u
	}
	ip := clientIP(r)
	// 更新：记录改动前/改动后快照（去重自动跳过一致版本）；新建只记录「改动后」。
	if !isNew {
		_, _ = h.store.AddPromptVersion(store.PromptVersion{File: body.File, Content: currentStr, ContentHash: contentHash(currentStr), Source: "edit", By: username, FromIP: ip}, false)
	}
	_, _ = h.store.AddPromptVersion(store.PromptVersion{File: body.File, Content: body.Content, ContentHash: contentHash(body.Content), Source: "edit", By: username, FromIP: ip}, false)

	msg := "保存成功"
	if isNew {
		msg = "创建成功，下一个新任务生效"
	}
	slog.Info("prompt_file_saved", "file", body.File, "by", username, "from_ip", ip, "is_new", isNew, "force", body.Force)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"code": 0, "message": msg,
		"data": map[string]interface{}{"file": body.File, "hash": contentHash(body.Content)},
	})
}

// syncInterfacesFromPrompts 重新扫描并同步 DB。
func (h *AdminHandler) syncInterfacesFromPrompts() {
	promptFiles, _ := engine.ScanPromptsDir(h.cfg.Sys.DataDir)
	for _, pf := range promptFiles {
		_ = h.store.UpsertInterface(pf.Path+"-id", pf.Name, pf.Path, "", pf.MtimeMs)
	}
}

func contentHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// HandlePromptVersionList 历史版本列表（不含 content）。
func (h *AdminHandler) HandlePromptVersionList(w http.ResponseWriter, r *http.Request) {
	file := r.URL.Query().Get("file")
	if file == "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "缺少 file 参数", "", "", nil))
		return
	}
	if _, ok := resolveEditablePromptFile(file); !ok {
		writeJSON(w, http.StatusBadRequest, resp(1001, "仅支持查询访问路径下的 .md 文件", "", "", nil))
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "data": map[string]interface{}{
		"versions": h.store.ListPromptVersionsMeta(file),
	}})
}

// HandlePromptVersionDetail 单个版本详情（含 content）。
func (h *AdminHandler) HandlePromptVersionDetail(w http.ResponseWriter, r *http.Request) {
	idStr := strings.TrimPrefix(r.URL.Path, "/admin/prompt-version/")
	var id int64
	if _, err := fmt.Sscanf(idStr, "%d", &id); err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, resp(1001, "无效的版本 ID", "", "", nil))
		return
	}
	v := h.store.GetPromptVersion(id)
	if v == nil {
		writeJSON(w, http.StatusNotFound, resp(1001, "版本不存在", "", "", nil))
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "data": map[string]interface{}{"version": v}})
}

// HandlePromptVersionBatches 上传批次列表。
func (h *AdminHandler) HandlePromptVersionBatches(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{"code": 0, "data": map[string]interface{}{
		"batches": h.store.ListPromptVersionBatches(),
	}})
}

// HandlePromptVersionRollback 回滚单个文件到指定版本。
func (h *AdminHandler) HandlePromptVersionRollback(w http.ResponseWriter, r *http.Request) {
	var body struct {
		File      string `json:"file"`
		VersionID int64  `json:"version_id"`
	}
	if err := readJSON(r, &body); err != nil || body.File == "" || body.VersionID <= 0 {
		writeJSON(w, http.StatusBadRequest, resp(1001, "缺少 file / version_id", "", "", nil))
		return
	}
	fullPath, ok := resolveEditablePromptFile(body.File)
	if !ok {
		writeJSON(w, http.StatusBadRequest, resp(1001, "仅支持回滚访问路径下的 .md 文件", "", "", nil))
		return
	}
	target := h.store.GetPromptVersion(body.VersionID)
	if target == nil || target.File != body.File {
		writeJSON(w, http.StatusNotFound, resp(1001, "版本不存在或与文件不匹配", "", "", nil))
		return
	}
	if err := os.WriteFile(fullPath, []byte(target.Content), 0644); err != nil {
		writeJSON(w, http.StatusInternalServerError, resp(1001, "回滚写入失败，请检查服务端目录权限", "", "", nil))
		return
	}
	username := ""
	if u, _ := currentUser(r); u != "" {
		username = u
	}
	ip := clientIP(r)
	h.afterPromptWrite([]string{body.File}, "rollback", username, ip)
	slog.Info("prompt_version_rollback", "file", body.File, "version_id", body.VersionID, "to_hash", target.ContentHash, "by", username, "from_ip", ip)
	writeJSON(w, http.StatusOK, resp(0, "回滚成功", "", "", map[string]interface{}{"file": body.File, "version_id": body.VersionID}))
}

// HandlePromptVersionRollbackBatch 回滚整个上传批次。
func (h *AdminHandler) HandlePromptVersionRollbackBatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BatchID string `json:"batch_id"`
	}
	if err := readJSON(r, &body); err != nil || body.BatchID == "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "缺少 batch_id", "", "", nil))
		return
	}
	versions := h.store.ListPromptVersionsForBatch(body.BatchID)
	if len(versions) == 0 {
		writeJSON(w, http.StatusNotFound, resp(1001, "批次不存在或已过期", "", "", nil))
		return
	}
	beforeByFile := make(map[string]string)
	for _, v := range versions {
		if v.Stage == "before" {
			beforeByFile[v.File] = v.Content
		}
	}
	if len(beforeByFile) == 0 {
		writeJSON(w, http.StatusBadRequest, resp(1001, "该批次无 before 快照，无法回滚", "", "", nil))
		return
	}
	var changedFiles []string
	for file, content := range beforeByFile {
		if fullPath, ok := resolveEditablePromptFile(file); ok {
			if err := os.WriteFile(fullPath, []byte(content), 0644); err == nil {
				changedFiles = append(changedFiles, file)
			}
		}
	}
	// 该批次 after 存在但 before 不存在 = 本次新增，回滚时删除
	for _, v := range versions {
		if v.Stage == "after" {
			if _, exists := beforeByFile[v.File]; !exists {
				if fullPath, ok := resolveEditablePromptFile(v.File); ok {
					_ = os.Remove(fullPath)
				}
			}
		}
	}
	username := ""
	if u, _ := currentUser(r); u != "" {
		username = u
	}
	ip := clientIP(r)
	h.afterPromptWrite(changedFiles, "rollback", username, ip)
	slog.Info("prompt_version_batch_rollback", "batch_id", body.BatchID, "files", changedFiles, "by", username, "from_ip", ip)
	writeJSON(w, http.StatusOK, resp(0, "批次回滚成功", "", "", map[string]interface{}{"batch_id": body.BatchID, "files": changedFiles}))
}

// afterPromptWrite 回滚/上传后刷新缓存 + DB，并记录 after 快照。
func (h *AdminHandler) afterPromptWrite(changedFiles []string, source, by, ip string) {
	engine.InitPrompts(h.cfg.Sys.DataDir)
	h.syncInterfacesFromPrompts()
	for _, rel := range changedFiles {
		fullPath, ok := resolveEditablePromptFile(rel)
		if !ok {
			continue
		}
		data, err := os.ReadFile(fullPath)
		if err != nil {
			continue
		}
		content := string(data)
		_, _ = h.store.AddPromptVersion(store.PromptVersion{File: rel, Content: content, ContentHash: contentHash(content), Source: source, By: by, FromIP: ip}, false)
	}
}

// recordPromptBeforeSnapshot 记录上传/批量写盘前的 before 快照（force 强制，保证保留上传前状态）。
func (h *AdminHandler) recordPromptBeforeSnapshot(file, content, batchID, batchLabel, by, ip string) {
	_, _ = h.store.AddPromptVersion(store.PromptVersion{File: file, Content: content, ContentHash: contentHash(content), Source: "upload", BatchID: batchID, BatchLabel: batchLabel, Stage: "before", By: by, FromIP: ip}, true)
}

// recordPromptAfterSnapshot 记录上传/批量写盘后的 after 快照。
func (h *AdminHandler) recordPromptAfterSnapshot(file, content, batchID, batchLabel, by, ip string) {
	_, _ = h.store.AddPromptVersion(store.PromptVersion{File: file, Content: content, ContentHash: contentHash(content), Source: "upload", BatchID: batchID, BatchLabel: batchLabel, Stage: "after", By: by, FromIP: ip}, true)
}
