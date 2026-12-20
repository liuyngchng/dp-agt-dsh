package runner

import (
	"crypto/sha256"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"dp-agt-dsh/internal/config"
	"dp-agt-dsh/internal/store"
)

// Dispatcher 控制面侧 runner 调度器。
//
// - 启动时按 cfg.runner.addresses 同步 runners 表
// - 心跳轮询 /status，更新 up/down 与 running_count
// - selectRunner(linkid, preferredRunnerId)：优先 session 亲和，否则选负载最低的 up runner
// - 内存 assigned 计数（派发 +1 / 收尾 -1）
//
// 单实例回退：cfg.runner.addresses 为空时，dispatcher 退化为「本进程执行」，
// 由调用方（Queue）判断 hasRemoteRunners() 决定走本地还是远端。
type Dispatcher struct {
	store  *store.Store
	cfg    *config.Config
	client *HTTPClient

	mu           sync.Mutex
	assigned     map[string]int   // runnerId → 已派发未收尾
	runningCount map[string]int   // runnerId → 最近心跳上报
	uptimeMs     map[string]int64 // runnerId → 最近心跳上报的 uptime
	reportedCap  map[string]int   // runnerId → 最近心跳上报的 capacity（RUNNER_MAX_CONCURRENT）
	rrCursor     int              // 并列负载时的轮询游标

	stop chan struct{}
	once sync.Once
}

// NewDispatcher 创建 dispatcher 并同步静态 runner 列表。
func NewDispatcher(s *store.Store, cfg *config.Config) (*Dispatcher, error) {
	d := &Dispatcher{
		store:        s,
		cfg:          cfg,
		client:       NewHTTPClient(cfg),
		assigned:     make(map[string]int),
		runningCount: make(map[string]int),
		uptimeMs:     make(map[string]int64),
		reportedCap:  make(map[string]int),
		stop:         make(chan struct{}),
	}

	// 静态列表同步进 runners 表（id 稳定生成：name 的确定性短 id）。
	runners := make([]store.Runner, 0, len(cfg.Runner.Addresses))
	for _, a := range cfg.Runner.Addresses {
		runners = append(runners, store.Runner{
			ID:       stableRunnerID(a.Name),
			Name:     a.Name,
			Addr:     a.Addr,
			Capacity: a.Capacity,
		})
	}
	synced, err := s.SyncRunners(runners)
	if err != nil {
		return nil, fmt.Errorf("sync runners: %w", err)
	}
	for _, r := range synced {
		d.assigned[r.ID] = 0
		d.runningCount[r.ID] = 0
		d.uptimeMs[r.ID] = 0
	}
	slog.Info("dispatcher_initialized", "runners", len(synced))

	// 无远端 runner 时不启动心跳（回退本进程执行）。
	if len(synced) == 0 {
		return d, nil
	}
	d.startHeartbeat()
	return d, nil
}

// Close 停止心跳。
func (d *Dispatcher) Close() {
	d.once.Do(func() { close(d.stop) })
}

// HasRemoteRunners 是否有可用的远端 runner（无则回退本进程执行）。
func (d *Dispatcher) HasRemoteRunners() bool {
	return len(d.listUp()) > 0
}

func (d *Dispatcher) startHeartbeat() {
	interval := time.Duration(d.cfg.Runner.HeartbeatMs) * time.Millisecond
	if interval <= 0 {
		interval = 5 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-d.stop:
				return
			case <-ticker.C:
				d.heartbeatOnce()
			}
		}
	}()
}

func (d *Dispatcher) heartbeatOnce() {
	runners, _ := d.store.ListRunners()
	for _, r := range runners {
		st, err := d.client.Status(r.Addr)
		if err != nil {
			slog.Warn("runner_heartbeat_failed", "runner", r.Name, "err", err)
			d.store.MarkRunnerDown(r.ID)
			continue
		}
		d.mu.Lock()
		d.runningCount[r.ID] = st.RunningCount
		d.uptimeMs[r.ID] = st.UptimeMs
		d.reportedCap[r.ID] = st.Capacity
		d.mu.Unlock()
		d.store.HeartbeatRunner(r.ID)
	}
}

func (d *Dispatcher) listUp() []store.Runner {
	runners, _ := d.store.ListRunners()
	var up []store.Runner
	for _, r := range runners {
		if r.Status == "up" {
			up = append(up, r)
		}
	}
	return up
}

// availableSlots 计算某 runner 的可用槽位。
func (d *Dispatcher) availableSlots(r store.Runner) int {
	d.mu.Lock()
	real := d.runningCount[r.ID]
	assigned := d.assigned[r.ID]
	d.mu.Unlock()
	busy := real
	if assigned > busy {
		busy = assigned
	}
	slots := r.Capacity - busy
	if slots < 0 {
		slots = 0
	}
	return slots
}

