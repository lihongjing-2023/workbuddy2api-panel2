// effort_policy.go 网关侧思考档位策略（issue #18 / #21 的网关优先级一层）。
//
// 语义（config thinking 节；经 Client.SetEffortPolicy 热更新）：
//   - Enabled=false：网关完全不碰档位，行为退回只有 injectThinking + 降级的旧管线；
//   - ClientPriority=true：客户端发了档位就按客户端（含 off/关闭），只在客户端
//     **没发**档位时补网关默认档；
//   - ClientPriority=false：网关优先。客户端显式档位一律改写为网关目标档；
//     OverrideScope=level 时保留客户端「关闭思考」（off/none/disabled 或
//     thinking.type=disabled）的表达，=all 时连关闭也一并改写为开启 + 目标档。
//
// 目标档解析（ResolveGatewayEffort）：default_effort=max 取模型支持的最高档；
// 具体档位支持则用、不支持则取 ≤ 该档的最高支持档（没有则用最低支持档），
// 与 /v1/models 声明的 supportedEfforts 同源于 EffortListing。
//
// 目标档也可以是 off（面板「网关档位」下拉里与 supportedEfforts 一起原样列出，
// 仅 canDisableThinking 的模型才有）：表示该模型在网关侧固定关闭思考。客户端
// 显式发档位且非 all 作用域时仍保留客户端档位（off 改开关，不越权覆盖 level 的约定）。
//
// 另有一个按模型手工维护的隐藏关思考档 no_think（见 thinking.no_think_models）：
// hy4 系列只认 reasoning_effort 字段（snake）取私有值 "no_think"，不认 off/none/
// thinking.type=disabled，也不认顶层 no_think 布尔字段与 camel 写法。它是请求开关
// 不是可枚举档位，不进 effortRank、不参与降级；清单决定的是面板里是否给该模型
// 显示这个选项，以及出站时把「关闭思考」翻译成哪种形态（见 translateThinkingOff）。
package upstream

import (
	"log"
	"strings"
)

const (
	// OverrideScopeLevel 网关优先只覆盖「档位」，尊重客户端的关闭意图。
	OverrideScopeLevel = "level"
	// OverrideScopeAll 网关优先覆盖档位与开关：客户端 off/disabled 也会被改写成开启。
	OverrideScopeAll = "all"
	// EffortOff 目标档为「关闭思考」：与 supportedEfforts 同列的下拉选项之一，
	// 由网关在允许改写的时机写成 thinking.type=disabled（并删掉档位字段）。
	EffortOff = "off"
	// EffortNoThink 目标档为「隐藏 no_think 开关」：供手动维护在
	// thinking.no_think_models 里的模型选用，网关写 reasoning_effort="no_think"。
	// 它是请求体开关而不是可枚举的思考档位，因此不进 effortRank、不参与降级。
	EffortNoThink = "no_think"
)

// isOffEffort 档位字段里表达「关闭思考」的写法（与 effortValueOff 同口径）。
func isOffEffort(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "off", "none", "disabled":
		return true
	}
	return false
}

// DefaultGatewayEffort 网关补缺档时用的默认思考档。
//
// config 层（cmd/server 的 Default 与 normalizeThinking）与 EffortPolicy.Normalized
// 共用这一个值：两处此前各自写死 high / max，config 层先填值把 Normalized 的 high
// 盖掉，默认档实际一直是 max（思考吃光输出预算，正文只剩半句）。
const DefaultGatewayEffort = "high"

// EffortPolicy 网关思考档位策略（config thinking 节的运行时形态）。
//
// 字段均带 json tag：面板保存后按 config 原样落盘/回显，热更新走同一个结构。
type EffortPolicy struct {
	Enabled        bool   `json:"enabled"`
	DefaultEffort  string `json:"default_effort"`
	ClientPriority bool   `json:"client_priority"`
	OverrideScope  string `json:"override_scope"`
	// ModelDefaults 按模型覆盖默认档：键 "realm:model"（精确到域）或裸 "model"
	// （两域共用），值 "max"/"high"/…、"off" 或 "no_think"；空或 "inherit" 表示
	// 不覆盖（解析时已剔除）。
	ModelDefaults map[string]string `json:"model_defaults,omitempty"`
	// NoThinkModels 手动维护清单：支持隐藏 no_think 开关的模型（"realm:model"
	// 精确到域 / 裸 "model" 两域共用）。只决定面板「网关档位」下拉是否出现
	// no_think 选项；真正注入仍以 ModelDefaults 的目标档为准。
	NoThinkModels []string `json:"no_think_models,omitempty"`
}

