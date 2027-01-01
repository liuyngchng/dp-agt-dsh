package main

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"dp-agt-dsh/internal/config"
	"dp-agt-dsh/internal/engine"
	"dp-agt-dsh/internal/gateway"
	"dp-agt-dsh/internal/logutil"
	"dp-agt-dsh/internal/runner"
	"dp-agt-dsh/internal/store"
)

func main() {
	dataDir := os.Getenv("DATA_DIR")
	if dataDir == "" {
		dataDir = "data"
	}
	cfg, err := config.Load(dataDir)
	if err != nil {
		slog.Error("load config", "err", err)
		os.Exit(1)
	}

	// 日志同时输出到 stderr 与按天滚动的文件日志（data/logs/dp-agt-dsh-YYYY-MM-DD.log）。
	// 日志文件保留天数与运行时数据一致（sys.retention_days，超出后滚动时自动删除）。
	logFile := logutil.NewDailyFileWriterWithRetention(filepath.Join(cfg.Sys.DataDir, "logs"), "dp-agt-dsh", cfg.Sys.RetentionDays)
	defer logFile.Close()

	// slog 默认使用 UTC 时间；改为本地时区
	slog.SetDefault(slog.New(slog.NewTextHandler(logutil.NewMultiWriter(os.Stderr, logFile), &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				t := a.Value.Time()
				return slog.String(slog.TimeKey, t.Local().Format(time.RFC3339))
			}
			return a
		},
	})))

	slog.Info("==== AI 数字员工 (dsh) starting ====")
	slog.Info("config loaded", "port", cfg.Server.Port, "model", cfg.LLM.Model, "provider", cfg.LLM.Provider)

	// 目录
	os.MkdirAll(cfg.Sys.DataDir, 0755)
	os.MkdirAll(cfg.Sys.DataDir+"/tasks", 0755) // 兼容旧数据，新任务改用 runtime/tasks
	os.MkdirAll(cfg.Sys.DataDir+"/logs", 0755)
	os.MkdirAll(cfg.RuntimeTasksDir(), 0755) // 会话工作目录根（本地/容器内统一）

	// 存储
	s, err := store.Open(cfg.Sys.DataDir)
	if err != nil {
		slog.Error("open store", "err", err)
		os.Exit(1)
	}
	defer s.Close()

	// 加密
	if err := store.InitCrypto(cfg.Sys.DataDir); err != nil {
		slog.Error("init crypto", "err", err)
		os.Exit(1)
	}

	// 数据共享（agent-store.db）独立 SQLite，滚动过期天数来自 sys.agent_store_retention_days。
	engine.InitAgentStore(cfg.Sys.DataDir, cfg.Sys.AgentStoreRetentionDays)
	defer engine.CloseAgentStore()

	// 迁移：将旧版明文 api_auth_token 哈希化（一次性）
	migrateAPITokenToHash(s)

	// 迁移：为历史遗留的无 session 任务补齐 session（一次性，幂等）
	if n := s.BackfillTaskSessions(); n > 0 {
		slog.Info("backfilled sessions", "linkids", n)
	}

	// 提示词
	engine.InitPrompts(cfg.Sys.DataDir)

	// 同步 interfaces
	promptFiles, _ := engine.ScanPromptsDir(cfg.Sys.DataDir)
	if len(promptFiles) > 0 {
		for _, pf := range promptFiles {
			_ = s.UpsertInterface(pf.Path+"-id", pf.Name, pf.Path, "", pf.MtimeMs)
		}
		slog.Info("synced interfaces from prompts/", "count", len(promptFiles))
	}

	// 每 2 小时全量重扫 prompts/ 缓存：兜底对齐磁盘（清理已删除文件、发现新增文件）。
	// 单次任务读取已通过 LoadPromptFromDisk 保证最新，此处仅处理「目录级」变化。
	go func() {
		const interval = 2 * time.Hour
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			func() {
				defer func() {
					if r := recover(); r != nil {
						slog.Warn("prompts_cache_rescan_panic", "err", r)
					}
				}()
				engine.InitPrompts(cfg.Sys.DataDir)
				pfs, _ := engine.ScanPromptsDir(cfg.Sys.DataDir)
				for _, pf := range pfs {
					_ = s.UpsertInterface(pf.Path+"-id", pf.Name, pf.Path, "", pf.MtimeMs)
				}
				slog.Info("prompts_cache_rescan_done", "count", len(pfs))
			}()
		}
	}()
	slog.Info("prompts_cache_rescan_scheduled", "interval", "2h")

	// 任务队列
	q := engine.NewQueue(cfg, s)

	// runner 调度器（控制面 + 多 runner 拆分；无 runner 配置时 dispatcher 为空，回退本进程执行）。
	if len(cfg.Runner.Addresses) > 0 {
		dispatcher, err := runner.NewDispatcher(s, cfg)
		if err != nil {
			slog.Error("init dispatcher", "err", err)
			os.Exit(1)
		}
		defer dispatcher.Close()
		q.SetDispatcher(dispatcher)
		slog.Info("runner dispatcher ready", "runners", len(cfg.Runner.Addresses))
	}
	slog.Info("task queue ready")

	// 认证
	auth := gateway.NewAuth(cfg, s)

	// 路由
	mux := http.NewServeMux()
	ah := gateway.NewAdminHandler(cfg, s, q)
	ph := gateway.NewProcessHandler(cfg, s, q)
	th := gateway.NewTasksHandler(cfg, s, q)
	authH := gateway.NewAuthHandler(cfg, s, auth)

	// ── 公开路由 ──
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok","timestamp":"` + store.TimeNowFmt() + `"}`))
	})
	mux.HandleFunc("/api/info", ah.HandleInfo)

	// 静态文件
	fs := http.FileServer(http.Dir("web"))
	mux.Handle("/static/", fs)
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "web/login.html")
	})

	// 认证 API（兼容 dp-agt 前端的 /api/login、/api/logout、/api/inner/* 协议）
	mux.HandleFunc("/api/auth/login", authH.HandleLogin)
	mux.HandleFunc("/api/auth/logout", authH.HandleLogout)
	mux.HandleFunc("/api/login", authH.HandleLogin)
	mux.HandleFunc("/api/logout", authH.HandleLogout)

	// 内部认证 API（需登录，用 Cookie/Bearer 校验）
	innerMux := http.NewServeMux()
	innerMux.HandleFunc("/api/inner/whoami", authH.HandleCurrentUser)
	innerMux.HandleFunc("/api/inner/user/password", authH.HandleChangePassword)
	mux.Handle("/api/inner/", auth.WebAPIMiddleware(innerMux))

	// ── API Token 认证 ──
	mux.Handle("/api/v1/", auth.APITokenMiddleware(http.HandlerFunc(ph.Handle)))
	mux.Handle("/api/tasks", auth.APITokenMiddleware(th))
	mux.Handle("/api/task/", auth.APITokenMiddleware(th))

	// ── 数据共享（Agent 跨任务读写接口，独立 Bearer Token 鉴权，控制面唯一权威源） ──
	mux.HandleFunc("/api/store", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/store" {
			http.NotFound(w, r)
			return
		}
		ah.HandleAgentStore(w, r)
	})
	mux.HandleFunc("/api/store/", func(w http.ResponseWriter, r *http.Request) {
		ah.HandleAgentStore(w, r)
	})

	// ── 管理后台（Web Cookie 认证） ──
	adminMux := http.NewServeMux()

	// 管理后台页面（登录后跳转 /admin，需返回 admin.html）
	adminMux.HandleFunc("/admin", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, proxy-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		http.ServeFile(w, r, "web/admin.html")
	})

	// 导航 / 服务信息
	adminMux.HandleFunc("/admin/nav", ah.HandleNav)
	adminMux.HandleFunc("/admin/server-info", ah.HandleServerInfo)

	// 接口管理
	adminMux.HandleFunc("/admin/interfaces", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandleListInterfaces(w, r)
		} else {
			http.NotFound(w, r)
		}
	})

	// 模拟数据（预填样本）
	adminMux.HandleFunc("/admin/mock", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandleMock(w, r)
		} else {
			http.NotFound(w, r)
		}
	})

	// 模拟
	adminMux.HandleFunc("/admin/simulate", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			ah.HandleSimulate(w, r)
		} else {
			http.NotFound(w, r)
		}
	})

	// 任务监控
	adminMux.HandleFunc("/admin/tasks", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandleAdminTasks(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/tasks/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			ah.HandleAdminTaskDetail(w, r)
		case "DELETE":
			ah.HandleAdminTaskCancel(w, r)
		case "POST":
			// 重跑：POST /admin/tasks/:task_id/rerun
			if strings.HasSuffix(strings.Trim(r.URL.Path, "/"), "/rerun") {
				ah.HandleAdminTaskRerun(w, r)
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})

	// 会话流与记录（见下方 /admin/sessions/ 统一处理）
	// 兼容不带子路径的 GET /admin/sessions
	adminMux.HandleFunc("/admin/sessions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandleSessions(w, r)
		} else {
			http.NotFound(w, r)
		}
	})

	// 新建聊天：不绑定公文，发送首条消息并流式返回
	adminMux.HandleFunc("/admin/chat/new", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			ah.HandleChatNew(w, r)
		} else {
			http.NotFound(w, r)
		}
	})

	// 审计
	adminMux.HandleFunc("/admin/audit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandleAudit(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/audit/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/admin/audit/link/") && strings.HasSuffix(r.URL.Path, "/timeline") {
			if r.Method == "GET" {
				ah.HandleLinkTimeline(w, r)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		if r.Method == "GET" {
			ah.HandleAuditDetail(w, r)
		} else {
			http.NotFound(w, r)
		}
	})

	// 系统设置
	adminMux.HandleFunc("/admin/sys-config", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			ah.HandleSysConfig(w, r)
		case "PUT":
			ah.HandleSysConfigSave(w, r)
		default:
			http.NotFound(w, r)
		}
	})

	// 用户管理
	adminMux.HandleFunc("/admin/users", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			ah.HandleUsers(w, r)
		case "POST":
			ah.HandleUserCreate(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/users/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			ah.HandleUserDelete(w, r)
		} else {
			http.NotFound(w, r)
		}
	})

	// Prompt Config
	adminMux.HandleFunc("/admin/prompt-config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandlePromptConfig(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/prompt-config/template", ah.HandlePromptConfigTemplate)
	adminMux.HandleFunc("/admin/prompt-config/upload-csv", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			ah.HandlePromptConfigUpload(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/prompt-config/item", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			ah.HandlePromptConfigItem(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/prompt-config/item/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			ah.HandlePromptConfigItemDelete(w, r)
		} else {
			http.NotFound(w, r)
		}
	})

	// 运行监控
	adminMux.HandleFunc("/admin/monitor", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandleMonitor(w, r)
		} else {
			http.NotFound(w, r)
		}
	})

	// 缓存管理
	adminMux.HandleFunc("/admin/cache/prompt-refresh", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			ah.HandlePromptRefresh(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/cache/doc-util-cache", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			ah.HandleDocUtilCacheClear(w, r)
		} else {
			http.NotFound(w, r)
		}
	})

	// 数据管理（仅管理员）
	adminMux.HandleFunc("/admin/data-tables", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandleDataTables(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	// 数据管理路由：精确路径优先，/admin/data-tables/ 子树兜底。
	// 注意：Go 1.22+ ServeMux 会把带 / 后缀的子树模式对不带 / 的请求做 308 重定向；
	// 为避免 DELETE /admin/data-tables/task_logs 被重定向到 HTML 404，所有具体路径
	// 都用不带尾部斜杠的精确匹配注册，不依赖子树模式的路由重定向。
	adminMux.HandleFunc("/admin/data-tables/task_logs/query", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandleDataTableQuery(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/data-tables/task_logs/latest", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandleDataTableLatest(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/data-tables/task_logs/sdk-trace", func(w http.ResponseWriter, r *http.Request) {
		ah.HandleDataTableSdkTrace(w, r)
	})
	adminMux.HandleFunc("/admin/data-tables/vacuum", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			ah.HandleDataTableVacuum(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	// 异步导出 task_logs → CSV
	adminMux.HandleFunc("/admin/data-tables/task_logs/export", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			ah.HandleTaskExport(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/data-tables/task_logs/export/jobs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandleTaskExportJobs(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/data-tables/task_logs/export/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasSuffix(path, "/download") {
			if r.Method == "GET" {
				ah.HandleTaskExportDownload(w, r)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		if r.Method == "DELETE" {
			ah.HandleTaskExportDelete(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/data-tables/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "DELETE":
			ah.HandleDataTableClear(w, r)
		case "GET":
			ah.HandleDataTables(w, r)
		default:
			http.NotFound(w, r)
		}
	})

	// Prompt Tar
	adminMux.HandleFunc("/admin/prompt-tar/download", ah.HandlePromptTarDownload)
	adminMux.HandleFunc("/admin/prompt-tar/upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			ah.HandlePromptTarUpload(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/prompt-preview", ah.HandlePromptPreview)

	// 在线编辑提示词 + 历史版本回溯
	adminMux.HandleFunc("/admin/prompt-file", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			ah.HandlePromptFile(w, r)
		case "PUT":
			ah.HandlePromptFileSave(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/prompt-version", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandlePromptVersionList(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/prompt-version/batches", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandlePromptVersionBatches(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/prompt-version/rollback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			ah.HandlePromptVersionRollback(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/prompt-version/rollback-batch", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			ah.HandlePromptVersionRollbackBatch(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/prompt-version/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandlePromptVersionDetail(w, r)
		} else {
			http.NotFound(w, r)
		}
	})

	// 记忆管理
	adminMux.HandleFunc("/admin/memory", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			ah.HandleMemoryList(w, r)
		case "DELETE":
			ah.HandleMemoryClear(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/memory/upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			ah.HandleMemoryUpload(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/memory/sync", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			ah.HandleMemorySync(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/memory/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasSuffix(path, "/content") {
			if r.Method == "GET" {
				ah.HandleMemoryContent(w, r)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		if strings.HasSuffix(path, "/db-preview") {
			if r.Method == "GET" {
				ah.HandleMemoryDbPreview(w, r)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		switch r.Method {
		case "PUT":
			ah.HandleMemoryUpdate(w, r)
		case "DELETE":
			ah.HandleMemoryDelete(w, r)
		default:
			http.NotFound(w, r)
		}
	})

	// 数据共享（Agent 跨任务共享数据浏览）
	adminMux.HandleFunc("/admin/agent-store", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			ah.HandleAgentStoreOverview(w, r)
		case "DELETE":
			ah.HandleAgentStoreEntryDelete(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/agent-store/help", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandleAgentStoreHelp(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	adminMux.HandleFunc("/admin/agent-store/preview", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			ah.HandleAgentStorePreview(w, r)
		} else {
			http.NotFound(w, r)
		}
	})

	// 会话记录（一次性拉取历史 + 实时流 + 续聊 + 删除 + 工作目录文件浏览）
	adminMux.HandleFunc("/admin/sessions/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasSuffix(path, "/files") {
			if r.Method == "GET" {
				ah.HandleSessionFiles(w, r)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		if strings.HasSuffix(path, "/file-content") {
			if r.Method == "GET" {
				ah.HandleSessionFileContent(w, r)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		if strings.HasSuffix(path, "/file-download") {
			if r.Method == "GET" {
				ah.HandleSessionFileDownload(w, r)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		if strings.HasSuffix(path, "/file-raw") {
			if r.Method == "GET" {
				ah.HandleSessionFileRaw(w, r)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		if strings.HasSuffix(path, "/stream") {
			ah.HandleSessionStream(w, r)
			return
		}
		if strings.HasSuffix(path, "/chat") {
			if r.Method == "POST" {
				ah.HandleSessionChat(w, r)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		if strings.HasSuffix(path, "/messages") {
			if r.Method == "GET" {
				ah.HandleSessionMessages(w, r)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		switch r.Method {
		case "GET":
			ah.HandleSessions(w, r)
		case "DELETE":
			ah.HandleSessionDelete(w, r)
		default:
			http.NotFound(w, r)
		}
	})

	withAuth := auth.WebMiddleware(adminMux)
	mux.Handle("/admin", withAuth)
	mux.Handle("/admin/", withAuth)

	// 根路径
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/admin", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	})

	// ── 定期清理 ──
	go func() {
		time.Sleep(10 * time.Second)
		cleanupExpired(s, cfg)
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			cleanupExpired(s, cfg)
		}
	}()

	// ── 启动 ──
	addr := fmt.Sprintf(":%d", cfg.Server.Port)
	slog.Info("listening", "addr", addr)

	// 始终 HTTPS（与 dp-agt 一致）。证书由 build/build.sh 构建时生成到 deploy/certs/；
	// 本地开发未生成证书时自动生成自签名证书，保证服务可启动。
	certFile, keyFile := resolveTLSCerts(cfg)
	if certFile == "" || keyFile == "" {
		slog.Error("HTTPS 证书缺失，无法启动。请运行 build/build.sh 构建镜像，或手动生成 deploy/certs/cert.pem、key.pem")
		os.Exit(1)
	}

	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		slog.Error("加载 HTTPS 证书失败", "err", err)
		os.Exit(1)
	}

	srv := &http.Server{
		Addr:         addr,
		Handler:      mux,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Minute,
		IdleTimeout:  60 * time.Second,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		},
	}

	go func() {
		quit := make(chan os.Signal, 1)
		signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
		<-quit
		slog.Info("shutting down...")
		srv.Close()
	}()

	if err := srv.ListenAndServeTLS("", ""); err != http.ErrServerClosed {
		slog.Error("listen", "err", err)
		os.Exit(1)
	}
	slog.Info("server stopped")
}

// resolveTLSCerts 返回 HTTPS 证书与私钥路径。
// 优先使用 deploy/certs/（与 dp-agt 一致），其次 data/certs/，最后允许通过
// TLS_CERT_FILE / TLS_KEY_FILE 环境变量指定。若都不存在则尝试自动生成自签名证书。
func resolveTLSCerts(cfg *config.Config) (string, string) {
	candidates := [][2]string{
		{"deploy/certs/cert.pem", "deploy/certs/key.pem"},
		{filepath.Join(cfg.Sys.DataDir, "certs", "cert.pem"), filepath.Join(cfg.Sys.DataDir, "certs", "key.pem")},
	}
	if v := os.Getenv("TLS_CERT_FILE"); v != "" {
		if k := os.Getenv("TLS_KEY_FILE"); k != "" {
			candidates = append([][2]string{{v, k}}, candidates...)
		}
	}
	for _, c := range candidates {
		if fileExists(c[0]) && fileExists(c[1]) {
			return c[0], c[1]
		}
	}

	// 自动生成自签名证书（本地开发兜底），参数与 dp-agt build.sh 保持一致
	certFile := "deploy/certs/cert.pem"
	keyFile := "deploy/certs/key.pem"
	if err := os.MkdirAll(filepath.Dir(certFile), 0755); err != nil {
		return "", ""
	}
	cmd := exec.Command("openssl", "req", "-x509", "-newkey", "rsa:2048", "-sha256",
		"-days", "3650", "-nodes",
		"-keyout", keyFile, "-out", certFile,
		"-subj", "/C=CN/O=AI数字员工/CN=localhost",
		"-addext", "subjectAltName=DNS:localhost,IP:127.0.0.1")
	if out, err := cmd.CombinedOutput(); err != nil {
		slog.Warn("自动生成自签名证书失败", "err", err, "openssl_output", strings.TrimSpace(string(out)))
		return "", ""
	}
	if fileExists(certFile) && fileExists(keyFile) {
		slog.Info("已自动生成自签名证书", "cert_file", certFile)
		return certFile, keyFile
	}
	return "", ""
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func cleanupExpired(s *store.Store, cfg *config.Config) {
	retentionDays := cfg.Sys.RetentionDays

	// 关闭已闲置超时的会话（status → closed，不再可 resume；记录/工作目录仍保留到 retention 清理）
	if cfg.Sys.SessionIdleDays > 0 {
		if idleClosed := s.CloseIdleSessions(cfg.Sys.SessionIdleDays); len(idleClosed) > 0 {
			slog.Info("session_idle_close_done", "closed", len(idleClosed), "idle_days", cfg.Sys.SessionIdleDays)
		}
	}

	// 清理过期导出任务（产物文件固定只保留 7 天）
	cutoffMs := time.Now().UnixMilli() - 7*24*3600*1000
	for _, job := range s.DeleteExpiredExportJobs(cutoffMs) {
		if job.FilePath != "" {
			_ = os.Remove(job.FilePath)
		}
	}

	// 数据共享（agent-store.db）滚动过期清理
	if pruned := engine.AgentStorePrune(cfg.Sys.DataDir); pruned > 0 {
		slog.Info("agent_store_cleanup_done", "pruned", pruned)
	}

	deletedTasks, expiredSessions := s.CleanupExpired(retentionDays)

	if len(expiredSessions) > 0 {
		slog.Info("cleanup", "expired_sessions", len(expiredSessions))
		activeSessions := s.ActiveSessionIDs()
		tasksDir := cfg.RuntimeTasksDir()
		if entries, err := os.ReadDir(tasksDir); err == nil {
			for _, e := range entries {
				if e.IsDir() && !activeSessions[e.Name()] {
					_ = os.RemoveAll(filepath.Join(tasksDir, e.Name()))
				}
			}
		}
	}
	slog.Info("cleanup done", "tasks", deletedTasks, "sessions", len(expiredSessions))
}

// migrateAPITokenToHash 将旧版明文 api_auth_token 哈希化（一次性）。
// 已经是十六进制 64 位（SHA-256 哈希）则跳过。
func migrateAPITokenToHash(s *store.Store) {
	raw := s.GetConfig("api_auth_token")
	if raw == "" {
		return
	}
	if regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(raw) {
		return
	}
	sum := sha256.Sum256([]byte(raw))
	hash := hex.EncodeToString(sum[:])
	_ = s.SetConfig("api_auth_token", hash, "对外 API 认证 Token（SHA-256 哈希）")
	slog.Info("api_token_migrated_to_hash")
}