// SelectRunner 选一台 runner。
//
// preferredRunnerId 是 session 亲和目标（可能已 down/满，返回 nil 表示需重选或降级）。
func (d *Dispatcher) SelectRunner(preferredRunnerID string) *store.Runner {
	up := d.listUp()

	// 1) 亲和：优先回原 runner（只要还 up 且有槽）。
	if preferredRunnerID != "" {
		for i := range up {
			if up[i].ID == preferredRunnerID && d.availableSlots(up[i]) > 0 {
				return &up[i]
			}
		}
	}

	// 2) 负载最低的 up runner；并列最优时 round-robin。
	var candidates []store.Runner
	bestSlots := -1
	for _, r := range up {
		slots := d.availableSlots(r)
		if slots > bestSlots {
			candidates = []store.Runner{r}
			bestSlots = slots
		} else if slots == bestSlots {
			candidates = append(candidates, r)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	if len(candidates) == 1 {
		return &candidates[0]
	}
	d.mu.Lock()
	pick := candidates[d.rrCursor%len(candidates)]
	d.rrCursor = (d.rrCursor + 1) % len(candidates)
	d.mu.Unlock()
	return &pick
}

// MarkDispatched 派发成功：占用 +1。
func (d *Dispatcher) MarkDispatched(runnerID string) {
	d.mu.Lock()
	d.assigned[runnerID]++
	d.mu.Unlock()
}

// MarkFinished 收尾（成功/失败/取消/连接断开）：占用 -1。
func (d *Dispatcher) MarkFinished(runnerID string) {
	d.mu.Lock()
	if d.assigned[runnerID] > 0 {
		d.assigned[runnerID]--
	}
	d.mu.Unlock()
}

// GetRunnerByID 按 id 找 runner。
func (d *Dispatcher) GetRunnerByID(id string) *store.Runner {
	r, err := d.store.GetRunner(id)
	if err != nil {
		return nil
	}
	return r
}

// RunnerOverview 监控页用的 runner 概览（与 dp-agt 的 getRunnersOverview 字段对齐）。
type RunnerOverview struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Addr              string `json:"addr"`
	Capacity          int    `json:"capacity"`
	Status            string `json:"status"`
	RunningCount      int    `json:"running_count"`
	Assigned          int    `json:"assigned"`
	Busy              int    `json:"busy"`
	FreeSlots         int    `json:"free_slots"`
	ReportedCapacity  *int   `json:"reported_capacity"`
	LastHeartbeatTs   int64  `json:"last_heartbeat_ts"`
	HeartbeatAgeMs    *int64 `json:"heartbeat_age_ms"`
	Stale             bool   `json:"stale"`
	UptimeMs          int64  `json:"uptime_ms"`
}

// ListRunnerOverview 返回所有 runner 的监控概览。
func (d *Dispatcher) ListRunnerOverview() []RunnerOverview {
	runners, _ := d.store.ListRunners()
	heartbeatMs := d.cfg.Runner.HeartbeatMs
	out := make([]RunnerOverview, 0, len(runners))
	now := time.Now().UnixMilli()

	for _, r := range runners {
		d.mu.Lock()
		running := d.runningCount[r.ID]
		assigned := d.assigned[r.ID]
		uptime := d.uptimeMs[r.ID]
		repCap := d.reportedCap[r.ID]
		d.mu.Unlock()

		busy := running
		if assigned > busy {
			busy = assigned
		}
		free := r.Capacity - busy
		if free < 0 {
			free = 0
		}

		var heartbeatAge *int64
		if r.LastHeartbeatTs > 0 {
			age := now - r.LastHeartbeatTs
			if age < 0 {
				age = 0
			}
			heartbeatAge = &age
		}
		stale := r.Status == "up" && heartbeatAge != nil && *heartbeatAge > int64(heartbeatMs)*3

		var repCapPtr *int
		if repCap > 0 {
			repCapPtr = &repCap
		}

		out = append(out, RunnerOverview{
			ID:               r.ID,
			Name:             r.Name,
			Addr:             r.Addr,
			Capacity:         r.Capacity,
			Status:           r.Status,
			RunningCount:     running,
			Assigned:         assigned,
			Busy:             busy,
			FreeSlots:        free,
			ReportedCapacity: repCapPtr,
			LastHeartbeatTs:  r.LastHeartbeatTs,
			HeartbeatAgeMs:   heartbeatAge,
			Stale:            stale,
			UptimeMs:         uptime,
		})
	}
	return out
}

// StreamRun 派发到指定 runner（长连接 NDJSON 流）。
func (d *Dispatcher) StreamRun(addr string, req RunRequest, onFrame func(RunFrame), onEnd func(error)) func() {
	return d.client.StreamRun(addr, req, onFrame, onEnd)
}

// Cancel 取消指定 runner 上的任务。
func (d *Dispatcher) Cancel(addr, taskID string) (bool, error) {
	return d.client.Cancel(addr, taskID)
}

// SyncMemory 把记忆库全量推送到某 runner。
func (d *Dispatcher) SyncMemory(addr, targetDir string, files map[string]string) error {
	return d.client.SyncMemory(addr, targetDir, files)
}

// ProxyGet 会话读/文件浏览的 GET 转发。
func (d *Dispatcher) ProxyGet(addr, path string) (int, []byte, error) {
	return d.client.ProxyGet(addr, path)
}

// ProxyDelete 会话删除转发。
func (d *Dispatcher) ProxyDelete(addr, path string) (int, []byte, error) {
	return d.client.ProxyDelete(addr, path)
}

// stableRunnerID 生成确定性 runner id（基于 name 的 sha256 前缀，重启后稳定，保证 session 亲和）。
func stableRunnerID(name string) string {
	sum := sha256.Sum256([]byte(name))
	return fmt.Sprintf("runner-%x", sum[:8])
}
