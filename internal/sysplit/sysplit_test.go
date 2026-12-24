package sysplit

import (
	"encoding/json"
	"strings"
	"testing"
)

func bodyWith(system string, rest ...map[string]any) []byte {
	msgs := []any{map[string]any{"role": "system", "content": system}}
	for _, m := range rest {
		msgs = append(msgs, m)
	}
	raw, _ := json.Marshal(map[string]any{"model": "hy4flash-free", "messages": msgs})
	return raw
}

func decode(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var obj struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return obj.Messages
}

// 显式前缀：拆成 system(前缀) + 锚点 + 原其余消息 + 末尾 user(动态段)，一个字符都不丢。
func TestSplitExplicitPrefix(t *testing.T) {
	const prefix = "STATIC RULES\n"
	const tail = "对话节奏：对方最后一条消息在 31 秒前。\n{\"profile\":{\"preferredName\":\"James\"}}"
	s := New(Policy{Enabled: true, Prefix: prefix})
	raw := bodyWith(prefix+tail,
		map[string]any{"role": "user", "content": "hi"},
		map[string]any{"role": "assistant", "content": "yo"},
	)
	out, ok := s.Split(raw, "cn", "hy4flash-free")
	if !ok {
		t.Fatal("应当拆分")
	}
	msgs := decode(t, out)
	if len(msgs) != 5 {
		t.Fatalf("want 5 条（system+锚点+2 原消息+末尾 user），got %d: %v", len(msgs), msgs)
	}
	if msgs[0]["role"] != "system" || msgs[0]["content"] != prefix {
		t.Fatalf("首条应为固定前缀 system：%v", msgs[0])
	}
	if msgs[1]["role"] != "user" || msgs[1]["content"] != DefaultAnchor {
		t.Fatalf("第二条应为固定锚点：%v", msgs[1])
	}
	if msgs[2]["content"] != "hi" || msgs[3]["content"] != "yo" {
		t.Fatalf("原其余消息必须逐字不动：%v", msgs[2:4])
	}
	last := msgs[len(msgs)-1]
	if last["role"] != "user" || last["content"] != tail {
		t.Fatalf("末条应为动态段 user：%v", last)
	}
	// 前缀 + 动态段拼回去逐字等于原 system。
	if msgs[0]["content"].(string)+last["content"].(string) != prefix+tail {
		t.Fatal("前缀 + 动态段必须逐字等于原 system")
	}
}

// 显式前缀下 system 恰好等于前缀：不加动态段消息，只补一条固定锚点后发出；再拆幂等。
func TestSplitExplicitExactPrefixAddsAnchor(t *testing.T) {
	s := New(Policy{Enabled: true, Prefix: "PREFIX", Anchor: "start"})
	raw := bodyWith("PREFIX",
		map[string]any{"role": "user", "content": "hi"},
		map[string]any{"role": "assistant", "content": "yo"},
	)
	out, ok := s.Split(raw, "cn", "m")
	if !ok {
		t.Fatal("显式前缀且 system 恰好等于前缀时应拆分（只插锚点）")
	}
	msgs := decode(t, out)
	if len(msgs) != 4 {
		t.Fatalf("want 4 条（system+锚点+2 原消息），got %d: %v", len(msgs), msgs)
	}
	if msgs[0]["role"] != "system" || msgs[0]["content"] != "PREFIX" {
		t.Fatalf("首条应为固定前缀 system：%v", msgs[0])
	}
	if msgs[1]["role"] != "user" || msgs[1]["content"] != "start" {
		t.Fatalf("第二条应为固定锚点：%v", msgs[1])
	}
	if msgs[2]["content"] != "hi" || msgs[3]["content"] != "yo" {
		t.Fatalf("原消息必须逐字不动：%v", msgs[2:])
	}
	// 不能追加以空 content 结尾的动态段消息。
	if len(msgs[len(msgs)-1]) != 2 || msgs[len(msgs)-1]["content"] != "yo" {
		t.Fatalf("不应追加空动态段：%v", msgs[len(msgs)-1])
	}
	// 幂等：已拆过的 body 再次拆分原样返回，不重复插锚点。
	twice, ok := s.Split(out, "cn", "m")
	if ok || string(twice) != string(out) {
		t.Fatal("已带锚点的 body 再次拆分应原样返回")
	}
	// NoAnchor：没有可插的锚点，保持原样不拆。
	noAnchor := New(Policy{Enabled: true, Prefix: "PREFIX", NoAnchor: true})
	if out2, ok := noAnchor.Split(raw, "cn", "m"); ok || string(out2) != string(raw) {
		t.Fatal("NoAnchor 时恰好等于前缀不应拆分")
	}
	// 自动探索没有该例外：锁定前缀恰好等于整条 system 时不拆。
	explore := New(Policy{Enabled: true, AutoExplore: true, MinPrefixBytes: 1, ExploreSamples: 1})
	if out3, ok := explore.Split(raw, "cn", "m"); ok || string(out3) != string(raw) {
		t.Fatal("自动探索路径 system 恰好等于前缀不应拆分")
	}
}

