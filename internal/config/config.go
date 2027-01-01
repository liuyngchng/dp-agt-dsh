package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config 系统配置
type Config struct {
	Server ServerConfig `yaml:"server"`
	Sys    SysConfig    `yaml:"sys"`
	LLM    LLMConfig    `yaml:"llm"`
	Runner RunnerConfig `yaml:"runner"`
}

// RunnerConfig 控制面 ↔ runner 拆分配置。
type RunnerConfig struct {
	Token             string         `yaml:"token"`
	HeartbeatMs       int            `yaml:"heartbeat_ms"`
	ConnectTimeoutMs  int            `yaml:"connect_timeout_ms"`
	RequestTimeoutMs  int            `yaml:"request_timeout_ms"`
	Addresses         []RunnerAddress `yaml:"addresses"`
}

// RunnerAddress 静态 runner 列表项。
type RunnerAddress struct {
	Name     string `yaml:"name"`
	Addr     string `yaml:"addr"`
	Capacity int    `yaml:"capacity"`
}

type ServerConfig struct {
	Port   int    `yaml:"port"`
	Debug  bool   `yaml:"debug"`
	SelfIP string `yaml:"self_ip"`
}

type SysConfig struct {
	MaxConcurrentTasks int `yaml:"max_concurrent_tasks"`
	MaxPendingTasks    int `yaml:"max_pending_tasks"`
	RetentionDays      int `yaml:"retention_days"`
	DataDir            string

	// 会话分组依据字段（JSON 根路径，支持点号嵌套，如 docId / user.id）；空 = 不复用，每次新建会话。
	// 优先取 DB config 表 sys.session_key（管理员在系统设置里保存的），其次取此 cfg/env 值。
	SessionKey string `yaml:"session_key"`
	// 列表/详情展示字段（JSON 根路径，支持点号嵌套，如 form_data.标题）；空 = 不显示标题列。
	DisplayField string `yaml:"display_field"`
	// 同一 session 分组最多复用（resume）次数，超过后新建会话。
	SessionMaxResume int `yaml:"session_max_resume"`
	// 同一 session 分组最长复用天数（自创建起），超过后新建会话。
	SessionMaxAgeDays int `yaml:"session_max_age_days"`
	// 会话闲置（自最后活动 updated_ts 起算）超过该天数后自动关闭，不再可 resume。
	SessionIdleDays int `yaml:"session_idle_days"`
	// 数据共享（agent-store.db）条目滚动过期天数。
	AgentStoreRetentionDays int `yaml:"agent_store_retention_days"`
	// SDK 硬超时后，再等这么久仍未结束，看门狗强制杀进程树并落库 failed。
	WatchdogGraceMs int `yaml:"watchdog_grace_ms"`
	// 按天滚动日志保留数量（.log，不含 .gz）
	LogRolledCount int `yaml:"log_rolled_count"`
	// 压缩日志保留数量（.log.gz）
	LogGzCount int `yaml:"log_gz_count"`
	// 运行时工作目录（默认 runtime/，Docker 中为 /app/runtime；其中 claude-config/ 持久化，tasks/ 不挂载）
	RuntimeDir string `yaml:"runtime_dir"`
}

type LLMConfig struct {
	BaseURL                    string `yaml:"base_url"`
	AuthToken                  string `yaml:"auth_token"`
	Model                      string `yaml:"model"`
	OpusModel                  string `yaml:"opus_model"`
	SonnetModel                string `yaml:"sonnet_model"`
	HaikuModel                 string `yaml:"haiku_model"`
	SubagentModel              string `yaml:"subagent_model"`
	EffortLevel                string `yaml:"effort_level"`
	TimeoutMs                  int    `yaml:"timeout_ms"`
	MaxTurns                   int    `yaml:"max_turns"`
	DisableNonessentialTraffic bool   `yaml:"disable_nonessential_traffic"`
	AttributionHeader          bool   `yaml:"attribution_header"`
	AutoModeServer             bool   `yaml:"auto_mode_server"`

	// dsh 内部字段（不从 yaml 读取）
	Provider   string `yaml:"-"` // deepseek-official
	DSHome     string `yaml:"-"` // dsh 运行时 home 目录
	RuntimeDir string `yaml:"-"` // dsh 子进程进程级工作目录（initialize.cwd）
}

