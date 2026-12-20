package runner

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"dp-agt-dsh/internal/config"
)

// HTTPClient 控制面 → runner 的 HTTP 客户端封装。
//
// - StreamRun：POST /run，长连接逐行解析 NDJSON 帧
// - Cancel / Status / 会话读删代理
// - 所有请求带 Bearer token；runner 是自签 HTTPS 时 InsecureSkipVerify
type HTTPClient struct {
	token            string
	connectTimeout   time.Duration
	requestTimeout   time.Duration
	httpClient       *http.Client
}

// NewHTTPClient 从配置构建。
func NewHTTPClient(cfg *config.Config) *HTTPClient {
	connectTimeout := time.Duration(cfg.Runner.ConnectTimeoutMs) * time.Millisecond
	if connectTimeout <= 0 {
		connectTimeout = 5 * time.Second
	}
	requestTimeout := time.Duration(cfg.Runner.RequestTimeoutMs) * time.Millisecond
	if requestTimeout <= 0 {
		requestTimeout = 15 * time.Second
	}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // 自签证书
	}
	return &HTTPClient{
		token:          cfg.Runner.Token,
		connectTimeout: connectTimeout,
		requestTimeout: requestTimeout,
		httpClient:     &http.Client{Transport: transport, Timeout: requestTimeout},
	}
}

// doJSON 发送 JSON 请求，返回响应体（JSON 解码）与状态码。
func (c *HTTPClient) doJSON(method, addr, path string, body interface{}) (int, []byte, error) {
	var payload []byte
	var err error
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
	}

	req, err := http.NewRequest(method, strings.TrimRight(addr, "/")+path, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

// Status GET /status。
func (c *HTTPClient) Status(addr string) (*RunnerStatusInfo, error) {
	code, data, err := c.doJSON(http.MethodGet, addr, "/status", nil)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("runner status 返回 %d", code)
	}
	var st RunnerStatusInfo
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// Cancel POST /cancel。
func (c *HTTPClient) Cancel(addr, taskID string) (bool, error) {
	code, _, err := c.doJSON(http.MethodPost, addr, "/cancel", map[string]string{"task_id": taskID})
	if err != nil {
		return false, err
	}
	return code == http.StatusOK, nil
}

// SyncMemory POST /sync-memory：把记忆库全量推送到某 runner。
func (c *HTTPClient) SyncMemory(addr, targetDir string, files map[string]string) error {
	code, data, err := c.doJSON(http.MethodPost, addr, "/sync-memory", map[string]interface{}{
		"dir": targetDir, "files": files,
	})
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return fmt.Errorf("runner sync-memory 返回 %d: %s", code, string(data))
	}
	return nil
}

// StreamRun POST /run（长连接 NDJSON 流）。
//
// onFrame 逐帧回调；onEnd 收尾（正常结束 / 连接断开 / 出错）。
// 返回 abort 函数用于主动断开连接。
func (c *HTTPClient) StreamRun(addr string, req RunRequest, onFrame func(RunFrame), onEnd func(error)) (abort func()) {
	payload, err := json.Marshal(req)
	if err != nil {
		go func() { onEnd(err) }()
		return func() {}
	}

	httpReq, err := http.NewRequest(http.MethodPost, strings.TrimRight(addr, "/")+"/run", bytes.NewReader(payload))
	if err != nil {
		go func() { onEnd(err) }()
		return func() {}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/x-ndjson")
	if c.token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.token)
	}

	// 流式请求不设整体超时（消息间隔可能很长）；由控制面滑动超时负责。
	streamClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		Timeout:   0,
	}

	resp, err := streamClient.Do(httpReq)
	if err != nil {
		go func() { onEnd(err) }()
		return func() {}
	}

	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		go func() { onEnd(fmt.Errorf("runner 返回 %d: %s", resp.StatusCode, string(data))) }()
		return func() {}
	}

	abortCh := make(chan struct{})
	var aborted bool
	var abortMu sync.Mutex
	abortFn := func() {
		abortMu.Lock()
		if !aborted {
			aborted = true
			close(abortCh)
			resp.Body.Close()
		}
		abortMu.Unlock()
	}

	go func() {
		defer resp.Body.Close()
		reader := bufio.NewScanner(resp.Body)
		reader.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
		for reader.Scan() {
			line := bytes.TrimSpace(reader.Bytes())
			if len(line) == 0 {
				continue
			}
			frame, err := DecodeFrame(line)
			if err != nil {
				continue // 坏行跳过
			}
			onFrame(frame)
		}
		select {
		case <-abortCh:
			onEnd(fmt.Errorf("连接被中止"))
		default:
			onEnd(nil)
		}
	}()

	return abortFn
}

// ProxyGet 会话读/文件浏览的 GET 转发。
func (c *HTTPClient) ProxyGet(addr, path string) (int, []byte, error) {
	return c.doJSON(http.MethodGet, addr, path, nil)
}

// ProxyDelete 会话删除转发。
func (c *HTTPClient) ProxyDelete(addr, path string) (int, []byte, error) {
	return c.doJSON(http.MethodDelete, addr, path, nil)
}
