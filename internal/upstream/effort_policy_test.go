package upstream

import (
	"encoding/json"
	"testing"
)

func policyObj(t *testing.T, raw string) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return obj
}

func TestResolveGatewayEffort(t *testing.T) {
	supported := []string{"low", "high", "xhigh"}
	cases := []struct {
		name string
		want string
		sup  []string
		exp  string
	}{
		{"max 取最高档", "max", supported, "xhigh"},
		{"空愿望档等同于 max", "", supported, "xhigh"},
		{"具体档支持则原样", "high", supported, "high"},
		{"不支持时落到不高于它的最高档", "medium", supported, "low"},
		{"低于最低支持档时取最低", "minimal", []string{"high", "max"}, "high"},
		// off 不是可降级档位：glm / v4-pro 这类 [off, high, xhigh] 的列表在「要的档
		// 比最低正档还低」时必须落到 high，而不是把思考静默关掉（修前是 off）。
		{"列表含 off 时不得降级到 off", "medium", []string{"high", "xhigh", "off"}, "high"},
		{"minimal 遇 off 列表仍取最低正档", "minimal", []string{"high", "xhigh", "off"}, "high"},
		{"low 遇 off 列表仍取最低正档", "low", []string{"high", "off"}, "high"},
		// 退化列表（只声明了 off）：没有任何可降级的正档，返回 "" = 不改写，与
		// 「无法识别愿望档」同口径。绝不返回 off —— 那等于凭一个缺失的档位把思考关掉。
		{"只有 off 时无从降级", "low", []string{"off"}, ""},
		{"列表不含可识别档位时取最后一项", "max", []string{"weird-a", "weird-b"}, "weird-b"},
		{"空支持列表", "max", nil, ""},
		{"无法识别的愿望档", "turbo", supported, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ResolveGatewayEffort(c.want, c.sup); got != c.exp {
				t.Fatalf("ResolveGatewayEffort(%q,%v)=%q want %q", c.want, c.sup, got, c.exp)
			}
		})
	}
}

func TestDefaultEffortForModelDefaults(t *testing.T) {
	p := EffortPolicy{DefaultEffort: "max", ModelDefaults: map[string]string{
		"cn:m1":  "low",
		"m2":     "high",
		"global": "xhigh",
	}}
	if got := p.DefaultEffortFor("cn", "m1"); got != "low" {
		t.Errorf("realm 精确覆盖=%q want low", got)
	}
	if got := p.DefaultEffortFor("global", "m1"); got != "max" {
		t.Errorf("realm 不匹配时应回落全局=%q want max", got)
	}
	if got := p.DefaultEffortFor("cn", "m2"); got != "high" {
		t.Errorf("裸名两域共用=%q want high", got)
	}
	if got := p.DefaultEffortFor("cn", "absent"); got != "max" {
		t.Errorf("未配置=%q want max", got)
	}
}

func TestApplyEffortPolicyFillsMissing(t *testing.T) {
	// 客户端没发档位：即使客户端优先也要补默认档（补的是缺失值，不是覆盖意图）。
	obj := policyObj(t, `{"model":"m"}`)
	got := applyEffortPolicy(obj, "m", []string{"low", "high"}, &EffortPolicy{
		Enabled: true, ClientPriority: true, DefaultEffort: "max",
	}, "cn")
	if got != "high" || obj["reasoning_effort"] != "high" {
		t.Fatalf("missing effort: got=%q body=%v", got, obj)
	}
}

func TestApplyEffortPolicyClientPriorityKeepsClient(t *testing.T) {
	obj := policyObj(t, `{"reasoning_effort":"low"}`)
	got := applyEffortPolicy(obj, "m", []string{"low", "high"}, &EffortPolicy{
		Enabled: true, ClientPriority: true, DefaultEffort: "max",
	}, "cn")
	if got != "" || obj["reasoning_effort"] != "low" {
		t.Fatalf("client priority should keep client effort: got=%q body=%v", got, obj)
	}
}

