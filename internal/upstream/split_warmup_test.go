package upstream

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

func splitWarmBody(anchor string) []byte {
	return []byte(`{"model":"cn:hy4flash-free","prompt_cache_key":"k-1","messages":[` +
		`{"role":"system","content":"FIXED PREFIX"},` +
		`{"role":"user","content":"` + anchor + `"},` +
		`{"role":"user","content":"动态段"}]}`)
}

// 策略归一化：锚点/阈值/窗口回落默认，清单小写去重。
func TestSplitWarmupPolicyNormalized(t *testing.T) {
	p := SplitWarmupPolicy{Enabled: true, Models: []string{" CN:Hy4Flash-Free ", "hy4flash", "cn:hy4flash-free", ""}}.Normalized()
	if p.Anchor != DefaultCacheWarmAnchor || p.Threshold != DefaultSplitWarmThreshold ||
		p.WindowSeconds != DefaultSplitWarmWindowSeconds {
		t.Fatalf("默认值补全错误：%+v", p)
	}
	if len(p.Models) != 2 || p.Models[0] != "cn:hy4flash-free" || p.Models[1] != "hy4flash" {
		t.Fatalf("清单归一化失败：%v", p.Models)
	}
	if !p.AppliesTo("cn", "hy4flash-free") || !p.AppliesTo("global", "hy4flash") {
		t.Error("清单命中判定错误")
	}
	if p.AppliesTo("global", "hy4flash-free") {
		t.Error("cn: 精确键不应在 global 域生效")
	}
	if (SplitWarmupPolicy{Enabled: true}).AppliesTo("cn", "hy4flash-free") {
		t.Error("空清单不得命中（预热必须显式 opt-in）")
	}
}

// 只有「前导 system 块 + 紧随其后的固定锚点」才产出预热计划；其余形态一律不预热。
func TestPlanSplitWarmRequiresAnchor(t *testing.T) {
	c := &Client{}
	c.SetSplitWarmupPolicy(&SplitWarmupPolicy{Enabled: true, Models: []string{"cn:hy4flash-free"}, Threshold: 1})

	if plan := c.planSplitWarm(splitWarmBody(DefaultCacheWarmAnchor), "cn", "u1"); plan == nil {
		t.Fatal("带锚点的拆分前缀应产出预热计划（阈值 1）")
	}
	// 锚点内容对不上（拆分没插锚点 / 用了别的锚点）→ 不预热。
	if plan := c.planSplitWarm(splitWarmBody("别的内容"), "cn", "u1"); plan != nil {
		t.Fatal("锚点对不上时不得预热")
	}
	// 无前导 system → 不预热。
	noSys := []byte(`{"model":"cn:hy4flash-free","messages":[{"role":"user","content":"start"}]}`)
	if plan := c.planSplitWarm(noSys, "cn", "u1"); plan != nil {
		t.Fatal("无前导 system 时不得预热")
	}
	// 清单外模型 → 不预热（模型取自出站 body，不是入参）。
	other := []byte(`{"model":"cn:other-model","messages":[` +
		`{"role":"system","content":"FIXED PREFIX"},` +
		`{"role":"user","content":"` + DefaultCacheWarmAnchor + `"}]}`)
	if plan := c.planSplitWarm(other, "cn", "u1"); plan != nil {
		t.Fatal("清单外模型不得预热")
	}
	// 策略关闭 → 不预热（连解析都不必）。
	off := &Client{}
	if plan := off.planSplitWarm(splitWarmBody(DefaultCacheWarmAnchor), "cn", "u1"); plan != nil {
		t.Fatal("未启用策略时不得预热")
	}
}

// 通用预热已覆盖该模型时不重复预热（拆分后的前缀就是它的前导 system 块）。
func TestPlanSplitWarmSkipsWhenCacheWarmupCovers(t *testing.T) {
	c := &Client{}
	c.SetCacheWarmupPolicy(&CacheWarmupPolicy{Enabled: true, Models: []string{"cn:hy4flash-free"}})
	c.SetSplitWarmupPolicy(&SplitWarmupPolicy{Enabled: true, Models: []string{"cn:hy4flash-free"}, Threshold: 1})
	if plan := c.planSplitWarm(splitWarmBody(DefaultCacheWarmAnchor), "cn", "u1"); plan != nil {
		t.Fatal("cache_warmup 已覆盖时不得重复预热")
	}
}

// 热度跨账号共享：达阈后本账号未预热即产出计划，已预热/在途不再重复。
func TestSplitWarmHotAndAccountState(t *testing.T) {
	c := &Client{}
	c.SetSplitWarmupPolicy(&SplitWarmupPolicy{Enabled: true, Models: []string{"cn:hy4flash-free"}, Threshold: 2})
	raw := splitWarmBody(DefaultCacheWarmAnchor)

	if plan := c.planSplitWarm(raw, "cn", "uA"); plan != nil {
		t.Fatal("第 1 次出现（未达阈值）不应预热")
	}
	planA := c.planSplitWarm(raw, "cn", "uA")
	if planA == nil {
		t.Fatal("达阈值后应产出预热计划")
	}
	c.finishSplitWarm(planA.acctKey)
	c.markSplitWarmed(planA.acctKey)

	// A 已预热：不再重复。
	if plan := c.planSplitWarm(raw, "cn", "uA"); plan != nil {
		t.Fatal("已预热账号不应重复预热")
	}
	// B 号继承热度（跨账号共享），自己没预热过 → 直接预热。
	planB := c.planSplitWarm(raw, "cn", "uB")
	if planB == nil {
		t.Fatal("B 号应继承热度并触发预热")
	}
	c.finishSplitWarm(planB.acctKey)
	if planB.prefix.model != "hy4flash-free" || len(planB.prefix.systemMsgs) != 1 {
		t.Fatalf("预热前缀不对：%+v", planB.prefix)
	}
	if planB.prefix.cacheKey != "k-1" {
		t.Fatalf("预热必须沿用同一缓存槽：%q", planB.prefix.cacheKey)
	}
}