// 坏形态一律不拆、原样返回。
func TestSplitBailsOnUnsafeShapes(t *testing.T) {
	s := New(Policy{Enabled: true, Prefix: "PREFIX"})
	cases := []struct {
		name string
		raw  []byte
	}{
		{"首条不是 system", []byte(`{"messages":[{"role":"user","content":"PREFIX tail"}]}`)},
		{"content 非字符串", []byte(`{"messages":[{"role":"system","content":[{"type":"text","text":"PREFIX tail"}]}]}`)},
		{"无 messages", []byte(`{"model":"m"}`)},
		{"坏 JSON", []byte(`{"messages":`)},
		{"前缀不匹配", bodyWith("OTHER tail")},
		{"动态段仅空白", bodyWith("PREFIX   ")},
		{"空 body", []byte(``)},
	}
	for _, c := range cases {
		out, ok := s.Split(c.raw, "cn", "m")
		if ok {
			t.Errorf("%s：不应拆分", c.name)
		}
		if string(out) != string(c.raw) {
			t.Errorf("%s：必须原样返回", c.name)
		}
	}
	// 策略关闭 / nil 拆分器：零改动。
	off := New(Policy{Prefix: "PREFIX"})
	raw := bodyWith("PREFIX tail")
	if out, ok := off.Split(raw, "cn", "m"); ok || string(out) != string(raw) {
		t.Error("策略关闭时必须零改动")
	}
	var nilS *Splitter
	if out, ok := nilS.Split(raw, "cn", "m"); ok || string(out) != string(raw) {
		t.Error("nil 拆分器必须零改动")
	}
}

// 生效清单外的模型不拆。
func TestSplitSkipsModelsOutsideList(t *testing.T) {
	s := New(Policy{Enabled: true, Prefix: "P", Models: []string{"cn:hy4flash-free"}})
	raw := bodyWith("P tail")
	if _, ok := s.Split(raw, "cn", "other-model"); ok {
		t.Error("清单外模型不应拆分")
	}
	if _, ok := s.Split(raw, "cn", "hy4flash-free"); !ok {
		t.Error("清单内模型应拆分")
	}
}

// 前缀之后紧跟 tool 结果时不插锚点（tool 结果必须紧跟其 tool_calls），拆分与末尾追加照常。
func TestSplitSkipsAnchorBeforeToolResult(t *testing.T) {
	s := New(Policy{Enabled: true, Prefix: "P"})
	raw := bodyWith("P tail",
		map[string]any{"role": "tool", "tool_call_id": "c1", "content": "r"},
	)
	out, ok := s.Split(raw, "cn", "m")
	if !ok {
		t.Fatal("应当拆分")
	}
	msgs := decode(t, out)
	if len(msgs) != 3 {
		t.Fatalf("不应插锚点：%v", msgs)
	}
	if msgs[1]["role"] != "tool" {
		t.Fatalf("tool 结果必须紧跟 system：%v", msgs[1])
	}
	if msgs[2]["role"] != "user" || msgs[2]["content"] != " tail" {
		t.Fatalf("动态段应追加在末尾：%v", msgs[2])
	}
}