func TestApplyEffortPolicyGatewayRewrites(t *testing.T) {
	obj := policyObj(t, `{"reasoning_effort":"low"}`)
	got := applyEffortPolicy(obj, "m", []string{"low", "high"}, &EffortPolicy{
		Enabled: true, ClientPriority: false, DefaultEffort: "max", OverrideScope: OverrideScopeLevel,
	}, "cn")
	if got != "high" || obj["reasoning_effort"] != "high" {
		t.Fatalf("gateway priority should rewrite: got=%q body=%v", got, obj)
	}
}

func TestApplyEffortPolicyRespectsDisableByDefault(t *testing.T) {
	// scope=level（默认）下，客户端显式关闭思考属于意图，网关不改写。
	for _, raw := range []string{
		`{"reasoning_effort":"off"}`,
		`{"reasoningEffort":"none"}`,
		`{"thinking":{"type":"disabled"}}`,
	} {
		obj := policyObj(t, raw)
		got := applyEffortPolicy(obj, "m", []string{"low", "high"}, &EffortPolicy{
			Enabled: true, ClientPriority: false, DefaultEffort: "max", OverrideScope: OverrideScopeLevel,
		}, "cn")
		if got != "" {
			t.Fatalf("%s: disable intent must be respected, got=%q body=%v", raw, got, obj)
		}
	}
}

func TestApplyEffortPolicyScopeAllForcesThinking(t *testing.T) {
	obj := policyObj(t, `{"reasoning_effort":"off","thinking":{"type":"disabled"}}`)
	got := applyEffortPolicy(obj, "m", []string{"low", "xhigh"}, &EffortPolicy{
		Enabled: true, ClientPriority: false, DefaultEffort: "max", OverrideScope: OverrideScopeAll,
	}, "cn")
	th, _ := obj["thinking"].(map[string]any)
	if got != "xhigh" || obj["reasoning_effort"] != "xhigh" || th["type"] != "enabled" {
		t.Fatalf("scope=all should force thinking: got=%q body=%v", got, obj)
	}
}

func TestApplyEffortPolicyModelDefault(t *testing.T) {
	obj := policyObj(t, `{"model":"m"}`)
	got := applyEffortPolicy(obj, "m", []string{"low", "high"}, &EffortPolicy{
		Enabled: true, ClientPriority: true, DefaultEffort: "max",
		ModelDefaults: map[string]string{"cn:m": "low"},
	}, "cn")
	if got != "low" || obj["reasoning_effort"] != "low" {
		t.Fatalf("model default: got=%q body=%v", got, obj)
	}
}

func TestApplyEffortPolicyNoop(t *testing.T) {
	cases := []struct {
		name   string
		policy *EffortPolicy
		sup    []string
	}{
		{"nil 策略", nil, []string{"low"}},
		{"策略关闭", &EffortPolicy{Enabled: false, DefaultEffort: "max"}, []string{"low"}},
		{"模型无档位", &EffortPolicy{Enabled: true, DefaultEffort: "max"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			obj := policyObj(t, `{"model":"m"}`)
			if got := applyEffortPolicy(obj, "m", c.sup, c.policy, "cn"); got != "" {
				t.Fatalf("expected no rewrite, got=%q body=%v", got, obj)
			}
		})
	}
}

func TestResolveGatewayEffortOff(t *testing.T) {
	// off 是「关闭思考」的目标档（面板下拉里与 supportedEfforts 同列），
	// 必须原样解析成 off，不能被就近降级成最弱正档。
	for _, want := range []string{"off", "none", "disabled", " OFF "} {
		if got := ResolveGatewayEffort(want, []string{"low", "high"}); got != EffortOff {
			t.Errorf("ResolveGatewayEffort(%q)=%q want off", want, got)
		}
	}
	if got := ResolveGatewayEffort("off", nil); got != EffortOff {
		t.Errorf("off should resolve without supported list, got=%q", got)
	}
}

