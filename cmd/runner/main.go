package main

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"dp-agt-dsh/internal/logutil"
	"dp-agt-dsh/internal/runner"
)

// runner 进程入口 —— 无状态 SDK 执行节点。
//
// 只读环境变量（无 cfg.yml / SQLite / secrets.key）：
//   RUNTIME_DIR            本地运行时目录（tasks/ + dsh-home/），默认 ./runtime
//   RUNNER_PORT            监听端口，默认 21001
//   RUNNER_MAX_CONCURRENT  单 runner 最大并发任务数，默认 5
//   RUNNER_TOKEN           控制面↔runner 认证 token（空则跳过鉴权，仅开发）
//   RUNNER_USE_HTTPS       是否 HTTPS，默认 1（0 退化为 HTTP，仅开发）
//
// 所有执行输入由控制面在 RunRequest 里一次性下发。
func main() {
	runtimeDir := envOr("RUNTIME_DIR", "runtime")
	port := envIntOr("RUNNER_PORT", 21001)
	capacity := envIntOr("RUNNER_MAX_CONCURRENT", 5)
	token := os.Getenv("RUNNER_TOKEN")
	useHTTPS := envOr("RUNNER_USE_HTTPS", "1") != "0"

	// 日志：stderr + 本地滚动文件（RUNTIME_DIR/logs）。
	logFile := logutil.NewDailyFileWriterWithRetention(filepath.Join(runtimeDir, "logs"), "dp-agt-dsh-runner", 7)
	defer logFile.Close()
	slog.SetDefault(slog.New(slog.NewTextHandler(logutil.NewMultiWriter(os.Stderr, logFile), &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				t := a.Value.Time()
				return slog.String(slog.TimeKey, t.Local().Format(time.RFC3339))
			}
			return a
		},
	})))

	exec, err := runner.NewExecutor(runtimeDir)
	if err != nil {
		slog.Error("init executor", "err", err)
		os.Exit(1)
	}

	srv := runner.NewServer(exec, token, capacity)
	addr := fmt.Sprintf(":%d", port)
	slog.Info("runner starting", "addr", addr, "capacity", capacity, "runtime_dir", runtimeDir)

	httpSrv := &http.Server{
		Addr:         addr,
		Handler:      srv.Handler(),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Minute,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		quit := make(chan os.Signal, 1)
		signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
		<-quit
		slog.Info("runner shutting down...")
		httpSrv.Close()
	}()

	if useHTTPS {
		certFile, keyFile := resolveCerts()
		if certFile == "" || keyFile == "" {
			slog.Warn("runner_https_cert_missing_fallback_http")
			if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				slog.Error("listen", "err", err)
				os.Exit(1)
			}
			return
		}
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			slog.Error("加载 HTTPS 证书失败", "err", err)
			os.Exit(1)
		}
		httpSrv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
		if err := httpSrv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
			slog.Error("listen", "err", err)
			os.Exit(1)
		}
		return
	}

	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("listen", "err", err)
		os.Exit(1)
	}
}

// resolveCerts 返回 runner 的 HTTPS 证书路径（复用 deploy/certs/，与主服务一致）。
func resolveCerts() (string, string) {
	candidates := [][2]string{
		{"deploy/certs/cert.pem", "deploy/certs/key.pem"},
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
	return "", ""
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envIntOr(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