// Normalized 返回规范化副本（默认值补全 + 键值小写去空白）。
// Client.SetEffortPolicy 存的是规范化结果，热路径不再做字符串处理。
func (p EffortPolicy) Normalized() EffortPolicy {
	p.DefaultEffort = strings.ToLower(strings.TrimSpace(p.DefaultEffort))
	if p.DefaultEffort == "" {
		// 缺省 high 而不是 max：上游把思考与正文算在同一份额度里，max 档会把绝大部分
		// 预算烧在思考上——客户端给一个正常 max_tokens 时正文只剩半句（finish=length）。
		// 2026-11-07 本机对照实测（cn:deepseek-v4.1-flash，同一 8192 额度）：
		//   max  → think 8192 / 正文≈1906 token（3398 字），且曾出现 think 7612 触发截断
		//   high → think 4068 / 正文≈3236 token（6011 字），正文多 70%
		// 与 hub（wb_proxy.default_reasoning_effort_mode）的默认 high 同口径：那里
		// 明确记着「强补 high 让 deepseek 把整轮花在 reasoning 上、偶尔无正文」（#508）。
		p.DefaultEffort = DefaultGatewayEffort
	}
	p.OverrideScope = strings.ToLower(strings.TrimSpace(p.OverrideScope))
	if p.OverrideScope != OverrideScopeAll {
		p.OverrideScope = OverrideScopeLevel
	}
	out := make(map[string]string, len(p.ModelDefaults))
	for k, v := range p.ModelDefaults {
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.ToLower(strings.TrimSpace(v))
		if key == "" || val == "" || val == "inherit" {
			continue
		}
		out[key] = val
	}
	p.ModelDefaults = out
	p.NoThinkModels = normalizeRealmModelList(p.NoThinkModels)
	return p
}

// normalizeRealmModelList 归一化 "realm:model" / 裸 "model" 清单：小写去空白、去重、
// 丢空项。与 DefaultEffortFor 的查表口径一致（裸名两域共用、精确键优先）。
func normalizeRealmModelList(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// NoThinkSupported 报告该模型是否在手动维护的 no_think 隐藏开关清单里。
// 入参可带 realm 前缀（cn:/global:）；精确键优先，裸名两域共用。
func (p EffortPolicy) NoThinkSupported(realm, model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return false
	}
	full := realmKey(realm) + ":" + model
	for _, entry := range p.NoThinkModels {
		if entry == full || entry == model {
			return true
		}
	}
	return false
}

// DefaultEffortFor 返回该模型应使用的网关目标档：先查 "realm:model"，再查裸
// "model"，都没有则用全局 default_effort。返回值为未解析的愿望档（如 "max"），
// 由 ResolveGatewayEffort 落到具体支持档。
func (p EffortPolicy) DefaultEffortFor(realm, model string) string {
	if model == "" {
		return p.DefaultEffort
	}
	model = strings.ToLower(strings.TrimSpace(model))
	if v, ok := p.ModelDefaults[realmKey(realm)+":"+model]; ok {
		return v
	}
	if v, ok := p.ModelDefaults[model]; ok {
		return v
	}
	return p.DefaultEffort
}

// IsEffortLevel 报告 s 是否是可声明的思考档位 / 关闭表达（off、no_think 也算：
// 它们是「关闭」表达，config 侧对全局 default_effort 单独拒绝，其它场景用于
// 区分档位与任意字符串）。no_think 不进 effortRank，不参与任何降级排序。
func IsEffortLevel(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == EffortNoThink {
		return true
	}
	_, ok := effortRank[s]
	return ok
}