func TestApplyEffortPolicyOffTargetFillsDisable(t *testing.T) {
	// 目标 off：客户端没发档位时补「关闭思考」形态（thinking.type=disabled，删档位）。
	obj := policyObj(t, `{"model":"m"}`)
	got := applyEffortPolicy(obj, "m", []string{"low", "high"}, &EffortPolicy{
		Enabled: true, ClientPriority: true, DefaultEffort: "max",
		ModelDefaults: map[string]string{"cn:m": "off"},
	}, "cn")
	th, _ := obj["thinking"].(map[string]any)
	if got != EffortOff || th["type"] != "disabled" {
		t.Fatalf("off target should disable thinking: got=%q body=%v", got, obj)
	}
	if _, ok := obj["reasoning_effort"]; ok {
		t.Fatalf("off target must drop effort field: %v", obj)
	}
}

func TestApplyEffortPolicyOffTargetRespectsScope(t *testing.T) {
	// scope=level：off 要改开关，约定是「只改档位」——客户端显式档位保留。
	obj := policyObj(t, `{"reasoning_effort":"high"}`)
	p := &EffortPolicy{Enabled: true, DefaultEffort: "max", OverrideScope: OverrideScopeLevel,
		ModelDefaults: map[string]string{"m": "off"}}
	if got := applyEffortPolicy(obj, "m", []string{"low", "high"}, p, "cn"); got != "" || obj["reasoning_effort"] != "high" {
		t.Fatalf("scope=level should keep client effort: got=%q body=%v", got, obj)
	}
	// scope=all：连开关一起固定成关闭。
	p.OverrideScope = OverrideScopeAll
	obj = policyObj(t, `{"reasoning_effort":"high"}`)
	got := applyEffortPolicy(obj, "m", []string{"low", "high"}, p, "cn")
	th, _ := obj["thinking"].(map[string]any)
	if got != EffortOff || th["type"] != "disabled" {
		t.Fatalf("scope=all off target: got=%q body=%v", got, obj)
	}
	if _, ok := obj["reasoning_effort"]; ok {
		t.Fatalf("scope=all off target must drop effort: %v", obj)
	}
}

func TestEffortPolicyNormalized(t *testing.T) {
	p := EffortPolicy{
		DefaultEffort: " MAX ", OverrideScope: "BOGUS",
		ModelDefaults: map[string]string{" GLM-5.2 ": " High ", "x": "inherit", "": "max", "y": ""},
	}.Normalized()
	if p.DefaultEffort != "max" || p.OverrideScope != OverrideScopeLevel {
		t.Fatalf("normalized=%+v", p)
	}
	if len(p.ModelDefaults) != 1 || p.ModelDefaults["glm-5.2"] != "high" {
		t.Fatalf("model defaults=%v", p.ModelDefaults)
	}
}

// TestEffortPolicyEmptyDefaultIsHigh 空档位回落 high 而不是 max。
//
// 依据（2026-11-07 本机对照实测，cn:deepseek-v4.1-flash，同一 max_tokens=8192）：
//
//	max  → think 8192 / 正文≈1906 token；另一轮 think=7612 直接把额度吃光触发截断
//	high → think 4068 / 正文≈3236 token（正文多 70%）
//
// 上游把思考与正文算在同一份输出额度里，max 并不是「更强的回答」，而是「更长的思考」。
// hub（wb_proxy.default_reasoning_effort_mode）同样默认 high，并在注释里记着 issue #508。
func TestEffortPolicyEmptyDefaultIsHigh(t *testing.T) {
	if got := (EffortPolicy{}).Normalized().DefaultEffort; got != "high" {
		t.Fatalf("空 default_effort 应回落 high，got %q", got)
	}
	// 显式配置仍然照单全收：要最深推理的人写 max 就该是 max。
	if got := (EffortPolicy{DefaultEffort: "max"}).Normalized().DefaultEffort; got != "max" {
		t.Fatalf("显式 max 不应被改写，got %q", got)
	}
}

// no_think 是手动维护的隐藏关思考开关：cn:hy4flash-free / cn:hy4flash 这类模型
// 不认 off/none/thinking.type=disabled，只认 reasoning_effort（snake）取私有值
// "no_think"（实测见 effort_policy.go enableNoThink 的对照表）。