// RawConfig 用于获取 cfg.yml 的原始 map 供 CLAUDE.md 模板渲染。
// 只读取主配置 dataDir/cfg.yml；该文件不存在时直接返回错误，拒绝带着默认空配置启动，
// 避免后续任务因缺少 LLM 凭证静默失败。
// dataDir 由 DATA_DIR 环境变量决定（容器内为 /app/data，本地开发为 data，相对进程 cwd）。
func LoadRaw(dataDir string) (map[string]interface{}, error) {
	path := dataDir + "/cfg.yml"
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("配置文件不存在: %s（请复制 cfg.yml.template 为 cfg.yml 并填写 llm.auth_token、llm.base_url 等配置）", path)
		}
		return nil, err
	}
	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func Load(dataDir string) (*Config, error) {
	raw, err := LoadRaw(dataDir)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		raw = make(map[string]interface{})
	}

	cfg := &Config{}

	// server
	cfg.Server.Port = intMap(raw, "server.port", 30001)
	cfg.Server.Debug = boolMap(raw, "server.debug", false)
	cfg.Server.SelfIP = strMap(raw, "server.self_ip", "")

	// sys
	cfg.Sys.MaxConcurrentTasks = intMap(raw, "sys.max_concurrent_tasks", 5)
	cfg.Sys.MaxPendingTasks = intMap(raw, "sys.max_pending_tasks", 10)
	cfg.Sys.RetentionDays = intMap(raw, "sys.retention_days", 180)
	cfg.Sys.DataDir = strMap(raw, "sys.data_dir", "data")
	cfg.Sys.SessionKey = strMap(raw, "sys.session_key", "")
	cfg.Sys.DisplayField = strMap(raw, "sys.display_field", "")
	cfg.Sys.SessionMaxResume = intMap(raw, "sys.session_max_resume", 10)
	cfg.Sys.SessionMaxAgeDays = intMap(raw, "sys.session_max_age_days", 7)
	cfg.Sys.SessionIdleDays = intMap(raw, "sys.session_idle_days", 7)
	cfg.Sys.AgentStoreRetentionDays = intMap(raw, "sys.agent_store_retention_days", 7)
	cfg.Sys.WatchdogGraceMs = intMap(raw, "sys.watchdog_grace_ms", 60000)
	cfg.Sys.LogRolledCount = intMap(raw, "sys.log_rolled_count", 30)
	cfg.Sys.LogGzCount = intMap(raw, "sys.log_gz_count", 60)
	cfg.Sys.RuntimeDir = strMap(raw, "sys.runtime_dir", "")

	// env override
	if v := os.Getenv("DATA_DIR"); v != "" {
		cfg.Sys.DataDir = v
	}
	if v := os.Getenv("SERVER_PORT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Server.Port = n
		}
	}
	if v := os.Getenv("MAX_CONCURRENT_TASKS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Sys.MaxConcurrentTasks = n
		}
	}
	if v := os.Getenv("MAX_PENDING_TASKS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Sys.MaxPendingTasks = n
		}
	}
	if v := os.Getenv("SESSION_KEY"); v != "" {
		cfg.Sys.SessionKey = v
	}
	if v := os.Getenv("DISPLAY_FIELD"); v != "" {
		cfg.Sys.DisplayField = v
	}
	if v := os.Getenv("SESSION_MAX_RESUME"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Sys.SessionMaxResume = n
		}
	}
	if v := os.Getenv("SESSION_MAX_AGE_DAYS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Sys.SessionMaxAgeDays = n
		}
	}
	if v := os.Getenv("SESSION_IDLE_DAYS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Sys.SessionIdleDays = n
		}
	}
	if v := os.Getenv("AGENT_STORE_RETENTION_DAYS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Sys.AgentStoreRetentionDays = n
		}
	}
	if v := os.Getenv("WATCHDOG_GRACE_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Sys.WatchdogGraceMs = n
		}
	}
	if v := os.Getenv("LOG_ROLLED_COUNT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Sys.LogRolledCount = n
		}
	}
	if v := os.Getenv("LOG_GZ_COUNT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Sys.LogGzCount = n
		}
	}
	if v := os.Getenv("RUNTIME_DIR"); v != "" {
		cfg.Sys.RuntimeDir = v
	}

	// llm
	cfg.LLM.BaseURL = strMap(raw, "llm.base_url", "")
	cfg.LLM.AuthToken = strMap(raw, "llm.auth_token", "")
	cfg.LLM.Model = strMap(raw, "llm.model", "deepseek-v4-pro")
	cfg.LLM.OpusModel = strMap(raw, "llm.opus_model", "")
	cfg.LLM.SonnetModel = strMap(raw, "llm.sonnet_model", "")
	cfg.LLM.HaikuModel = strMap(raw, "llm.haiku_model", "")
	cfg.LLM.SubagentModel = strMap(raw, "llm.subagent_model", "")
	cfg.LLM.EffortLevel = strMap(raw, "llm.effort_level", "")
	cfg.LLM.TimeoutMs = intMap(raw, "llm.timeout_ms", 300000)
	cfg.LLM.MaxTurns = intMap(raw, "llm.max_turns", 100)
	cfg.LLM.DisableNonessentialTraffic = boolMap(raw, "llm.disable_nonessential_traffic", true)
	cfg.LLM.AttributionHeader = boolMap(raw, "llm.attribution_header", false)
	cfg.LLM.AutoModeServer = boolMap(raw, "llm.auto_mode_server", false)

	// 环境变量覆盖（dsh 原生使用 DEEPSEEK_BASE_URL / DEEPSEEK_API_KEY）
	if v := os.Getenv("DEEPSEEK_BASE_URL"); v != "" {
		cfg.LLM.BaseURL = v
	}
	if v := os.Getenv("DEEPSEEK_API_KEY"); v != "" {
		cfg.LLM.AuthToken = v
	}
	if v := os.Getenv("DEEPSEEK_MODEL"); v != "" {
		cfg.LLM.Model = v
	}
	if v := os.Getenv("MAX_TURNS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.LLM.MaxTurns = n
		}
	}

	// dsh 特有默认值
	cfg.LLM.Provider = "deepseek-official"
	cfg.LLM.DSHome = os.Getenv("DSH_HOME")
	if cfg.LLM.DSHome == "" {
		cfg.LLM.DSHome = dataDir + "/dsh-home"
	}
	cfg.LLM.RuntimeDir = cfg.DSHRuntimeDir()

	// runner（控制面 ↔ runner 拆分）
	cfg.Runner.Token = os.Getenv("RUNNER_TOKEN")
	if v := strMap(raw, "runner.token", ""); v != "" && cfg.Runner.Token == "" {
		cfg.Runner.Token = v
	}
	cfg.Runner.HeartbeatMs = intMap(raw, "runner.heartbeat_ms", 5000)
	cfg.Runner.ConnectTimeoutMs = intMap(raw, "runner.connect_timeout_ms", 5000)
	cfg.Runner.RequestTimeoutMs = intMap(raw, "runner.request_timeout_ms", 15000)
	if addrs, ok := dig(raw, "runner.addresses").([]interface{}); ok {
		for _, a := range addrs {
			if am, ok := a.(map[string]interface{}); ok {
				ra := RunnerAddress{
					Name:     strMap(am, "name", ""),
					Addr:     strMap(am, "addr", ""),
					Capacity: intMap(am, "capacity", 5),
				}
				if ra.Name != "" && ra.Addr != "" {
					cfg.Runner.Addresses = append(cfg.Runner.Addresses, ra)
				}
			}
		}
	}

	// 校验
	if cfg.LLM.BaseURL == "" {
		// dsh 可以直接连 DeepSeek 官方，不需要 base_url
		// 但如果有自定义网关，必须配置
	}

	return cfg, nil
}