// 幂等：对已拆分的 body 再拆一次不产生第二次拆分（system 已等于前缀且紧随锚点）。
func TestSplitIdempotent(t *testing.T) {
	s := New(Policy{Enabled: true, Prefix: "P"})
	raw := bodyWith("P tail", map[string]any{"role": "user", "content": "hi"})
	once, ok := s.Split(raw, "cn", "m")
	if !ok {
		t.Fatal("首次应拆分")
	}
	twice, ok := s.Split(once, "cn", "m")
	if ok {
		t.Fatal("二次不应再拆")
	}
	if string(twice) != string(once) {
		t.Fatal("二次必须原样返回")
	}
}

// 自动探索：样本够 + 公共前缀够长才锁定；锁定后同前缀不同动态段稳定拆分。
func TestExploreLocksLongestCommonPrefix(t *testing.T) {
	s := New(Policy{Enabled: true, AutoExplore: true, MinPrefixBytes: 16, ExploreSamples: 3})
	static := strings.Repeat("规则段落。", 40) // 远超最小长度
	// 三条样本的动态段首字节必须互不相同，否则 LCP 会把「动态段公共开头」一起吃进去。
	mk := func(tail string) []byte {
		return bodyWith(static+tail, map[string]any{"role": "user", "content": "hi"})
	}

	if _, ok := s.Split(mk("A动态"), "cn", "m"); ok {
		t.Fatal("样本不足时不得拆分")
	}
	if _, ok := s.Split(mk("B动态"), "cn", "m"); ok {
		t.Fatal("样本不足时不得拆分")
	}
	// 第 3 条样本达阈：本次即锁定并拆分。
	out, ok := s.Split(mk("C动态"), "cn", "m")
	if !ok {
		t.Fatal("样本达阈后应锁定并拆分")
	}
	if msgs := decode(t, out); msgs[0]["content"] != static {
		t.Fatalf("首条 system 必须是固定前缀：%v", msgs[0])
	}
	prefix, locked := s.Prefix()
	if !locked {
		t.Fatal("三条不同样本后应锁定前缀")
	}
	if prefix != static {
		t.Fatalf("锁定前缀应等于公共静态段：%q", prefix)
	}
	// 锁定后：同前缀不同动态段都拆，且首条 system 恒为前缀。
	for _, tail := range []string{"D动态", "E动态"} {
		out, ok := s.Split(mk(tail), "cn", "m")
		if !ok {
			t.Fatalf("锁定后应拆分（tail=%q）", tail)
		}
		msgs := decode(t, out)
		if msgs[0]["content"] != static {
			t.Fatalf("首条 system 必须是固定前缀：%v", msgs[0])
		}
		if msgs[len(msgs)-1]["content"] != tail {
			t.Fatalf("末条必须是动态段：%v", msgs[len(msgs)-1])
		}
	}
}

// 公共前缀太短不锁定（巧合公共开头拆了没收益）。
func TestExploreSkipsShortPrefix(t *testing.T) {
	s := New(Policy{Enabled: true, AutoExplore: true, MinPrefixBytes: 512, ExploreSamples: 3})
	mk := func(tail string) []byte { return bodyWith("你"+tail, map[string]any{"role": "user", "content": "hi"}) }
	for i := 0; i < 5; i++ {
		if _, ok := s.Split(mk(strings.Repeat("x", i+1)), "cn", "m"); ok {
			t.Fatal("短公共前缀不得拆分")
		}
	}
	if _, locked := s.Prefix(); locked {
		t.Fatal("短前缀不得锁定")
	}
}

// 未开启自动探索且无显式前缀：永不拆分。
func TestNoExploreNoPrefix(t *testing.T) {
	s := New(Policy{Enabled: true})
	mk := func(tail string) []byte { return bodyWith(strings.Repeat("规则。", 50) + tail) }
	for i := 0; i < 5; i++ {
		if _, ok := s.Split(mk(string(rune('a'+i))), "cn", "m"); ok {
			t.Fatal("未启用探索时不得拆分")
		}
	}
}