func TestResolveGatewayEffortNoThink(t *testing.T) {
	for _, want := range []string{"no_think", " NO_THINK "} {
		if got := ResolveGatewayEffort(want, []string{"low", "high"}); got != EffortNoThink {
			t.Errorf("ResolveGatewayEffort(%q)=%q want no_think", want, got)
		}
	}
	// 与 off 一样不依赖 supported 列表（隐藏开关模型可能压根没有档位表）。
	if got := ResolveGatewayEffort("no_think", nil); got != EffortNoThink {
		t.Errorf("空列表也应解析 no_think，got=%q", got)
	}
}

func TestNoThinkSupported(t *testing.T) {
	p := EffortPolicy{NoThinkModels: []string{" CN:Hy4Flash-Free ", "hy4flash"}}.Normalized()
	if !p.NoThinkSupported("cn", "hy4flash-free") {
		t.Error("精确键应命中")
	}
	if p.NoThinkSupported("global", "hy4flash-free") {
		t.Error("精确键只在该域生效")
	}
	if !p.NoThinkSupported("global", "hy4flash") || !p.NoThinkSupported("cn", "hy4flash") {
		t.Error("裸名两域共用")
	}
	if p.NoThinkSupported("cn", "glm-5.2") {
		t.Error("清单外模型不应命中")
	}
}

func TestEffortPolicyNormalizedNoThinkModels(t *testing.T) {
	p := EffortPolicy{NoThinkModels: []string{" Cn:M1 ", "cn:m1", "", "  "}}.Normalized()
	if len(p.NoThinkModels) != 1 || p.NoThinkModels[0] != "cn:m1" {
		t.Fatalf("清单归一化/去重失败：%v", p.NoThinkModels)
	}
}

// assertNoThinkShape 断言出站体是 hy4 唯一认的关闭形态：reasoning_effort(snake)="no_think"，
// 且 camel / 顶层 no_think 布尔 / thinking 全部不存在（实测这三种残留都会让关闭失效
// 或被上游当非法档位）。
func assertNoThinkShape(t *testing.T, obj map[string]any) {
	t.Helper()
	if obj["reasoning_effort"] != EffortNoThink {
		t.Fatalf("reasoning_effort 应为 no_think：%v", obj)
	}
	if _, ok := obj["reasoningEffort"]; ok {
		t.Fatalf("camel 档位字段必须删除（上游只读 snake，残留值会被当生效档）：%v", obj)
	}
	if _, ok := obj["no_think"]; ok {
		t.Fatalf("顶层 no_think 布尔无效（实测仍返回 240 思考 token），不得出现：%v", obj)
	}
	if _, ok := obj["thinking"]; ok {
		t.Fatalf("hy4 不看 thinking，残留会误导后续管线：%v", obj)
	}
}

func TestApplyEffortPolicyNoThinkTargetFillsFlag(t *testing.T) {
	// 客户端没发档位：即使客户端优先也要补隐藏开关（补缺失值，不覆盖意图）。
	obj := policyObj(t, `{"model":"cn:hy4flash-free"}`)
	got := applyEffortPolicy(obj, "cn:hy4flash-free", nil, &EffortPolicy{
		Enabled: true, ClientPriority: true, DefaultEffort: "high",
		ModelDefaults: map[string]string{"cn:hy4flash-free": "no_think"},
	}, "cn")
	if got != EffortNoThink {
		t.Fatalf("no_think 目标应写隐藏开关：got=%q body=%v", got, obj)
	}
	assertNoThinkShape(t, obj)
}

func TestApplyEffortPolicyNoThinkTranslatesClientOff(t *testing.T) {
	// 客户端用通用 off/disabled 表达关闭意图：网关翻译成该模型认的 no_think，
	// 否则请求既不关思考也丢了客户端意图。
	for _, raw := range []string{
		`{"reasoning_effort":"off"}`,
		`{"thinking":{"type":"disabled"}}`,
	} {
		obj := policyObj(t, raw)
		got := applyEffortPolicy(obj, "m", []string{"high"}, &EffortPolicy{
			Enabled: true, ClientPriority: true, DefaultEffort: "high",
			ModelDefaults: map[string]string{"m": "no_think"},
		}, "cn")
		if got != EffortNoThink {
			t.Errorf("%s: 应翻译成 no_think，got=%q body=%v", raw, got, obj)
		}
		assertNoThinkShape(t, obj)
	}
}