// ResolveGatewayEffort 把愿望档（"max" / "high" / …）解析成模型实际支持的档位：
//   - off/none/disabled → "off"（关闭思考，调用方转到 thinking 开关处理）；
//   - ""/"max" → 支持列表中的最高档（列表里没有可识别档位时取最后一项）；
//   - 具体档位 → 支持则原样；不支持取 ≤ 该档的最高支持档；没有更低的正档则取最低
//     **正**档（off 只作为显式目标，不参与降级——否则「要弱一档」会静默变成「关掉思考」）；
//   - 无法识别的愿望档 / 空支持列表 → ""（调用方不改写）。
func ResolveGatewayEffort(want string, supported []string) string {
	want = strings.ToLower(strings.TrimSpace(want))
	// no_think 是隐藏开关而不是可降级档位：与 off 一样不依赖 supported 列表，
	// 也不参与下面的就近降级（它根本不在 effortRank 里）。
	if want == EffortNoThink {
		return EffortNoThink
	}
	if isOffEffort(want) {
		return EffortOff
	}
	if len(supported) == 0 {
		return ""
	}
	if want == "" || want == "max" {
		best, bestRank := "", -1
		for _, s := range supported {
			if idx, ok := effortRank[strings.ToLower(strings.TrimSpace(s))]; ok && idx > bestRank {
				best, bestRank = s, idx
			}
		}
		if best != "" {
			return best
		}
		return supported[len(supported)-1]
	}
	wantRank, known := effortRank[want]
	if !known {
		return ""
	}
	best, bestRank, lowest, lowestRank := "", -1, "", 1<<30
	for _, s := range supported {
		idx, ok := effortRank[strings.ToLower(strings.TrimSpace(s))]
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(s), want) {
			return s
		}
		// off 不是可降级的档位，只作为**显式**的「关闭思考」目标（上面 isOffEffort
		// 已单独处理）。留着它参与降级会造出静默的破坏性行为：glm-5.2 /
		// deepseek-v4-pro 的支持列表是 [off, high, xhigh]，默认档填 medium 或 low
		// 时「没有更低的正档」会落到 off —— 操作员想要弱一档，拿到的是把该模型的
		// 思考完全关掉，而面板上显示的还是 medium。越过 off 后取最低正档（high）。
		// 与 normalizeReasoningEffort 的口径一致：off 只由客户端显式表达。
		if idx == effortRank[EffortOff] {
			continue
		}
		if idx < lowestRank {
			lowest, lowestRank = s, idx
		}
		if idx <= wantRank && idx > bestRank {
			best, bestRank = s, idx
		}
	}
	if best != "" {
		return best
	}
	return lowest
}

// applyEffortPolicy 在 injectThinking 之前执行档位策略，返回本次由网关写入的
// 目标档（"" = 未改写，后续仍走既有 injectThinking/normalize 管线）。
//
// 必须在 injectThinking 之前：作用域 all 要把「关闭」改写成开启 + 带档位，
// 晚于 injectThinking 会被写成 thinking.type=disabled 且删掉档位。
func applyEffortPolicy(obj map[string]any, model string, supported []string, policy *EffortPolicy, realm string) string {
	if policy == nil || !policy.Enabled || model == "" {
		return ""
	}
	target := ResolveGatewayEffort(policy.DefaultEffortFor(realm, model), supported)
	if target == "" {
		return ""
	}
	if target == EffortNoThink {
		return applyNoThinkTarget(obj, model, policy)
	}
	// 「关闭思考」在两种写法里都算客户端显式意图：档位 off/none/disabled，
	// 或 thinking.type=disabled。作用域 level / 客户端优先时一律尊重。
	if effortValueOff(obj) || thinkingDisabled(obj) {
		if policy.ClientPriority || policy.OverrideScope != OverrideScopeAll || target == EffortOff {
			return ""
		}
		stripEffort(obj)
		if th, ok := obj["thinking"].(map[string]any); ok {
			th["type"] = "enabled"
		}
		obj["reasoning_effort"] = target
		log.Printf("thinking policy: 网关优先（scope=all）改写关闭意图 model=%s -> %s", model, target)
		return target
	}
	key, value := effortField(obj)
	if key == "" {
		// 客户端没发档位：补网关默认档（客户端优先模式下同样补——补的是缺失值，
		// 不是覆盖客户端意图）。目标档为 off 时补「关闭思考」。
		if target == EffortOff {
			disableThinking(obj)
			log.Printf("thinking policy: 补网关默认档 model=%s -> off（关闭思考）", model)
			return EffortOff
		}
		obj["reasoning_effort"] = target
		return target
	}
	if policy.ClientPriority {
		return ""
	}
	if target == EffortOff {
		// 目标 off 要改 thinking 开关，scope=level 的约定是「只改档位」，所以 level
		// 下保留客户端显式档位；scope=all 才连开关一起固定成关闭。
		if policy.OverrideScope != OverrideScopeAll {
			return ""
		}
		disableThinking(obj)
		log.Printf("thinking policy: 网关优先（scope=all）目标 off model=%s 改写关闭思考（client=%s）", model, value)
		return EffortOff
	}
	if !strings.EqualFold(strings.TrimSpace(value), target) {
		log.Printf("thinking policy: 网关优先改写 model=%s %s -> %s（client_priority=false）", model, value, target)
	}
	// 两个字段同时出现时只保留客户端实际生效的那个，避免旧值残留在另一字段
	// 被 injectThinking 的 off 判定命中、把请求改成关闭思考。
	stripEffort(obj)
	obj[key] = target
	return target
}

