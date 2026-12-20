package gateway

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"log/slog"
)

// 登录防爆破中间件（单实例内存态）
//
// 三档防护，全部基于进程内 Map（与 dp-agt 单实例部署一致）：
//
//   - 第一档：账号 + IP 双维度失败计数与阶梯锁定（15min → 30min → 60min → 2h → 4h 封顶）
//   - 第二档：登录接口 IP 级全局限流（每 IP 每分钟最多 10 次）
//   - 第三档：失败后指数退避（2^失败次数 秒，上限 30 秒），带 Retry-After
//
// 阈值均为常量（非可配置）。

const (
	loginMaxFails    = 5
	loginFailWindow  = 10 * 60 * 1000 // 毫秒
	loginDecayMs     = 24 * 60 * 60 * 1000
	loginRateMax     = 10
	loginRateWindow  = 60 * 1000
	loginBackoffBase = 1000
	loginBackoffMax  = 30 * 1000
)

var loginLockSteps = []int64{
	15 * 60 * 1000,
	30 * 60 * 1000,
	60 * 60 * 1000,
	2 * 60 * 60 * 1000,
	4 * 60 * 60 * 1000,
}

type loginFailEntry struct {
	count       int
	windowStart int64
	lastFailTs  int64
	lockedUntil int64
	lockLevel   int
}

type loginRateEntry struct {
	windowStart int64
	count       int
}

type loginGuard struct {
	mu           sync.Mutex
	accountFails map[string]*loginFailEntry
	ipFails      map[string]*loginFailEntry
	ipRate       map[string]*loginRateEntry
}

var guard = &loginGuard{
	accountFails: make(map[string]*loginFailEntry),
	ipFails:      make(map[string]*loginFailEntry),
	ipRate:       make(map[string]*loginRateEntry),
}

// clientIP 取 socket 对端地址，不信任 X-Forwarded-For（当前部署前无反向代理）。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return normalizeIP(host)
}

func normalizeIP(ip string) string {
	s := strings.TrimSpace(strings.ToLower(ip))
	if strings.HasPrefix(s, "::ffff:") {
		return strings.TrimPrefix(s, "::ffff:")
	}
	return s
}

func backoffMs(failCount int) int64 {
	if failCount <= 0 {
		return 0
	}
	v := int64(loginBackoffBase)
	for i := 1; i < failCount; i++ {
		v *= 2
		if v >= loginBackoffMax {
			return loginBackoffMax
		}
	}
	if v > loginBackoffMax {
		return loginBackoffMax
	}
	return v
}

func lockDurationMs(level int) int64 {
	idx := level
	if idx < 0 {
		idx = 0
	}
	if idx >= len(loginLockSteps) {
		idx = len(loginLockSteps) - 1
	}
	return loginLockSteps[idx]
}

func (g *loginGuard) touchFail(e *loginFailEntry, now int64) *loginFailEntry {
	if e == nil {
		return nil
	}
	if now-e.windowStart >= loginFailWindow {
		return nil // 窗口过期
	}
	if e.lockLevel > 0 && now-e.lastFailTs >= loginDecayMs {
		e.lockLevel = 0 // 无攻击衰减
	}
	return e
}

func (g *loginGuard) touchRate(e *loginRateEntry, now int64) *loginRateEntry {
	if e == nil {
		return nil
	}
	if now-e.windowStart >= loginRateWindow {
		return nil
	}
	return e
}