// 锁定后连续多次不匹配才解锁重探索（客户端换模板）；单次异形请求不能把稳定前缀打掉。
func TestExploreUnlocksAfterRepeatedMismatch(t *testing.T) {
	s := New(Policy{Enabled: true, AutoExplore: true, MinPrefixBytes: 8, ExploreSamples: 2})
	old := strings.Repeat("旧模板规则。", 20)
	mk := func(sys string) []byte { return bodyWith(sys, map[string]any{"role": "user", "content": "hi"}) }
	s.Split(mk(old+"动态1"), "cn", "m")
	s.Split(mk(old+"动态2"), "cn", "m")
	if _, locked := s.Prefix(); !locked {
		t.Fatal("应已锁定旧模板前缀")
	}
	// 单次异形：不拆、不解锁。
	if _, ok := s.Split(mk("全新模板 动态"), "cn", "m"); ok {
		t.Fatal("不匹配时不得拆分")
	}
	if _, locked := s.Prefix(); !locked {
		t.Fatal("单次不匹配不得解锁")
	}
	// 第二次不匹配（ExploreSamples=2）→ 解锁。
	s.Split(mk("全新模板 动态2"), "cn", "m")
	if _, locked := s.Prefix(); locked {
		t.Fatal("连续不匹配达阈应解锁")
	}
}

// 显式前缀永不因不匹配而解锁（也永不触发探索）。
func TestExplicitPrefixNeverUnlocks(t *testing.T) {
	s := New(Policy{Enabled: true, Prefix: "FIXED", AutoExplore: true, ExploreSamples: 1})
	for i := 0; i < 5; i++ {
		if _, ok := s.Split(bodyWith("OTHER tail"), "cn", "m"); ok {
			t.Fatal("不匹配不得拆分")
		}
	}
	if got := s.Prefixes(); len(got) != 1 || got[0] != "FIXED" {
		t.Fatalf("显式前缀必须原样保留：%v", got)
	}
	if _, locked := s.Prefix(); locked {
		t.Fatal("配了显式前缀就不该探索锁定")
	}
}

// 多条显式前缀：各自命中各自拆；一条 system 同时命中长短两条时取长的。
func TestMultipleExplicitPrefixes(t *testing.T) {
	short := "规则 A："
	long := "规则 A：\n规则 B：更长的那一套"
	s := New(Policy{Enabled: true, Prefixes: []string{short, long}, NoAnchor: true})

	// 只命中短前缀 → 用短前缀拆。
	out, ok := s.Split(bodyWith(short+"动态段"), "cn", "m")
	if !ok {
		t.Fatal("命中短前缀应拆分")
	}
	msgs := decode(t, out)
	if msgs[0]["content"] != short || msgs[len(msgs)-1]["content"] != "动态段" {
		t.Fatalf("短前缀拆分错误：%v", msgs)
	}

	// 同时命中长短两条 → 取长的（动态段更短、前缀缓存更省）。
	out, ok = s.Split(bodyWith(long+"动态段"), "cn", "m")
	if !ok {
		t.Fatal("命中长前缀应拆分")
	}
	msgs = decode(t, out)
	if msgs[0]["content"] != long || msgs[len(msgs)-1]["content"] != "动态段" {
		t.Fatalf("最长命中优先：%v", msgs)
	}

	// 全部不命中 → 不拆（配了显式前缀就不探索）。
	raw := bodyWith("完全另一套模板 动态段")
	if out, ok := s.Split(raw, "cn", "m"); ok || string(out) != string(raw) {
		t.Fatal("全部不命中时必须原样返回")
	}
}

// Prefix（单条）与 Prefixes（多条）合并去重、按长度降序；不做 trim（逐字匹配）。
func TestExplicitPrefixesMerge(t *testing.T) {
	p := Policy{Prefix: "A", Prefixes: []string{"", "A", " ABC ", "B"}}
	got := p.explicitPrefixes()
	want := []string{" ABC ", "A", "B"} // 长度降序；重复的 "A" 去重；空串丢弃
	if len(got) != len(want) {
		t.Fatalf("合并结果错误：%v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("合并结果错误：%v want %v", got, want)
		}
	}
	// 超上限丢弃（内存有界）。
	many := make([]string, MaxExplicitPrefixes+10)
	for i := range many {
		many[i] = strings.Repeat("x", i+1)
	}
	if n := len(Policy{Prefixes: many}.explicitPrefixes()); n != MaxExplicitPrefixes {
		t.Fatalf("应钳到 %d 条，got=%d", MaxExplicitPrefixes, n)
	}
}