// 端到端：冷号先发 2 次预热串（system 块 + 锚点）再发真实请求；预热串不得被改写。
func TestSplitWarmPrewarmsBeforeSend(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	c := testClient(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		hit := 0
		if len(bodies) == 2 {
			hit = 13184
		}
		mu.Unlock()
		sse := "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n" +
			"data: {\"usage\":{\"prompt_tokens\":13312,\"prompt_cache_hit_tokens\":" + warmItoa(hit) + "}}\n\n" +
			"data: [DONE]\n\n"
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}, nil
	})
	c.SetEffortPolicy(&EffortPolicy{NoThinkModels: []string{"cn:hy4flash-free"}})
	c.SetSplitWarmupPolicy(&SplitWarmupPolicy{
		Enabled: true, Models: []string{"cn:hy4flash-free"}, Threshold: 1, WindowSeconds: 60,
	})

	a := &auth.Auth{AccessToken: "at", UID: "uA"}
	rc, status, _, err := c.ChatStreamContext(context.Background(), a, splitWarmBody(DefaultCacheWarmAnchor), "", ChatMeta{}, nil)
	if err != nil || status != 200 || rc == nil {
		t.Fatalf("chat: status=%d err=%v", status, err)
	}
	_, _ = io.ReadAll(rc)
	rc.Close()

	mu.Lock()
	got := append([]string(nil), bodies...)
	mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("冷号应先发 2 次预热再发真实请求，实际 %d 次：%v", len(got), got)
	}
	for i := 0; i < 2; i++ {
		var warm map[string]any
		if err := json.Unmarshal([]byte(got[i]), &warm); err != nil {
			t.Fatalf("预热 body 解析失败: %v (%s)", err, got[i])
		}
		msgs, _ := warm["messages"].([]any)
		if len(msgs) != 2 {
			t.Fatalf("预热串应为 system + 锚点：%s", got[i])
		}
		if warm["max_tokens"] != float64(1) {
			t.Errorf("预热 max_tokens=%v want 1", warm["max_tokens"])
		}
		if warm["prompt_cache_key"] != "k-1" {
			t.Errorf("预热必须沿用同一缓存槽：%v", warm["prompt_cache_key"])
		}
	}
	// 真实请求不得被预热路径改动。
	var real map[string]any
	if err := json.Unmarshal([]byte(got[2]), &real); err != nil {
		t.Fatalf("真实 body 解析失败: %v", err)
	}
	msgs, _ := real["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("真实请求应为 system + 锚点 + 动态段：%s", got[2])
	}
}

// 兜底：本次 hit=0 且前缀已热、本账号未预热 → 异步补一次预热。
func TestSplitWarmOutcomeFallback(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	c := testClient(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
		}, nil
	})
	c.SetSplitWarmupPolicy(&SplitWarmupPolicy{Enabled: true, Models: []string{"cn:hy4flash-free"}, Threshold: 1})
	plan := c.planSplitWarm(splitWarmBody(DefaultCacheWarmAnchor), "cn", "u1")
	if plan == nil {
		t.Fatal("阈值 1 时首次就应产出预热计划")
	}
	c.finishSplitWarm(plan.acctKey) // 模拟出站前预热失败/被跳过（未标记已预热）

	a := &auth.Auth{AccessToken: "at", UID: "u1"}
	c.NoteSplitWarmOutcome(a, "cn", "cn:hy4flash-free", ChatMeta{}, 0, true)
	// 异步补预热：轮询等它发出去（最多 2s）。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := calls
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls == 0 {
		t.Fatal("hit=0 且前缀已热时应异步补一次预热")
	}
}

// 本次已命中 → 标记已预热，兜底路径不再发预热。
func TestSplitWarmOutcomeSkipsOnHit(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	c := testClient(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
		}, nil
	})
	c.SetSplitWarmupPolicy(&SplitWarmupPolicy{Enabled: true, Models: []string{"cn:hy4flash-free"}, Threshold: 1})
	plan := c.planSplitWarm(splitWarmBody(DefaultCacheWarmAnchor), "cn", "u1")
	if plan == nil {
		t.Fatal("应产出预热计划")
	}
	c.finishSplitWarm(plan.acctKey)
	a := &auth.Auth{AccessToken: "at", UID: "u1"}
	c.NoteSplitWarmOutcome(a, "cn", "cn:hy4flash-free", ChatMeta{}, 13184, true)
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("已命中时不得预热，实际发出 %d 次", calls)
	}
	c.splitWarmMu.Lock()
	prewarmed := c.splitWarmAcct[plan.acctKey].prewarmed
	c.splitWarmMu.Unlock()
	if !prewarmed {
		t.Fatal("hit>0 应把该账号标记为已预热")
	}
}