// RuntimeTasksDir 返回会话工作目录根目录（本地运行与容器内统一约定，不落在 data/ 挂载卷内）。
// 以 DATA_DIR 所在位置为基准：DATA_DIR=/app/data（容器）→ /app/runtime/tasks；
// DATA_DIR=data（本地）→ runtime/tasks。
func (c *Config) RuntimeTasksDir() string {
	if dir := strings.TrimSpace(os.Getenv("RUNTIME_TASKS_DIR")); dir != "" {
		return dir
	}
	abs, err := filepath.Abs(c.Sys.DataDir)
	if err != nil {
		abs = c.Sys.DataDir
	}
	return filepath.Join(filepath.Dir(abs), "runtime", "tasks")
}

// AssetsDir 返回镜像内置静态资源目录（cfg.csv.template / mock.json 等种子资源）。
// 该目录不打进 data 挂载卷，因此宿主机挂载 $DATA_DIR 后资源仍可见。
// 容器内为 /app/assets；本地运行时回退到项目根下的 assets/（相对进程 cwd）。
func (c *Config) AssetsDir() string {
	if dir := strings.TrimSpace(os.Getenv("ASSETS_DIR")); dir != "" {
		return dir
	}
	abs, err := filepath.Abs(c.Sys.DataDir)
	if err != nil {
		abs = c.Sys.DataDir
	}
	return filepath.Join(filepath.Dir(abs), "assets")
}