func (g *loginGuard) recordFailure(username, ip string) {
	now := time.Now().UnixMilli()

	if username != "" {
		e := g.touchFail(g.accountFails[username], now)
		if e == nil {
			e = &loginFailEntry{windowStart: now}
		}
		e.count++
		e.lastFailTs = now
		if e.count >= loginMaxFails {
			if e.lockLevel < len(loginLockSteps) {
				e.lockLevel++
			}
			e.lockedUntil = now + lockDurationMs(e.lockLevel-1)
			slog.Warn("auth_login_account_locked", "username", username, "ip", ip, "fails", e.count, "lockLevel", e.lockLevel)
		}
		g.accountFails[username] = e
	}

	ie := g.touchFail(g.ipFails[ip], now)
	if ie == nil {
		ie = &loginFailEntry{windowStart: now}
	}
	ie.count++
	ie.lastFailTs = now
	if ie.count >= loginMaxFails {
		if ie.lockLevel < len(loginLockSteps) {
			ie.lockLevel++
		}
		ie.lockedUntil = now + lockDurationMs(ie.lockLevel-1)
		slog.Warn("auth_login_ip_locked", "ip", ip, "fails", ie.count, "lockLevel", ie.lockLevel)
	}
	g.ipFails[ip] = ie
}

func (g *loginGuard) recordSuccess(username, ip string) {
	if username != "" {
		delete(g.accountFails, username)
	}
	delete(g.ipFails, ip)
}

// check 登录预检。返回 (blocked, retryAfterSec, message)。
func (g *loginGuard) check(username, ip string) (bool, int, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now().UnixMilli()

	if username != "" {
		if e := g.touchFail(g.accountFails[username], now); e != nil && e.lockedUntil > now {
			return true, int((e.lockedUntil-now+999)/1000), "账号已锁定，请稍后再试"
		}
	}
	if e := g.touchFail(g.ipFails[ip], now); e != nil && e.lockedUntil > now {
		return true, int((e.lockedUntil-now+999)/1000), "尝试次数过多，IP 已锁定，请稍后再试"
	}

	// 指数退避
	var backoffA, backoffB *loginFailEntry
	if username != "" {
		backoffA = g.touchFail(g.accountFails[username], now)
	}
	backoffB = g.touchFail(g.ipFails[ip], now)
	var lastFail, maxFails int64
	if backoffA != nil {
		if backoffA.lastFailTs > lastFail {
			lastFail = backoffA.lastFailTs
		}
		if int64(backoffA.count) > maxFails {
			maxFails = int64(backoffA.count)
		}
	}
	if backoffB != nil {
		if backoffB.lastFailTs > lastFail {
			lastFail = backoffB.lastFailTs
		}
		if int64(backoffB.count) > maxFails {
			maxFails = int64(backoffB.count)
		}
	}
	wait := backoffMs(int(maxFails))
	if lastFail > 0 && wait > 0 && now-lastFail < wait {
		return true, int((wait-(now-lastFail)+999)/1000), "尝试过于频繁，请稍后再试"
	}

	// IP 全局限流
	rate := g.touchRate(g.ipRate[ip], now)
	if rate == nil {
		rate = &loginRateEntry{windowStart: now}
	}
	rate.count++
	g.ipRate[ip] = rate
	if rate.count > loginRateMax {
		return true, int((rate.windowStart + loginRateWindow - now + 999) / 1000), "登录请求过于频繁，请稍后再试"
	}

	return false, 0, ""
}

func (g *loginGuard) cleanup() {
	now := time.Now().UnixMilli()
	maxLock := loginLockSteps[len(loginLockSteps)-1]
	g.mu.Lock()
	defer g.mu.Unlock()
	for k, e := range g.accountFails {
		if now-e.lastFailTs >= maxLock+loginFailWindow+loginDecayMs {
			delete(g.accountFails, k)
		}
	}
	for k, e := range g.ipFails {
		if now-e.lastFailTs >= maxLock+loginFailWindow+loginDecayMs {
			delete(g.ipFails, k)
		}
	}
	for k, e := range g.ipRate {
		if now-e.windowStart >= loginRateWindow {
			delete(g.ipRate, k)
		}
	}
}

func init() {
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			guard.cleanup()
		}
	}()
}

// sendBlocked 返回 429 + Retry-After。
func sendBlocked(w http.ResponseWriter, retryAfterSec int, message string) {
	if retryAfterSec < 1 {
		retryAfterSec = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSec))
	writeJSON(w, http.StatusTooManyRequests, map[string]interface{}{"error": message})
}
