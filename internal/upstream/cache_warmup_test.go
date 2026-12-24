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

// TestCacheWarmupPolicyNormalized 默认值补全 + 清单归一化 + 域精确键优先。
func TestCacheWarmupPolicyNormalized(t *testing.T) {
	p := CacheWarmupPolicy{Enabled: true, Models: []string{" CN:Hy4Flash-Free ", "hy4flash", "cn:hy4flash-free", ""}}.Normalized()
	if p.Anchor != DefaultCacheWarmAnchor {
		t.Errorf("anchor=%q want %q", p.Anchor, DefaultCacheWarmAnchor)
	}
	if p.Threshold != DefaultCacheWarmThreshold || p.WindowSeconds != DefaultCacheWarmWindowSeconds {
		t.Errorf("threshold=%d window=%d want %d/%d", p.Threshold, p.WindowSeconds, DefaultCacheWarmThreshold, DefaultCacheWarmWindowSeconds)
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
	// 空锚点必须回落默认：空串的 user 消息不落盘，预热会做成永远 0 命中的纯 system 串。
	if got := (CacheWarmupPolicy{Anchor: "  "}).Normalized().Anchor; got != DefaultCacheWarmAnchor {
		t.Errorf("空锚点应回落默认，got=%q", got)
	}
}

// TestApplyCacheWarmAnchor 锚点必须插在前导 system 块之后、字节级固定，且幂等。
func TestApplyCacheWarmAnchor(t *testing.T) {
	c := &Client{}
	// 策略未启用：原样返回（连解析都不做），且不产出预热计划。
	raw := []byte(`{"model":"hy4flash-free","prompt_cache_key":"k1","messages":[{"role":"system","content":"SYS"},{"role":"user","content":"hi"}]}`)
	if got, plan := c.applyCacheWarmAnchor(raw, "cn", "u1"); string(got) != string(raw) || plan != nil {
		t.Fatalf("未启用策略时必须零改动：%s plan=%v", got, plan)
	}

	c.SetCacheWarmupPolicy(&CacheWarmupPolicy{Enabled: true, Models: []string{"cn:hy4flash-free"}})
	out, plan := c.applyCacheWarmAnchor(raw, "cn", "u1")
	if plan != nil {
		t.Fatalf("未达阈值时不应产出预热计划：%+v", plan)
	}
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs, _ := obj["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("应插入一条锚点：%s", out)
	}
	anchor, _ := msgs[1].(map[string]any)
	if anchor["role"] != "user" || anchor["content"] != DefaultCacheWarmAnchor {
		t.Fatalf("锚点形态错误（必须 user 角色 + 固定非空内容）：%v", anchor)
	}
	if len(anchor) != 2 {
		t.Fatalf("锚点不得带任何逐请求变化的字段：%v", anchor)
	}

	// 幂等：已是同内容锚点时不再插第二条（重试/续写路径会重建 body）。
	again, _ := c.applyCacheWarmAnchor(out, "cn", "u1")
	var obj2 map[string]any
	if err := json.Unmarshal(again, &obj2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs2, _ := obj2["messages"].([]any)
	if len(msgs2) != 3 {
		t.Fatalf("重复注入会造出第二条锚点：%s", again)
	}

	// 无前导 system：没有可预热的前缀，不插锚点、不计数。
	noSys := []byte(`{"model":"hy4flash-free","messages":[{"role":"user","content":"hi"}]}`)
	if got, plan := c.applyCacheWarmAnchor(noSys, "cn", "u1"); string(got) != string(noSys) || plan != nil {
		t.Fatalf("无 system 时必须零改动：%s", got)
	}
	// 清单外模型：零改动。
	other := []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"system","content":"SYS"}]}`)
	if got, _ := c.applyCacheWarmAnchor(other, "cn", "u1"); string(got) != string(other) {
		t.Fatalf("清单外模型必须零改动：%s", got)
	}
	// 只有 system 的请求（无后续消息）：锚点追加在末尾，不得越界。
	sysOnly := []byte(`{"model":"hy4flash-free","prompt_cache_key":"k1","messages":[{"role":"system","content":"SYS"}]}`)
	outSys, _ := c.applyCacheWarmAnchor(sysOnly, "cn", "u1")
	var objSys map[string]any
	if err := json.Unmarshal(outSys, &objSys); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgsSys, _ := objSys["messages"].([]any)
	if len(msgsSys) != 2 {
		t.Fatalf("纯 system 请求应追加一条锚点：%s", outSys)
	}
	// system 块后紧跟 tool 结果：不插锚点（会打断 tool 配对，上游 400）。
	toolFirst := []byte(`{"model":"hy4flash-free","prompt_cache_key":"k1","messages":[{"role":"system","content":"SYS"},{"role":"tool","tool_call_id":"c1","content":"r"}]}`)
	if got, _ := c.applyCacheWarmAnchor(toolFirst, "cn", "u1"); string(got) != string(toolFirst) {
		t.Fatalf("system 后紧跟 tool 结果时必须零改动：%s", got)
	}
	// 出站没有 prompt_cache_key：上游不启用前缀缓存（实测同一 body 连发两次都 0 命中），
	// 插锚点与预热都是白烧——必须原样返回、不计数。
	noKey := []byte(`{"model":"hy4flash-free","messages":[{"role":"system","content":"SYS-NOKEY"},{"role":"user","content":"hi"}]}`)
	c.cacheWarmMu.Lock()
	before := len(c.cacheWarmHot)
	c.cacheWarmMu.Unlock()
	if got, plan := c.applyCacheWarmAnchor(noKey, "cn", "u1"); plan != nil || string(got) != string(noKey) {
		t.Fatalf("缺 prompt_cache_key 时必须零改动且不产出预热计划：%s plan=%v", got, plan)
	}
	c.cacheWarmMu.Lock()
	after := len(c.cacheWarmHot)
	c.cacheWarmMu.Unlock()
	if after != before {
		t.Fatalf("缺 key 的请求不应登记热度：before=%d after=%d", before, after)
	}
}

// TestPrepareBodyInjectsCacheKeyWithoutConversation 钉住注入契约：客户端不带任何
// 会话标识时，prepareBody 也必须注入 prompt_cache_key。
//
// 这是「缓存一直 0%、预热每轮未命中」的第一现场：上游只在请求带该字段时才启用
// 前缀缓存。实测（2026-12-12）同一 body 连发两次都不命中，补上该字段后第一条就命中。
func TestPrepareBodyInjectsCacheKeyWithoutConversation(t *testing.T) {
	c := &Client{}
	body := []byte(`{"model":"hy4flash-free","messages":[{"role":"system","content":"SYS"},{"role":"user","content":"hi"}]}`)
	out, _, _ := c.prepareBody(body, "cn", "uid-1", "", "", "")
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got, _ := obj["prompt_cache_key"].(string)
	if got == "" {
		t.Fatalf("无会话源（无 conversation_id / 无入参）时也必须注入 prompt_cache_key：%s", out)
	}
	if want := buildCacheKey("uid-1", ""); got != want {
		t.Fatalf("注入值应为 buildCacheKey(uid, \"\")：got=%q want=%q", got, want)
	}
	// 同账号同入参再跑一次：必须逐字相同（槽稳定，预热才有意义）。
	out2, _, _ := c.prepareBody(body, "cn", "uid-1", "", "", "")
	var obj2 map[string]any
	_ = json.Unmarshal(out2, &obj2)
	if k2, _ := obj2["prompt_cache_key"].(string); k2 != got {
		t.Fatalf("同一账号同一入参两次注入必须相同：%q vs %q", got, k2)
	}
}

// TestCacheWarmupBackoffAfterFailure 预热未确认命中后退避：不再每个请求都白烧 2 次预热。
func TestCacheWarmupBackoffAfterFailure(t *testing.T) {
	c := &Client{}
	c.SetCacheWarmupPolicy(&CacheWarmupPolicy{Enabled: true, Models: []string{"cn:hy4flash-free"}, Threshold: 1})
	raw := []byte(`{"model":"cn:hy4flash-free","prompt_cache_key":"k1","messages":[{"role":"system","content":"SYS"},{"role":"user","content":"hi"}]}`)

	plan := c.noteCacheWarmPreparedForTest(raw, "u1")
	if plan == nil {
		t.Fatal("阈值 1 时首次应产出预热计划")
	}
	c.finishCacheWarm(plan.acctKey)
	c.markCacheWarmFailed(plan.acctKey, 0)

	// 退避期内：即使前缀仍热、账号未预热，也不再产出计划。
	if again := c.noteCacheWarmPreparedForTest(raw, "u1"); again != nil {
		t.Fatal("退避期内不得再产出预热计划")
	}
	c.cacheWarmMu.Lock()
	acct := c.cacheWarmAcct[plan.acctKey]
	fails, until := acct.fails, acct.failUntil
	c.cacheWarmMu.Unlock()
	if fails != 1 || until.IsZero() {
		t.Fatalf("应记录一次失败并设置退避：fails=%d until=%v", fails, until)
	}

	// 退避到期：恢复尝试；成功后清零。
	c.cacheWarmMu.Lock()
	acct.failUntil = time.Now().Add(-time.Second)
	c.cacheWarmMu.Unlock()
	if again := c.noteCacheWarmPreparedForTest(raw, "u1"); again == nil {
		t.Fatal("退避到期后应恢复预热")
	}
	c.finishCacheWarm(plan.acctKey)
	c.markCacheWarmed(plan.acctKey)
	c.cacheWarmMu.Lock()
	fails, until = acct.fails, acct.failUntil
	c.cacheWarmMu.Unlock()
	if fails != 0 || !until.IsZero() {
		t.Fatalf("成功后应清零退避：fails=%d until=%v", fails, until)
	}
}

// noteCacheWarmPreparedForTest 走一次真实的 applyCacheWarmAnchor，取出预热计划。
func (c *Client) noteCacheWarmPreparedForTest(raw []byte, uid string) *cacheWarmPlan {
	_, plan := c.applyCacheWarmAnchor(raw, "cn", uid)
	return plan
}

// TestCacheWarmupHotSharedAcrossAccounts 热度跨账号共享：A 号预热过之后，B 号
// 第一次路由到同一模型 + 同一 system 前缀就应直接产出预热计划。
func TestCacheWarmupHotSharedAcrossAccounts(t *testing.T) {
	c := &Client{}
	c.SetCacheWarmupPolicy(&CacheWarmupPolicy{Enabled: true, Models: []string{"cn:hy4flash-free"}, Threshold: 2})
	raw := []byte(`{"model":"cn:hy4flash-free","prompt_cache_key":"k1","messages":[{"role":"system","content":"SYS"},{"role":"user","content":"hi"}]}`)

	if _, plan := c.applyCacheWarmAnchor(raw, "cn", "uA"); plan != nil {
		t.Fatal("第 1 次出现（未达阈值）不应预热")
	}
	// A 号第 2 次：达阈值 → A 需要预热。
	_, planA := c.applyCacheWarmAnchor(raw, "cn", "uA")
	if planA == nil {
		t.Fatal("A 号达阈值后应产出预热计划")
	}
	// 模拟 A 号预热完成。
	c.finishCacheWarm(planA.acctKey)
	c.markCacheWarmed(planA.acctKey)

	// A 号再出现：不重复预热。
	if _, plan := c.applyCacheWarmAnchor(raw, "cn", "uA"); plan != nil {
		t.Fatal("已预热的账号不应重复预热")
	}
	// B 号第一次出现：热度是跨账号的（count 已 ≥2），B 自己没预热过 → 直接预热。
	_, planB := c.applyCacheWarmAnchor(raw, "cn", "uB")
	if planB == nil {
		t.Fatal("B 号应继承 A 号的热度并直接触发预热")
	}
	if planB.prefix.model != "hy4flash-free" || len(planB.prefix.systemMsgs) != 1 {
		t.Fatalf("预热前缀不对：%+v", planB.prefix)
	}
	c.finishCacheWarm(planB.acctKey)

	// system 内容变化 → 新哈希 → 计数归零，B 也不再立刻预热。
	changed := []byte(`{"model":"cn:hy4flash-free","prompt_cache_key":"k1","messages":[{"role":"system","content":"SYS2"},{"role":"user","content":"hi"}]}`)
	if _, plan := c.applyCacheWarmAnchor(changed, "cn", "uB"); plan != nil {
		t.Fatal("system 变化后计数应归零，不应立刻预热")
	}
}

// TestBuildCacheWarmBody 预热串形态：system 块 + 锚点、max_tokens=1、关思考按模型分流。
func TestBuildCacheWarmBody(t *testing.T) {
	c := &Client{}
	c.SetEffortPolicy(&EffortPolicy{NoThinkModels: []string{"cn:hy4flash-free"}})
	prefix := cacheWarmPrefix{
		model:      "hy4flash-free",
		realm:      "cn",
		systemMsgs: []any{map[string]any{"role": "system", "content": "SYS"}},
		anchorMsg:  map[string]any{"role": "user", "content": DefaultCacheWarmAnchor},
		cacheKey:   "k-1",
	}
	raw, err := c.buildCacheWarmBody(prefix)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs, _ := obj["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("预热串必须是 system 块 + 锚点：%s", raw)
	}
	if last, _ := msgs[1].(map[string]any); last["role"] != "user" {
		t.Fatalf("预热串必须以 user 消息结尾（否则不落盘）：%s", raw)
	}
	if v, _ := obj["max_tokens"].(float64); v != 1 {
		t.Errorf("max_tokens=%v want 1", obj["max_tokens"])
	}
	if obj["reasoning_effort"] != EffortNoThink {
		t.Errorf("清单内模型应写 no_think：%s", raw)
	}
	if _, ok := obj["thinking"]; ok {
		t.Errorf("no_think 形态不得残留 thinking：%s", raw)
	}
	if obj["prompt_cache_key"] != "k-1" {
		t.Errorf("预热必须沿用同一缓存槽：%s", raw)
	}

	// 清单外模型（deepseek 口径）：off，不可混用 no_think（上游会 400）。
	prefix.model = "deepseek-v4.1-flash"
	raw, err = c.buildCacheWarmBody(prefix)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	obj = map[string]any{}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if obj["reasoning_effort"] != EffortOff {
		t.Errorf("清单外模型应写 off：%s", raw)
	}
	// GPT 系：max_tokens 下限 16（<16 上游一律 400 code=11133）。
	prefix.model = "gpt-5.4"
	raw, _ = c.buildCacheWarmBody(prefix)
	obj = map[string]any{}
	_ = json.Unmarshal(raw, &obj)
	if v, _ := obj["max_tokens"].(float64); v != gptMinMaxTokens {
		t.Errorf("GPT 系预热 max_tokens=%v want %d", obj["max_tokens"], gptMinMaxTokens)
	}
}

func TestWarmupHitTokens(t *testing.T) {
	raw := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":13312,\"prompt_cache_hit_tokens\":13184}}\n\n" +
		"data: [DONE]\n\n")
	hit, ok := warmupHitTokens(raw)
	if !ok || hit != 13184 {
		t.Fatalf("hit=%d ok=%v want 13184/true", hit, ok)
	}
	if _, ok := warmupHitTokens([]byte("data: {\"choices\":[]}\n\n")); ok {
		t.Fatal("无 usage 帧时不得报命中")
	}
}

// TestCacheWarmupPrewarmsBeforeSend 端到端：冷号上先发预热串（system+锚点）再发
// 真实请求（system+锚点+真实消息）；预热成功后同账号不再预热，换号则继承热度再预热。
func TestCacheWarmupPrewarmsBeforeSend(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	c := testClient(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		// 预热串第 2 次确认命中；真实请求由调用方自己读流。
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
	c.SetCacheWarmupPolicy(&CacheWarmupPolicy{
		Enabled: true, Models: []string{"cn:hy4flash-free"}, Threshold: 1, WindowSeconds: 60,
	})
	body := []byte(`{"model":"cn:hy4flash-free","messages":[{"role":"system","content":"SYS"},{"role":"user","content":"hi"}]}`)

	send := func(uid string) {
		t.Helper()
		a := &auth.Auth{AccessToken: "at", UID: uid}
		rc, status, _, err := c.ChatStreamContext(context.Background(), a, body, "", ChatMeta{}, nil)
		if err != nil || status != 200 || rc == nil {
			t.Fatalf("chat: status=%d err=%v", status, err)
		}
		_, _ = io.ReadAll(rc)
		rc.Close()
	}

	send("uA")
	mu.Lock()
	first := append([]string(nil), bodies...)
	mu.Unlock()
	if len(first) != 3 {
		t.Fatalf("冷号应先发 2 次预热再发真实请求，实际 %d 次：%v", len(first), first)
	}
	for i := 0; i < 2; i++ {
		var warm map[string]any
		if err := json.Unmarshal([]byte(first[i]), &warm); err != nil {
			t.Fatalf("预热 body 解析失败: %v (%s)", err, first[i])
		}
		msgs, _ := warm["messages"].([]any)
		if len(msgs) != 2 {
			t.Fatalf("预热串应为 system + 锚点：%s", first[i])
		}
		if warm["reasoning_effort"] != EffortNoThink {
			t.Errorf("预热必须关思考（no_think）：%s", first[i])
		}
		if v, _ := warm["max_tokens"].(float64); v != 1 {
			t.Errorf("预热 max_tokens=%v want 1", warm["max_tokens"])
		}
	}
	var real map[string]any
	if err := json.Unmarshal([]byte(first[2]), &real); err != nil {
		t.Fatalf("真实 body 解析失败: %v (%s)", err, first[2])
	}
	realMsgs, _ := real["messages"].([]any)
	if len(realMsgs) != 3 {
		t.Fatalf("真实请求应为 system + 锚点 + 真实消息：%s", first[2])
	}

	// 同账号再发：已预热，不再插预热请求。
	send("uA")
	mu.Lock()
	afterSame := len(bodies)
	mu.Unlock()
	if afterSame != 4 {
		t.Fatalf("已预热账号不应重复预热，实际累计请求数 %d", afterSame)
	}

	// 换号：热度跨账号共享 → B 直接先预热再发真实请求。
	send("uB")
	mu.Lock()
	total := len(bodies)
	mu.Unlock()
	if total != 7 {
		t.Fatalf("换号应继承热度并先预热（+3 次），实际累计 %d", total)
	}
}

// TestCacheWarmupSkipsOnHit 本次已命中 → 标记已预热，兜底路径不再发预热。
func TestCacheWarmupSkipsOnHit(t *testing.T) {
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
	c.SetCacheWarmupPolicy(&CacheWarmupPolicy{Enabled: true, Models: []string{"cn:hy4flash-free"}, Threshold: 1})
	a := &auth.Auth{AccessToken: "at", UID: "u1"}
	body := []byte(`{"model":"cn:hy4flash-free","messages":[{"role":"system","content":"SYS"},{"role":"user","content":"hi"}]}`)
	_, _, _, plan := c.prepareBodyWithWarm(body, "cn", "u1", "conv", "", "")
	if plan == nil {
		t.Fatal("阈值 1 时首次就应产出预热计划")
	}
	c.finishCacheWarm(plan.acctKey)
	c.NoteCacheWarmupOutcome(a, "cn", "cn:hy4flash-free", ChatMeta{}, 13184, true)
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("已命中时不得预热，实际发出 %d 次", calls)
	}
	c.cacheWarmMu.Lock()
	prewarmed := c.cacheWarmAcct[plan.acctKey].prewarmed
	c.cacheWarmMu.Unlock()
	if !prewarmed {
		t.Fatal("hit>0 应把该账号标记为已预热")
	}
}

func warmItoa(v int) string {
	if v == 0 {
		return "0"
	}
	digits := ""
	for v > 0 {
		digits = string(rune('0'+v%10)) + digits
		v /= 10
	}
	return digits
}
