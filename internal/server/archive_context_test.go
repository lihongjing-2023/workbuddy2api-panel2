package server

import (
	"encoding/json"
	"strings"
	"testing"
)

// archiveContext 是「请求事件日志」展开上下文的数据源。四条钉：只取上下文字段、
// 超限丢最旧而不是截成半截 JSON、单条超大压成截断串、脏 body 不产出。
func TestArchiveContextExtractsOnlyConversation(t *testing.T) {
	body := []byte(`{"model":"deepseek-v4.1-flash","temperature":0.7,
		"tools":[{"type":"function","function":{"name":"x","parameters":{"a":1}}}],
		"system":"你是助手","messages":[{"role":"user","content":"你好"}]}`)
	raw := archiveContext(body, 0)
	if raw == nil {
		t.Fatal("合法请求体应产出上下文")
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("输出必须是合法 JSON: %v (%s)", err, raw)
	}
	if got["system"] != "你是助手" {
		t.Errorf("system 丢失: %v", got["system"])
	}
	if msgs, _ := got["messages"].([]any); len(msgs) != 1 {
		t.Errorf("messages 应保留 1 条，得到 %v", got["messages"])
	}
	// tools 与采样参数不属于上下文：带上它们只会挤掉真正要看的内容。
	if _, ok := got["tools"]; ok {
		t.Error("不该带 tools（体积大且与上下文无关）")
	}
	if _, ok := got["temperature"]; ok {
		t.Error("不该带采样参数")
	}
}

// 超预算时丢最旧的轮次，最近的对话必须留着，且输出仍是合法 JSON。
func TestArchiveContextDropsOldestWhenTooLarge(t *testing.T) {
	// 单条按预算等比放大（20 条整体必须超预算）：写死字节数的话，预算一调大这条钉
	// 就失效——预算从 16KB 抬到 256KB 时，20×4096≈82KB 不再超限，收敛分支不触发，
	// n 会等于 20。
	const budget = 64 << 10
	big := strings.Repeat("x", budget/8)
	var msgs []string
	for i := 0; i < 20; i++ {
		msgs = append(msgs, `{"role":"user","content":"`+big+`"}`)
	}
	body := []byte(`{"messages":[` + strings.Join(msgs, ",") + `]}`)
	raw := archiveContext(body, budget)
	if len(raw) > budget {
		t.Fatalf("超出上限 %d: %d", budget, len(raw))
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("收敛后仍须是合法 JSON: %v", err)
	}
	if n := len(got["messages"].([]any)); n == 0 || n >= 20 {
		t.Fatalf("应保留最近若干条（1..19），得到 %d", n)
	}
}

// 单条就超预算（贴了一大段代码）：content 压成截断串并标出来，不能返回半截 JSON。
func TestArchiveContextTruncatesSingleHugeMessage(t *testing.T) {
	const budget = 64 << 10
	huge := strings.Repeat("y", budget*2)
	raw := archiveContext([]byte(`{"messages":[{"role":"user","content":"`+huge+`"}]}`), budget)
	var got struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("截断后必须是合法 JSON: %v", err)
	}
	if len(got.Messages) != 1 || !strings.HasSuffix(got.Messages[0].Content, "（超长已截断）") {
		t.Fatalf("应保留一条并标记截断，得到 %+v", got.Messages)
	}
}

// 出图/embedding 的 prompt 也属于上下文；脏 body 一律不产出（宁缺勿烂）。
func TestArchiveContextPromptAndJunk(t *testing.T) {
	const budget = 64 << 10
	var got map[string]any
	if err := json.Unmarshal(archiveContext([]byte(`{"prompt":"一只猫"}`), budget), &got); err != nil {
		t.Fatalf("prompt 形态应可解析: %v", err)
	}
	if got["prompt"] != "一只猫" {
		t.Errorf("prompt 丢失: %v", got["prompt"])
	}
	// 只有超长 system、没有 messages：同样要收到预算内（否则单事件能撑到几 MB）。
	if raw := archiveContext([]byte(`{"system":"`+strings.Repeat("z", budget*2)+`"}`), budget); len(raw) > budget {
		t.Errorf("超长 system 未收敛: %d 字节", len(raw))
	}
	for _, junk := range []string{"", "not json", "{}"} {
		if raw := archiveContext([]byte(junk), budget); raw != nil {
			t.Errorf("%q 不该产出上下文，得到 %s", junk, raw)
		}
	}
}

// 预算由 logging.request_archive_context_max_kb 决定：夹取必须钉住，
// 否则一个手滑的大数就能让 100 条事件把内存撑爆（reqlog.recentLimit=100）。
func TestArchiveContextLimitClamps(t *testing.T) {
	cases := []struct {
		name string
		kb   int
		want int
	}{
		{"未配置回落缺省", 0, contextMaxBytes},
		{"负值同样回落缺省", -5, contextMaxBytes},
		{"低于下限夹到 4KB", 1, contextMaxBytesFloor},
		{"区间内原样换算", 128, 128 << 10},
		{"缺省值本身", 256, 256 << 10},
		{"高于上限夹到 1MB", 4096, contextMaxBytesCeil},
	}
	for _, c := range cases {
		if got := archiveContextLimit(c.kb); got != c.want {
			t.Errorf("%s: archiveContextLimit(%d)=%d want %d", c.name, c.kb, got, c.want)
		}
	}
}

// 预算真的会影响收敛结果：同一个 body 在小预算下必须丢轮次、大预算下必须全留。
// 这条钉的是「配置项确实接到了 archiveContext」，不是常量摆设。
func TestArchiveContextRespectsConfiguredBudget(t *testing.T) {
	// 造一份约 40KB 的 system 头：正是 16KB 预算下会被整条丢掉的那种形态。
	head := strings.Repeat("h", 40<<10)
	body := []byte(`{"messages":[{"role":"system","content":"` + head + `"},{"role":"user","content":"hi"}]}`)

	var small map[string]any
	if err := json.Unmarshal(archiveContext(body, 16<<10), &small); err != nil {
		t.Fatalf("小预算输出须是合法 JSON: %v", err)
	}
	// 16KB 下 system 必然超预算 → 被「丢最旧一轮」丢掉，只剩 user。
	if msgs, _ := small["messages"].([]any); len(msgs) != 1 {
		t.Fatalf("16KB 预算应只剩 1 条（system 被丢），得到 %d 条", len(msgs))
	}

	var large map[string]any
	if err := json.Unmarshal(archiveContext(body, 256<<10), &large); err != nil {
		t.Fatalf("大预算输出须是合法 JSON: %v", err)
	}
	msgs, _ := large["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("256KB 预算应完整保留 2 条，得到 %d 条", len(msgs))
	}
	first, _ := msgs[0].(map[string]any)
	if role, _ := first["role"].(string); role != "system" {
		t.Fatalf("大预算下首条应是 system，得到 %q", role)
	}
}
