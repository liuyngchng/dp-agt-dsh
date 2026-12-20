package gateway

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"log/slog"

	"dp-agt-dsh/internal/store"
)

const taskExportMaxSpanMs = 48 * 3600 * 1000
const taskExportMaxRows = 2000
const taskExportBatchSize = 500

var taskExportCols = []string{
	"task_id", "session_id", "path", "interface_id", "status", "runner_id",
	"created_at", "start_at", "finished_at", "error_message", "request_body", "sdk_output",
}

var taskExportHeaders = map[string]string{
	"task_id":       "任务ID",
	"session_id":    "会话ID",
	"path":          "访问路径",
	"interface_id":  "接口ID",
	"status":        "状态",
	"runner_id":     "执行节点",
	"created_at":    "创建时间",
	"start_at":      "开始处理时间",
	"finished_at":   "完成时间",
	"error_message": "错误信息",
	"request_body":  "请求体",
	"sdk_output":    "SDK输出",
}

// parseLocalTs 解析本地可读时间字符串为 Unix 毫秒时间戳。
func parseLocalTs(s string) (int64, bool) {
	t := strings.TrimSpace(strings.Replace(s, "T", " ", 1))
	layouts := []string{"2006-01-02 15:04:05.000", "2006-01-02 15:04:05", "2006-01-02 15:04"}
	for _, layout := range layouts {
		if v, err := time.ParseInLocation(layout, t, time.Local); err == nil {
			return v.UnixMilli(), true
		}
	}
	return 0, false
}

// HandleTaskExport 创建异步导出任务。
func (h *AdminHandler) HandleTaskExport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Start string `json:"start"`
		End   string `json:"end"`
	}
	if err := readJSON(r, &body); err != nil || body.Start == "" || body.End == "" {
		writeJSON(w, http.StatusBadRequest, resp(1001, "缺少 start / end 时间参数", "", "", nil))
		return
	}
	startTs, ok1 := parseLocalTs(body.Start)
	endTs, ok2 := parseLocalTs(body.End)
	if !ok1 || !ok2 {
		writeJSON(w, http.StatusBadRequest, resp(1001, "时间格式不正确，请使用 YYYY-MM-DD HH:MM:ss", "", "", nil))
		return
	}
	if startTs >= endTs {
		writeJSON(w, http.StatusBadRequest, resp(1001, "开始时间必须早于结束时间", "", "", nil))
		return
	}
	if endTs-startTs > taskExportMaxSpanMs {
		writeJSON(w, http.StatusBadRequest, resp(1001, "时间跨度不能超过 48 小时，请缩小范围", "", "", nil))
		return
	}
	count := h.store.CountByCreatedRange(startTs, endTs)
	if count == 0 {
		writeJSON(w, http.StatusBadRequest, resp(1001, "该时间范围内没有任务记录", "", "", nil))
		return
	}
	if count > taskExportMaxRows {
		writeJSON(w, http.StatusBadRequest, resp(1001, fmt.Sprintf("该时间范围内有 %d 条记录，超过 2000 条上限，请缩小时间范围", count), "", "", nil))
		return
	}

	exportsDir := filepath.Join(h.cfg.Sys.DataDir, "exports")
	if err := os.MkdirAll(exportsDir, 0755); err != nil {
		writeJSON(w, http.StatusInternalServerError, resp(1001, "创建导出目录失败: "+err.Error(), "", "", nil))
		return
	}

	now := time.Now()
	jobID := newExportID()
	fileName := fmt.Sprintf("task_logs_%d_%d.csv", startTs, endTs)
	filePath := filepath.Join(exportsDir, fileName)
	job := &store.ExportJob{
		ID:        jobID,
		Type:      "task_logs",
		Status:    "running",
		Format:    "csv",
		StartAt:   body.Start,
		EndAt:     body.End,
		StartTs:   startTs,
		EndTs:     endTs,
		FileName:  fileName,
		FilePath:  filePath,
		CreatedAt: store.TimeNowFmt(),
		CreatedTs: now.UnixMilli(),
	}
	_ = h.store.CreateExportJob(job)

	go h.runExport(jobID)

	writeJSON(w, http.StatusOK, resp(0, "success", "", "", map[string]interface{}{
		"job_id": jobID, "status": "running", "row_count": count,
	}))
}

// HandleTaskExportJobs 导出任务列表。
func (h *AdminHandler) HandleTaskExportJobs(w http.ResponseWriter, r *http.Request) {
	limit := atoiDefault(r.URL.Query().Get("limit"), 20)
	if limit > 100 {
		limit = 100
	}
	jobs := h.store.ListRecentExportJobs(limit)
	type item struct {
		JobID      string `json:"job_id"`
		Status     string `json:"status"`
		Format     string `json:"format"`
		StartAt    string `json:"start_at"`
		EndAt      string `json:"end_at"`
		FileName   string `json:"file_name"`
		SizeBytes  int64  `json:"size_bytes"`
		RowCount   int64  `json:"row_count"`
		Error      string `json:"error"`
		CreatedAt  string `json:"created_at"`
		FinishedAt string `json:"finished_at"`
	}
	items := make([]item, 0, len(jobs))
	for _, j := range jobs {
		items = append(items, item{
			JobID: j.ID, Status: j.Status, Format: j.Format, StartAt: j.StartAt, EndAt: j.EndAt,
			FileName: j.FileName, SizeBytes: j.SizeBytes, RowCount: j.RowCount, Error: j.Error,
			CreatedAt: j.CreatedAt, FinishedAt: j.FinishedAt,
		})
	}
	writeJSON(w, http.StatusOK, resp(0, "success", "", "", map[string]interface{}{"total": len(items), "items": items}))
}