// 配了显式前缀就不探索（哪怕 AutoExplore=true）。
func TestExplicitPrefixesDisableExplore(t *testing.T) {
	s := New(Policy{Enabled: true, Prefixes: []string{"P"}, AutoExplore: true, MinPrefixBytes: 1, ExploreSamples: 2})
	for i := 0; i < 5; i++ {
		s.Split(bodyWith("另一套"+string(rune('a'+i))), "cn", "m")
	}
	if _, locked := s.Prefix(); locked {
		t.Fatal("配了显式前缀时不得探索锁定")
	}
}

// 生效清单：空 = 全部；realm:model 精确键优先，裸名两域共用。
func TestPolicyAppliesTo(t *testing.T) {
	all := Policy{}.Normalized()
	if !all.AppliesTo("cn", "hy4flash-free") || !all.AppliesTo("global", "x") {
		t.Error("空清单应全部生效")
	}
	p := Policy{Models: []string{" CN:Hy4Flash-Free ", "hy4flash", "cn:hy4flash-free", ""}}.Normalized()
	if !p.AppliesTo("cn", "hy4flash-free") || !p.AppliesTo("global", "hy4flash") {
		t.Error("清单命中判定错误")
	}
	if p.AppliesTo("global", "hy4flash-free") {
		t.Error("cn: 精确键不应在 global 域生效")
	}
	if p.AppliesTo("cn", "") {
		t.Error("空模型名不得命中")
	}
}

// NoAnchor / TailRole 生效。
func TestSplitNoAnchorAndTailRole(t *testing.T) {
	s := New(Policy{Enabled: true, Prefix: "P", NoAnchor: true})
	out, ok := s.Split(bodyWith("P tail", map[string]any{"role": "user", "content": "hi"}), "cn", "m")
	if !ok {
		t.Fatal("应当拆分")
	}
	msgs := decode(t, out)
	if len(msgs) != 3 || msgs[1]["content"] != "hi" {
		t.Fatalf("NoAnchor 时不应插锚点：%v", msgs)
	}
	// tail_role 在包内归一（大小写/空白）；非法值由 config 层校验拦下。
	s2 := New(Policy{Enabled: true, Prefix: "P", NoAnchor: true, TailRole: "  USER "})
	out2, _ := s2.Split(bodyWith("P tail"), "cn", "m")
	if last := decode(t, out2); last[len(last)-1]["role"] != "user" {
		t.Fatalf("tail_role 应归一为 user：%v", last)
	}
	// 自定义锚点内容。
	s3 := New(Policy{Enabled: true, Prefix: "P", Anchor: "  go  "})
	out3, _ := s3.Split(bodyWith("P tail"), "cn", "m")
	if got := decode(t, out3)[1]["content"]; got != "go" {
		t.Fatalf("锚点应去空白：%v", got)
	}
}

// 探索样本去重：同一条 system 重复出现不算多样本。
func TestExploreDedupesSamples(t *testing.T) {
	s := New(Policy{Enabled: true, AutoExplore: true, MinPrefixBytes: 4, ExploreSamples: 3})
	static := strings.Repeat("规则。", 20)
	raw := bodyWith(static+"动态", map[string]any{"role": "user", "content": "hi"})
	for i := 0; i < 10; i++ {
		if _, ok := s.Split(raw, "cn", "m"); ok {
			t.Fatal("单一样本重复出现不得锁定")
		}
	}
	if _, locked := s.Prefix(); locked {
		t.Fatal("去重后样本数不足，不得锁定")
	}
}

// 样本数达硬上限仍凑不出够长前缀：不再采样（内存有界）、不锁定。
func TestExploreGivesUpAtSampleCap(t *testing.T) {
	s := New(Policy{Enabled: true, AutoExplore: true, MinPrefixBytes: 64, ExploreSamples: 2})
	for i := 0; i < maxSamples+8; i++ {
		// 每条 system 首字节都不同 → LCP 恒空。
		if _, ok := s.Split(bodyWith(string(rune('a'+i%26))+strings.Repeat("x", i)), "cn", "m"); ok {
			t.Fatal("无公共前缀不得拆分")
		}
	}
	if _, locked := s.Prefix(); locked {
		t.Fatal("无公共前缀不得锁定")
	}
}