// applyNoThinkTarget 目标 no_think：把请求写成隐藏开关形态（reasoning_effort="no_think"），
// 返回目标档。
//
// 改写时机对齐 off，但「客户端显式关闭」不算需要尊重的冲突——它本来就是关思考，
// 只是表达形态是通用的 off/disabled，网关把它翻译成该模型认的 no_think。
// 客户端发了正档且 client_priority 时保留客户端（与 off 的 level 约定一致）；
// 缺档时照补（补的是缺失值，不覆盖意图）。
func applyNoThinkTarget(obj map[string]any, model string, policy *EffortPolicy) string {
	if effortValueOff(obj) || thinkingDisabled(obj) {
		enableNoThink(obj)
		return EffortNoThink
	}
	if key, _ := effortField(obj); key != "" && policy.ClientPriority {
		return ""
	}
	enableNoThink(obj)
	log.Printf("thinking policy: 目标 no_think（隐藏开关）关闭思考 model=%s", model)
	return EffortNoThink
}

// enableNoThink 把请求体写成 hy4 系列唯一认的关闭形态：reasoning_effort（snake）
// = "no_think"，并删掉一切会被上游当成「开着思考」或干扰判定的残留字段。
//
// 2026-12-11 实测（上游 WorkBuddy 网关，各 3 次重复，completion_thinking_tokens）：
//
//	hy4flash-free / hy4flash：
//	  reasoning_effort="no_think"              → 0/0/0   关闭成功
//	  reasoning_effort="no_think" + thinking   → 0/0/0   （enabled/disabled 都不影响）
//	  顶层 no_think=true（布尔字段）             → 240     无效（半成品写的就是这个）
//	  reasoningEffort（camel）="no_think"       → 149     无效（上游只读 snake）
//	  reasoning_effort="off" / "none"          → 仍有思考 无效
//	  thinking.type="disabled"                 → 仍有思考 无效
//	deepseek-v4.1-flash：
//	  off / none / thinking.type=disabled      → 0/0/0   关闭成功
//	  reasoning_effort="no_think"              → HTTP 400 model_param_invalid
//
// 因此：snake 字段必须写、camel 必须删（残留 high 会被上游当生效档）、顶层 no_think
// 布尔必须删（无效且可能被上游按未知字段处理）、thinking 一并删掉（hy4 不看它，
// 留着只会在多轮/降级链里误导后续管线）。放在 injectThinking 之前调用。
func enableNoThink(obj map[string]any) {
	stripEffort(obj)
	delete(obj, "no_think")
	delete(obj, "thinking")
	obj["reasoning_effort"] = EffortNoThink
}