// HandleTaskExportDownload 下载导出产物。
func (h *AdminHandler) HandleTaskExportDownload(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/data-tables/task_logs/export/"), "/download")
	job := h.store.GetExportJob(jobID)
	if job == nil {
		writeJSON(w, http.StatusNotFound, resp(1001, "导出任务不存在", "", "", nil))
		return
	}
	if job.Status != "done" {
		writeJSON(w, http.StatusConflict, resp(1001, "导出尚未完成，请刷新后重试", "", "", nil))
		return
	}
	if job.FilePath == "" {
		writeJSON(w, http.StatusNotFound, resp(1001, "导出文件不存在，可能已被清理", "", "", nil))
		return
	}
	if _, err := os.Stat(job.FilePath); err != nil {
		writeJSON(w, http.StatusNotFound, resp(1001, "导出文件不存在，可能已被清理", "", "", nil))
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+job.FileName+`"`)
	http.ServeFile(w, r, job.FilePath)
}

// HandleTaskExportDelete 删除导出任务（含产物文件）。
func (h *AdminHandler) HandleTaskExportDelete(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/data-tables/task_logs/export/"), "/")
	job := h.store.GetExportJob(jobID)
	if job == nil {
		writeJSON(w, http.StatusNotFound, resp(1001, "导出任务不存在", "", "", nil))
		return
	}
	if job.FilePath != "" {
		_ = os.Remove(job.FilePath)
	}
	h.store.DeleteExportJob(job.ID)
	writeJSON(w, http.StatusOK, resp(0, "已删除", "", "", nil))
}

// runExport 后台 keyset 分页导出 CSV。
func (h *AdminHandler) runExport(jobID string) {
	job := h.store.GetExportJob(jobID)
	if job == nil {
		return
	}

	f, err := os.Create(job.FilePath)
	if err != nil {
		h.store.UpdateExportJob(jobID, map[string]interface{}{"status": "failed", "error": err.Error(), "finished_at": store.TimeNowFmt()})
		return
	}
	w := csv.NewWriter(f)

	// UTF-8 BOM
	_, _ = f.WriteString("\xef\xbb\xbf")

	headers := make([]string, 0, len(taskExportCols))
	for _, c := range taskExportCols {
		headers = append(headers, taskExportHeaders[c])
	}
	_ = w.Write(headers)

	afterTs := int64(-1 << 62)
	afterTaskID := ""
	rowCount := int64(0)

	for {
		rows, err := h.store.ListByCreatedRange(job.StartTs, job.EndTs, afterTs, afterTaskID, taskExportBatchSize)
		if err != nil {
			w.Flush()
			_ = f.Close()
			h.store.UpdateExportJob(jobID, map[string]interface{}{"status": "failed", "error": err.Error(), "finished_at": store.TimeNowFmt()})
			return
		}
		if len(rows) == 0 {
			break
		}
		for i := range rows {
			_ = w.Write(serializeTaskRow(&rows[i]))
			rowCount++
		}
		last := rows[len(rows)-1]
		afterTs = last.CreatedTs
		afterTaskID = last.TaskID
		if len(rows) < taskExportBatchSize {
			break
		}
	}

	w.Flush()
	if err := f.Close(); err != nil {
		h.store.UpdateExportJob(jobID, map[string]interface{}{"status": "failed", "error": err.Error(), "finished_at": store.TimeNowFmt()})
		return
	}

	st, _ := os.Stat(job.FilePath)
	size := int64(0)
	if st != nil {
		size = st.Size()
	}
	h.store.UpdateExportJob(jobID, map[string]interface{}{
		"status": "done", "row_count": rowCount, "size_bytes": size, "finished_at": store.TimeNowFmt(),
	})
	slog.Info("task_logs_export_done", "job", jobID, "rows", rowCount, "size", size, "file", job.FileName)
}

func serializeTaskRow(t *store.TaskLog) []string {
	vals := map[string]string{
		"task_id":       t.TaskID,
		"session_id":    t.SessionID,
		"path":          t.Path,
		"interface_id":  t.InterfaceID,
		"status":        string(t.Status),
		"runner_id":     t.RunnerID,
		"created_at":    t.CreatedAt,
		"start_at":      t.StartAt,
		"finished_at":   t.FinishedAt,
		"error_message": t.ErrorMessage,
		"request_body":  t.RequestBody,
		"sdk_output":    t.SdkOutput,
	}
	out := make([]string, 0, len(taskExportCols))
	for _, c := range taskExportCols {
		out = append(out, vals[c])
	}
	return out
}

func newExportID() string {
	return fmt.Sprintf("exp-%d", time.Now().UnixNano())
}