// UTF-8 边界：截断/公共前缀不得切断多字节字符。
func TestTrimToRuneBoundary(t *testing.T) {
	if got := trimToRuneBoundary("规则"); got != "规则" {
		t.Fatalf("完整字符不应被改：%q", got)
	}
	cut := "规则"[:len("规则")-1] // 末字节被切掉半个字符
	if got := trimToRuneBoundary(cut); got != "规" {
		t.Fatalf("应回退到字符边界：%q", got)
	}
	if got := commonPrefix("abcdef", "abcxyz"); got != "abc" {
		t.Fatalf("commonPrefix 错误：%q", got)
	}
}

// 超长 system 采样时按 MaxPrefixBytes 截断（内存有界），且截断后仍能锁定。
func TestExploreTruncatesSamples(t *testing.T) {
	s := New(Policy{Enabled: true, AutoExplore: true, MinPrefixBytes: 8, ExploreSamples: 2, MaxPrefixBytes: 32})
	static := strings.Repeat("规则。", 100) // 远大于 32 字节
	mk := func(tail string) []byte { return bodyWith(static + tail) }
	s.Split(mk("A"), "cn", "m")
	s.Split(mk("B"), "cn", "m")
	prefix, locked := s.Prefix()
	if !locked {
		t.Fatal("应锁定截断后的公共前缀")
	}
	if len(prefix) > 32 {
		t.Fatalf("锁定前缀不得超过采样上限：%d", len(prefix))
	}
	if !strings.HasPrefix(static, prefix) {
		t.Fatal("锁定前缀必须是原 system 的逐字前缀")
	}
}

// 策略热更新：前缀变更后旧探索结论作废。
func TestSetPolicyResetsLock(t *testing.T) {
	s := New(Policy{Enabled: true, AutoExplore: true, MinPrefixBytes: 4, ExploreSamples: 2})
	static := strings.Repeat("规则。", 20)
	mk := func(tail string) []byte { return bodyWith(static + tail) }
	s.Split(mk("a"), "cn", "m")
	s.Split(mk("b"), "cn", "m")
	if _, locked := s.Prefix(); !locked {
		t.Fatal("应已锁定")
	}
	s.SetPolicy(Policy{Enabled: true, Prefixes: []string{"EXPLICIT"}})
	if got := s.Prefixes(); len(got) != 1 || got[0] != "EXPLICIT" {
		t.Fatalf("热更新后应生效显式前缀：%v", got)
	}
	if _, locked := s.Prefix(); locked {
		t.Fatal("配了显式前缀后探索锁定应作废")
	}
	s.SetPolicy(Policy{Enabled: true})
	if got := s.Prefixes(); len(got) != 0 {
		t.Fatalf("清空前缀后显式清单应为空：%v", got)
	}
	if _, locked := s.Prefix(); locked {
		t.Fatal("清空前缀后应回到未锁定")
	}
	if s.Policy().AutoExplore {
		t.Fatal("新策略 AutoExplore 应为 false")
	}
}

// Normalized 默认值补全与钳制。
func TestPolicyNormalized(t *testing.T) {
	p := Policy{}.Normalized()
	if p.ExploreSamples != DefaultExploreSamples || p.MinPrefixBytes != DefaultMinPrefixBytes ||
		p.MaxPrefixBytes != DefaultMaxPrefixBytes || p.Anchor != DefaultAnchor || p.TailRole != DefaultTailRole {
		t.Fatalf("默认值补全错误：%+v", p)
	}
	// 阈值高于样本硬上限：钳到上限（否则永远达不成）。
	if got := (Policy{ExploreSamples: 999}).Normalized().ExploreSamples; got != maxSamples {
		t.Fatalf("ExploreSamples 应钳到 %d，got=%d", maxSamples, got)
	}
	// MaxPrefixBytes < MinPrefixBytes：抬到 MinPrefixBytes。
	q := Policy{MinPrefixBytes: 4096, MaxPrefixBytes: 10}.Normalized()
	if q.MaxPrefixBytes != 4096 {
		t.Fatalf("MaxPrefixBytes 应抬到 MinPrefixBytes：%+v", q)
	}
}