// TestPrepareBodyNoThinkSurvivesPipeline 走完整 prepareBodyOpt 管线：no_think 写在
// reasoning_effort 里，injectThinking / normalizeReasoningEffort / 输出预算都不得
// 把它洗掉或改写成开思考。
func TestPrepareBodyNoThinkSurvivesPipeline(t *testing.T) {
	body := []byte(`{"model":"cn:hy4flash-free","messages":[{"role":"user","content":"hi"}]}`)
	out, requested, effective := prepareBodyOpt(body, false, false, nil, nil, nil, "cn",
		&EffortPolicy{
			Enabled: true, ClientPriority: true, DefaultEffort: "high",
			ModelDefaults: map[string]string{"cn:hy4flash-free": "no_think"},
			NoThinkModels: []string{"cn:hy4flash-free"},
		}, "", "", false, 0, "", "", "")
	if effective != EffortNoThink || requested != "" {
		t.Fatalf("requested=%q effective=%q want \"\" / no_think", requested, effective)
	}
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("出站体不是 JSON: %v (%s)", err, out)
	}
	assertNoThinkShape(t, obj)
}

func TestApplyEffortPolicyNoThinkClientPriorityKeepsClient(t *testing.T) {
	// 客户端发了正档 + 客户端优先：no_think 与 off 同口径，尊重客户端档位。
	obj := policyObj(t, `{"reasoning_effort":"high"}`)
	got := applyEffortPolicy(obj, "m", []string{"high"}, &EffortPolicy{
		Enabled: true, ClientPriority: true, DefaultEffort: "high",
		ModelDefaults: map[string]string{"m": "no_think"},
	}, "cn")
	if got != "" || obj["reasoning_effort"] != "high" {
		t.Fatalf("客户端优先应保留正档：got=%q body=%v", got, obj)
	}
	if _, ok := obj["no_think"]; ok {
		t.Fatalf("客户端优先时不应注入顶层 no_think：%v", obj)
	}
}

func TestApplyEffortPolicyNoThinkGatewayRewritesPositiveEffort(t *testing.T) {
	// 网关优先：客户端正档被改写成隐藏关思考开关。
	obj := policyObj(t, `{"reasoning_effort":"high"}`)
	got := applyEffortPolicy(obj, "m", []string{"high"}, &EffortPolicy{
		Enabled: true, DefaultEffort: "high", OverrideScope: OverrideScopeLevel,
		ModelDefaults: map[string]string{"m": "no_think"},
	}, "cn")
	if got != EffortNoThink {
		t.Fatalf("网关优先应改写为 no_think：got=%q body=%v", got, obj)
	}
	assertNoThinkShape(t, obj)
}