// translateThinkingOff 按**本次实际出站的模型**把「关闭思考」翻译成该模型认的形态。
//
// 这是模型映射链能真正关掉思考的那一环：客户端按 deepseek 的口径发 off /
// thinking.type=disabled，映射后出站的却是 hy4flash-free —— hy4 不认这两种写法
// （实测仍返回 240 思考 token），若不翻译，客户端「关闭思考」在映射目标上静默失效。
// 反向同理会 400：deepseek 不认 no_think（model_param_invalid）。
//
// 形态对照见 enableNoThink 的实测表。两条规则：
//   - 出站模型在 no_think_models 清单内 + 客户端表达了关闭（off/none/disabled 或
//     thinking.type=disabled）→ 改写成 reasoning_effort="no_think"；
//   - 出站模型不在清单内 + 客户端发的是 no_think → 改写成 off，交给既有管线
//     （deepseek 由 injectThinking 落成 thinking.type=disabled）。
//
// 不碰的情形（都不猜）：客户端没发任何关闭意图、发了正档（尊重客户端档位）。
//
// 独立于 policy.Enabled：这不是「档位策略」而是协议兼容——客户端明确说了要关，
// 网关只是换成该模型听得懂的说法。清单为空时整段零改动（行为与没有该功能一致）。
// 返回是否改写。
func translateThinkingOff(obj map[string]any, model string, policy *EffortPolicy, realm string) bool {
	if policy == nil || model == "" {
		return false
	}
	_, bare := SplitRealmPrefix(model)
	inList := policy.NoThinkSupported(realm, bare)
	if inList {
		if !effortValueOff(obj) && !thinkingDisabled(obj) && !effortValueNoThink(obj) {
			return false
		}
		enableNoThink(obj)
		log.Printf("thinking: 关闭思考翻译为 %s model=%s（该模型不认 off/thinking.disabled）", EffortNoThink, model)
		return true
	}
	// 清单外模型收到 no_think：上游会 400 model_param_invalid（实测 deepseek）。
	// 转成通用 off，由 injectThinking / normalizeReasoningEffort 按各模型口径落地。
	if effortValueNoThink(obj) {
		stripEffort(obj)
		obj["reasoning_effort"] = EffortOff
		log.Printf("thinking: no_think 翻译为 off model=%s（该模型不认 no_think，上游会 400）", model)
		return true
	}
	return false
}

// effortValueNoThink 档位字段是否就是私有值 no_think（snake/camel 都算：
// camel 形态上游同样不生效，但**仍会被上游当非法档位**，故也要识别）。
func effortValueNoThink(obj map[string]any) bool {
	for _, k := range []string{"reasoning_effort", "reasoningEffort"} {
		if v, ok := obj[k].(string); ok && strings.EqualFold(strings.TrimSpace(v), EffortNoThink) {
			return true
		}
	}
	return false
}

// disableThinking 把请求体写成「关闭思考」形态：删掉档位字段（snake/camel 双删），
// thinking.type=disabled。deepseek 的 injectThinking 认这个形态；其它上游对
// thinking.type 的接受度由上游决定（面板只给 canDisableThinking 的模型提供 off 选项）。
func disableThinking(obj map[string]any) {
	stripEffort(obj)
	if th, ok := obj["thinking"].(map[string]any); ok {
		th["type"] = "disabled"
		return
	}
	obj["thinking"] = map[string]any{"type": "disabled"}
}

// effortField 返回请求体里生效的档位字段与值（snake 优先，camel 兜底）。
func effortField(obj map[string]any) (string, string) {
	for _, k := range []string{"reasoning_effort", "reasoningEffort"} {
		if v, ok := obj[k].(string); ok {
			return k, v
		}
	}
	return "", ""
}

// thinkingDisabled 报告客户端是否用 thinking.type=disabled 显式关闭思考。
func thinkingDisabled(obj map[string]any) bool {
	th, ok := obj["thinking"].(map[string]any)
	if !ok {
		return false
	}
	typ, _ := th["type"].(string)
	return strings.EqualFold(strings.TrimSpace(typ), "disabled")
}

// stripEffort 删除 snake/camel 两个档位字段。
func stripEffort(obj map[string]any) {
	delete(obj, "reasoning_effort")
	delete(obj, "reasoningEffort")
}
