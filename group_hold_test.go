package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// holdAndRetry 测试: 全员冷却时, 服务端代等冷却恢复后再服务 (2026-12-16)
// 背景: 实测 ZCode 对 503 不重试、对 429 直接停下 —— 两种终态码都会让客户端失败。
// 改为网关代等: 全员冷却时 hold 请求, 每轮重选成员, 冷却到期即恢复服务; 有界(45s)超时才 429。

// echoBackend 200 + body "echo"
func echoHoldBackend() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("echo"))
	}))
}

// TestHold_CooldownThenServe 成员冷却中 → 请求应等服务端代等, 冷却到期后成功返回 200
func TestHold_CooldownThenServe(t *testing.T) {
	backend := echoHoldBackend()
	defer backend.Close()

	ks := newKeyStore()
	ks.configs["m1"] = KeyConfig{Key: "sk-1", Header: "Authorization"}
	ks.groups = map[string]GroupConfig{
		"pool": {Members: []string{"m1"}, OnStatus: []int{402, 429, 502, 503}, Cooldown: "1m"},
	}
	ks.groupMgr.updateGroups(ks.groups)
	// m1 进入 700ms 冷却(模拟刚失败过)
	ks.groupMgr.markCooldownWithDuration("m1", "pool", 429, 700*time.Millisecond)

	stats := newStatsCollector()
	us := newUsageStats()
	if settingsMgr == nil {
		settingsMgr = newSettingsManager()
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleGroupRoute(w, r, ks, stats, us, "pool", backend.URL+"/v1/test")
	}))
	defer proxy.Close()

	start := time.Now()
	resp, err := http.Get(proxy.URL + "/g/pool/" + backend.URL + "/v1/test")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("冷却恢复后应 200, got %d", resp.StatusCode)
	}
	if elapsed < 500*time.Millisecond {
		t.Errorf("应等待冷却恢复(≥500ms), 实际 %v", elapsed)
	}
	if elapsed > 10*time.Second {
		t.Errorf("等待过长: %v", elapsed)
	}
	// m1 应已成功并清除冷却
	if ks.groupMgr.memberStatus("m1").IsCooling {
		t.Error("成功服务后冷却应被清除")
	}
}

// TestHold_AllPermanentDisabled_Immediate429 全员被管理员禁用(永久, 无冷却可等) → 立刻 429, 不挂起
func TestHold_AllPermanentDisabled_Immediate429(t *testing.T) {
	backend := echoHoldBackend()
	defer backend.Close()

	ks := newKeyStore()
	ks.configs["m1"] = KeyConfig{Key: "sk-1", Header: "Authorization", Disabled: true}
	ks.groups = map[string]GroupConfig{
		"pool": {Members: []string{"m1"}, OnStatus: []int{402, 429, 502, 503}, Cooldown: "1m"},
	}
	ks.groupMgr.updateGroups(ks.groups)

	stats := newStatsCollector()
	us := newUsageStats()
	if settingsMgr == nil {
		settingsMgr = newSettingsManager()
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleGroupRoute(w, r, ks, stats, us, "pool", backend.URL+"/v1/test")
	}))
	defer proxy.Close()

	start := time.Now()
	resp, err := http.Get(proxy.URL + "/g/pool/" + backend.URL + "/v1/test")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	elapsed := time.Since(start)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("全员永久禁用应 429, got %d", resp.StatusCode)
	}
	if elapsed > 2*time.Second {
		t.Errorf("永久禁用应立即返回(无冷却可等), 耗时 %v", elapsed)
	}
}

// TestHold_TimeoutReturns429 成员冷却时间超过服务端代等上限 → 等满上限后 429 + Retry-After
func TestHold_TimeoutReturns429(t *testing.T) {
	oldMax := unavailableMaxHold
	unavailableMaxHold = 300 * time.Millisecond
	defer func() { unavailableMaxHold = oldMax }()

	backend := echoHoldBackend()
	defer backend.Close()

	ks := newKeyStore()
	ks.configs["m1"] = KeyConfig{Key: "sk-1", Header: "Authorization"}
	// 5 分钟冷却(模拟额度满), 远超代等上限
	ks.groups = map[string]GroupConfig{
		"pool": {Members: []string{"m1"}, OnStatus: []int{402, 429, 502, 503}, Cooldown: "1m"},
	}
	ks.groupMgr.updateGroups(ks.groups)
	ks.groupMgr.markCooldownWithDuration("m1", "pool", 429, 5*time.Minute)

	stats := newStatsCollector()
	us := newUsageStats()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleGroupRoute(w, r, ks, stats, us, "pool", backend.URL+"/v1/test")
	}))
	defer proxy.Close()

	start := time.Now()
	resp, err := http.Get(proxy.URL + "/g/pool/" + backend.URL + "/v1/test")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("冷却超过代等上限应返回 429, got %d", resp.StatusCode)
	}
	if elapsed < 250*time.Millisecond {
		t.Errorf("应等待代等上限(300ms)后才返回, 实际 %v", elapsed)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Error("应带 Retry-After")
	}
}

// TestHold_BudgetExhausted_AccurateRetryAfter 代等预算耗尽时, Retry-After 应为
// 到最近冷却到期的准确秒数(而非写死的 30) —— 让会等待的客户端在正确的时间点回来。
func TestHold_BudgetExhausted_AccurateRetryAfter(t *testing.T) {
	oldMax := unavailableMaxHold
	unavailableMaxHold = 200 * time.Millisecond
	defer func() { unavailableMaxHold = oldMax }()

	backend := echoHoldBackend()
	defer backend.Close()

	ks := newKeyStore()
	ks.configs["m1"] = KeyConfig{Key: "sk-1", Header: "Authorization"}
	// 4 分钟冷却: 超出代等预算, 但 Retry-After 应给出准确值
	ks.groups = map[string]GroupConfig{
		"pool": {Members: []string{"m1"}, OnStatus: []int{402, 429, 502, 503}, Cooldown: "1m"},
	}
	ks.groupMgr.updateGroups(ks.groups)
	ks.groupMgr.markCooldownWithDuration("m1", "pool", 429, 4*time.Minute)

	stats := newStatsCollector()
	us := newUsageStats()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleGroupRoute(w, r, ks, stats, us, "pool", backend.URL+"/v1/test")
	}))
	defer proxy.Close()

	resp, err := http.Get(proxy.URL + "/g/pool/" + backend.URL + "/v1/test")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("应返回 429, got %d", resp.StatusCode)
	}
	ra := resp.Header.Get("Retry-After")
	sec, err := strconv.Atoi(ra)
	if err != nil {
		t.Fatalf("Retry-After 应为数字, got %q: %v", ra, err)
	}
	// 冷却 4 分钟, 扣除测试耗时, Retry-After 应在 3~4.5 分钟之间
	if sec < 180 || sec > 270 {
		t.Errorf("Retry-After 应准确反映剩余冷却(约 200~260s), got %ds", sec)
	}
}