// TestTranslateThinkingOffAcrossModelMapping 模型映射链上「关闭思考」必须跟着
// **实际出站模型**换形态：客户端按 deepseek 口径发 off / thinking.type=disabled，
// 映射后出站的是 hy4（不认这两种写法，实测仍返回 240 思考 token）；反向把
// no_think 发给 deepseek 会被上游 400 model_param_invalid。
func TestTranslateThinkingOffAcrossModelMapping(t *testing.T) {
	policy := &EffortPolicy{
		Enabled: true, ClientPriority: true, DefaultEffort: "high",
		NoThinkModels: []string{"cn:hy4flash-free", "hy4flash"},
	}
	// 客户端的三种关闭写法，落到两个 hy4 目标上都要真的关掉。
	for _, model := range []string{"cn:hy4flash-free", "cn:hy4flash", "hy4flash"} {
		for _, raw := range []string{
			`{"reasoning_effort":"off"}`,
			`{"reasoning_effort":"none"}`,
			`{"reasoning_effort":"disabled"}`,
			`{"thinking":{"type":"disabled"}}`,
		} {
			obj := policyObj(t, raw)
			if !translateThinkingOff(obj, model, policy, "cn") {
				t.Errorf("%s @ %s: 应翻译", raw, model)
			}
			assertNoThinkShape(t, obj)
		}
	}
	// 客户端已经发了 no_think（snake 或 camel）：归一为 snake，camel 实测无效。
	for _, raw := range []string{
		`{"reasoning_effort":"no_think"}`,
		`{"reasoningEffort":"no_think"}`,
		`{"reasoning_effort":"no_think","reasoningEffort":"high"}`,
	} {
		obj := policyObj(t, raw)
		if !translateThinkingOff(obj, "cn:hy4flash-free", policy, "cn") {
			t.Errorf("%s: 应归一", raw)
		}
		assertNoThinkShape(t, obj)
	}
	// 落到清单外的 deepseek：no_think 必须转成 off（否则上游 400）。
	obj := policyObj(t, `{"reasoning_effort":"no_think"}`)
	if !translateThinkingOff(obj, "cn:deepseek-v4.1-flash", policy, "cn") {
		t.Fatal("清单外模型收到 no_think 应翻译为 off")
	}
	if obj["reasoning_effort"] != EffortOff {
		t.Fatalf("应转成 off：%v", obj)
	}
	// 不猜：没发关闭意图、发了正档、清单为空时一律不动。
	for _, raw := range []string{`{}`, `{"reasoning_effort":"high"}`, `{"thinking":{"type":"enabled"}}`} {
		obj := policyObj(t, raw)
		if translateThinkingOff(obj, "cn:hy4flash-free", policy, "cn") {
			t.Errorf("%s: 客户端没要求关闭，不该改写", raw)
		}
	}
	obj = policyObj(t, `{"reasoning_effort":"off"}`)
	if translateThinkingOff(obj, "cn:hy4flash-free", &EffortPolicy{Enabled: true}, "cn") {
		t.Error("清单为空时整段零改动")
	}
	if obj["reasoning_effort"] != "off" {
		t.Errorf("清单为空时不应改写：%v", obj)
	}
}

// TestPrepareBodyModelMappingOffReachesHy4 端到端：客户端请求 deepseek 并关闭思考，
// 网关映射到 hy4 后，出站体必须是 hy4 认的 no_think，而不是原样的 off。
func TestPrepareBodyModelMappingOffReachesHy4(t *testing.T) {
	policy := &EffortPolicy{
		Enabled: true, ClientPriority: true, DefaultEffort: "high",
		NoThinkModels: []string{"cn:hy4flash-free", "hy4flash"},
	}
	for _, raw := range []string{
		`{"model":"cn:hy4flash-free","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"off"}`,
		`{"model":"cn:hy4flash-free","messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}}`,
		`{"model":"cn:hy4flash","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"none"}`,
	} {
		out, _, effective := prepareBodyOpt([]byte(raw), false, false,
			map[string][]string{"hy4flash-free": {"high"}, "hy4flash": {"high"}},
			nil, nil, "cn", policy, "", "", false, 0, "", "", "")
		if effective != EffortNoThink {
			t.Errorf("%s: effective=%q want no_think", raw, effective)
		}
		var obj map[string]any
		if err := json.Unmarshal(out, &obj); err != nil {
			t.Fatalf("出站体不是 JSON: %v (%s)", err, out)
		}
		assertNoThinkShape(t, obj)
	}
	// 反向：no_think 落到 deepseek 不能原样出站（上游 400），应由 injectThinking
	// 落成 thinking.type=disabled。
	out, _, _ := prepareBodyOpt(
		[]byte(`{"model":"cn:deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"no_think"}`),
		false, false, map[string][]string{"deepseek-v4.1-flash": {"low", "high", "max", "off"}},
		nil, nil, "cn", policy, "", "", false, 0, "", "", "")
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("出站体不是 JSON: %v (%s)", err, out)
	}
	if obj["reasoning_effort"] == EffortNoThink {
		t.Fatalf("deepseek 出站不得带 no_think（上游 400）：%s", out)
	}
	th, _ := obj["thinking"].(map[string]any)
	if th == nil || th["type"] != "disabled" {
		t.Fatalf("deepseek 应落成 thinking.type=disabled：%s", out)
	}
}