// DSHRuntimeDir 返回 dsh 子进程的进程级兜底工作目录（Session 诞生时的初始 cwd）。
// 它一定存在且可读写，仅作为 session 创建后再切换到真实会话目录之前的过渡目录。
func (c *Config) DSHRuntimeDir() string {
	if dir := strings.TrimSpace(os.Getenv("DSH_RUNTIME_DIR")); dir != "" {
		return dir
	}
	return c.RuntimeTasksDir()
}

// RuntimeDir 返回运行时工作目录根（Docker 中 /app/runtime，本地 runtime/）。
// 其中 tasks/ 不挂载、重启丢弃；dsh-home/ 持久化（runner 会话历史）。
func (c *Config) RuntimeDir() string {
	if dir := strings.TrimSpace(c.Sys.RuntimeDir); dir != "" {
		return dir
	}
	abs, err := filepath.Abs(c.Sys.DataDir)
	if err != nil {
		abs = c.Sys.DataDir
	}
	return filepath.Join(filepath.Dir(abs), "runtime")
}

// RawConfig 返回原始 map（给 CLAUDE.md 模板用）
func (c *Config) RawConfig() map[string]interface{} {
	return map[string]interface{}{
		"server": map[string]interface{}{
			"port":    c.Server.Port,
			"self_ip": c.Server.SelfIP,
		},
		"sys": map[string]interface{}{
			"max_concurrent_tasks":  c.Sys.MaxConcurrentTasks,
			"max_pending_tasks":     c.Sys.MaxPendingTasks,
			"retention_days":        c.Sys.RetentionDays,
			"session_max_resume":    c.Sys.SessionMaxResume,
			"session_max_age_days":  c.Sys.SessionMaxAgeDays,
			"session_idle_days":     c.Sys.SessionIdleDays,
		},
		"llm": map[string]interface{}{
			"base_url": c.LLM.BaseURL,
			"model":    c.LLM.Model,
			"provider": c.LLM.Provider,
		},
	}
}

// ── 辅助 ──

func strMap(raw map[string]interface{}, path, def string) string {
	v := dig(raw, path)
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return def
}

func intMap(raw map[string]interface{}, path string, def int) int {
	v := dig(raw, path)
	switch n := v.(type) {
	case int:
		return n
	case float64:
		return int(n)
	}
	return def
}

func boolMap(raw map[string]interface{}, path string, def bool) bool {
	v := dig(raw, path)
	if b, ok := v.(bool); ok {
		return b
	}
	return def
}

func dig(m map[string]interface{}, path string) interface{} {
	parts := splitPath(path)
	var cur interface{} = m
	for _, p := range parts {
		mm, ok := cur.(map[string]interface{})
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}

func splitPath(p string) []string {
	var parts []string
	s := ""
	for _, c := range p {
		if c == '.' {
			parts = append(parts, s)
			s = ""
		} else {
			s += string(c)
		}
	}
	if s != "" {
		parts = append(parts, s)
	}
	return parts
}
