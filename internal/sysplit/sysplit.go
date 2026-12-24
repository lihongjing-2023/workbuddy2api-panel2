// Package sysplit 系统提示拆分：把「固定前缀 + 动态段」形态的客户端 system 消息拆成
//
//	system(固定前缀) + X(固定锚点) + 原其余消息 + user(原 system 内的动态段)
//
// 为什么需要它（实测成因，见 request-events 样本）：调用方的 system 提示由「约 31.5KB
// 的静态规则」+「每轮都变的动态段（对话节奏秒数 / 本轮必须优先回应的那句 / 画像记忆
// JSON）」拼成。整条 system 逐字进派生键与出站前缀，于是：
//
//   - 粘性键每轮都变 → 同一个业务会话被轮换到不同账号（session system_only 形同未开）；
//   - 上游前缀缓存按整条 system 对齐 → 动态段一变整段 miss，费用放大一个量级。
//
// 拆分后首条 system 恒为固定前缀：派生键（system_only 口径）与出站前缀同时稳定，
// 动态段挪到**最后一条 user 消息**——离生成位置最近，指令强调效果不降反升。
//
// 边界（保守，坏形态一律不拆、原样透传）：
//   - 只动 messages[0] 且它必须是 role=system/developer + 字符串 content；
//   - 前缀必须是该 system 的**逐字前缀**，动态段（余下部分）去空白后非空才拆；
//     显式前缀下 system 恰好等于前缀时不加动态段消息，只补一条固定锚点后发出
//     （已带锚点的 body 再次拆分幂等返回，不重复插）；
//   - 前缀之后紧跟 role=tool 时不插锚点（tool 结果必须紧跟其 tool_calls，插一条 user
//     会打断配对、上游 400），拆分与末尾追加照常；
//   - 动态段追加在**末尾**（不是插在 tool 结果中间），不破坏 tool 配对；
//   - 一个字符都不改：前缀 + 动态段拼回去逐字等于原 system。
//
// 前缀来源两种：
//   - 显式配置（Prefix 单条 / Prefixes 多条）：逐字匹配，**最长命中优先**；配了显式前缀
//     就不探索，全部不命中即不拆（安全降级），且永不因不匹配而解锁；
//   - 自动探索（显式前缀为空时）：采样若干条**不同**的 system 文本求最长公共前缀（LCP），
//     样本数与长度达阈后锁定；锁定后不再变动（防抖：前缀一抖，粘性键与缓存槽全废），
//     客户端模板真变了（连续多次不匹配）才解锁重新探索。探索只锁**一条**前缀——
//     多套模板并存时请用 Prefixes 显式列举，否则不同模板的样本会把公共前缀拉短。
package sysplit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

const (
	// DefaultAnchor 锚点 X 的默认内容：与 upstream.DefaultCacheWarmAnchor 同值，
	// 让拆分后的前缀与缓存预热串（system 块 + 锚点）字节一致，预热才能落盘命中。
	DefaultAnchor = "start"
	// DefaultExploreSamples 锁定前缀所需的不同 system 样本数。
	DefaultExploreSamples = 3
	// DefaultMinPrefixBytes 前缀短于该字节数不锁定：太短的前缀多半是巧合公共开头
	// （「你」「You are」），拆出来既不省缓存也不稳粘性。
	DefaultMinPrefixBytes = 512
	// DefaultMaxPrefixBytes 采样时保留的 system 头部字节上限（防超长 system 把内存打满）。
	DefaultMaxPrefixBytes = 64 << 10
	// DefaultTailRole 动态段追加到末尾时的角色。
	DefaultTailRole = "user"
	// MaxExplicitPrefixes 显式前缀条数上限（config 层校验用；包内超限部分静默丢弃）。
	// 每条前缀逐字常驻内存，条数要有界。
	MaxExplicitPrefixes = 64
	// maxSamples 样本数硬上限：system 形态太杂（超过它仍达不成长前缀）时不再锁定，
	// 避免无限采样把内存吃满。
	maxSamples = 16
)

// Policy 拆分策略（config system_split 节的运行时形态）。
type Policy struct {
	// Enabled 总开关；false = 整条链路零改动（Split 直接原样返回，连解析都不做）。
	Enabled bool
	// Prefix 单条显式固定前缀（向后兼容字段）；与 Prefixes 合并后一起参与匹配。
	Prefix string
	// Prefixes 多条显式固定前缀：按**最长命中优先**匹配（一条 system 同时命中长短两条
	// 前缀时取长的，动态段更短、前缀缓存更省）。配了任一显式前缀就不探索，
	// 全部不命中即不拆（安全降级），永不因不匹配而解锁。
	Prefixes []string
	// AutoExplore 显式前缀为空时是否自动探索最长公共前缀。
	AutoExplore bool
	// ExploreSamples 锁定前缀所需的不同 system 样本数；<=0 回落默认 3。
	ExploreSamples int
	// MinPrefixBytes 前缀最短字节数；<=0 回落默认 512。
	MinPrefixBytes int
	// MaxPrefixBytes 采样保留的 system 头部字节上限；<=0 回落默认 64KiB。
	MaxPrefixBytes int
	// Anchor 锚点 X 的内容；空白回落 DefaultAnchor。NoAnchor=true 时不插锚点。
	Anchor string
	// NoAnchor 不插锚点（system 之后直接接原其余消息）。
	NoAnchor bool
	// TailRole 动态段追加到末尾的角色；只允许 "user"（见 config 层校验）。
	TailRole string
	// Models 生效模型清单（"realm:model" 精确到域 / 裸 "model" 两域共用）；空 = 全部。
	Models []string
}

// Normalized 返回补全默认值后的副本（显式前缀原样保留：前缀必须逐字匹配，不做 trim）。
func (p Policy) Normalized() Policy {
	if p.ExploreSamples <= 0 {
		p.ExploreSamples = DefaultExploreSamples
	}
	if p.ExploreSamples > maxSamples {
		// 阈值高于样本硬上限时永远达不成：钳到上限，避免「配了等于没配」。
		p.ExploreSamples = maxSamples
	}
	if p.MinPrefixBytes <= 0 {
		p.MinPrefixBytes = DefaultMinPrefixBytes
	}
	if p.MaxPrefixBytes <= 0 {
		p.MaxPrefixBytes = DefaultMaxPrefixBytes
	}
	if p.MaxPrefixBytes < p.MinPrefixBytes {
		p.MaxPrefixBytes = p.MinPrefixBytes
	}
	p.Anchor = strings.TrimSpace(p.Anchor)
	if p.Anchor == "" {
		p.Anchor = DefaultAnchor
	}
	p.TailRole = strings.ToLower(strings.TrimSpace(p.TailRole))
	if p.TailRole == "" {
		p.TailRole = DefaultTailRole
	}
	p.Models = normalizeModels(p.Models)
	return p
}

// explicitPrefixes 合并 Prefix + Prefixes：丢空串、去重、按长度降序（最长命中优先），
// 超 MaxExplicitPrefixes 的部分丢弃。**不做 trim**——前缀必须逐字匹配，客户端模板的
// 首尾空白是内容的一部分。
func (p Policy) explicitPrefixes() []string {
	seen := make(map[string]bool, len(p.Prefixes)+1)
	out := make([]string, 0, len(p.Prefixes)+1)
	add := func(s string) {
		if s == "" || seen[s] || len(out) >= MaxExplicitPrefixes {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	add(p.Prefix)
	for _, s := range p.Prefixes {
		add(s)
	}
	if len(out) == 0 {
		return nil
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// ExplicitPrefixCount 合并 Prefix + Prefixes 后的显式前缀条数（去重、丢空、钳上限）。
// 启动日志与配置校验用：>0 即「配了显式前缀 → 不探索」。
func (p Policy) ExplicitPrefixCount() int { return len(p.explicitPrefixes()) }

// AppliesTo 报告该 (域, 模型) 是否在生效清单里。清单为空 = 全部生效。
func (p Policy) AppliesTo(realm, model string) bool {
	if len(p.Models) == 0 {
		return true
	}
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return false
	}
	full := strings.ToLower(strings.TrimSpace(realm)) + ":" + model
	for _, entry := range p.Models {
		if entry == full || entry == model {
			return true
		}
	}
	return false
}

// normalizeModels 小写、去空白、去重（与 upstream 的清单归一化同口径）。
func normalizeModels(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, entry := range in {
		s := strings.ToLower(strings.TrimSpace(entry))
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

// state 策略与显式前缀的不可变快照（热更新整体替换，读侧只 Load 一次，无数据竞争）。
type state struct {
	policy   Policy
	explicit []string // 已合并去重、按长度降序的显式前缀
}

func newState(p Policy) *state {
	np := p.Normalized()
	return &state{policy: np, explicit: np.explicitPrefixes()}
}

// Splitter 拆分器：策略可热更新，探索状态进程内（重启清零，重新探索）。
type Splitter struct {
	st atomic.Pointer[state]

	mu       sync.Mutex
	samples  []string        // system 头部样本（截断到 MaxPrefixBytes）
	seen     map[string]bool // 样本去重表（键 = **完整** system 文本的摘要）
	mismatch int             // 锁定后连续不匹配次数
	// locked **探索出来的**前缀；nil = 未锁定。显式前缀不写这里（它们随策略快照走，
	// 永不因不匹配而解锁）。
	locked atomic.Pointer[string]
}

// New 构建拆分器。
func New(p Policy) *Splitter {
	s := &Splitter{seen: map[string]bool{}}
	s.st.Store(newState(p))
	return s
}

// Policy 返回当前策略快照（不可变副本）。
func (s *Splitter) Policy() Policy {
	if s == nil {
		return Policy{}
	}
	if st := s.st.Load(); st != nil {
		return st.policy
	}
	return Policy{}
}

// Prefixes 返回当前生效的显式前缀清单（已合并去重、按长度降序；副本）。
func (s *Splitter) Prefixes() []string {
	if s == nil {
		return nil
	}
	st := s.st.Load()
	if st == nil || len(st.explicit) == 0 {
		return nil
	}
	return append([]string(nil), st.explicit...)
}

// SetPolicy 热更新策略：样本与探索锁定状态一并重置（前缀变了，旧的探索结论不再作数）。
func (s *Splitter) SetPolicy(p Policy) {
	if s == nil {
		return
	}
	s.st.Store(newState(p))
	s.mu.Lock()
	s.samples, s.seen, s.mismatch = nil, map[string]bool{}, 0
	s.mu.Unlock()
	s.locked.Store(nil)
}

// Prefix 返回**探索**锁定的前缀；ok=false 表示尚未锁定（探索未达阈 / 未启用探索 /
// 配了显式前缀——显式前缀用 Prefixes() 读）。
func (s *Splitter) Prefix() (string, bool) {
	if s == nil {
		return "", false
	}
	if v := s.locked.Load(); v != nil {
		return *v, true
	}
	return "", false
}

// Split 按策略拆分请求体。返回 (新 body, 是否拆分)；未拆分时新 body 就是入参原值。
//
// realm/model 只用于生效清单判定（清单为空时无关紧要）。任何不满足保守条件的形态
// 一律原样返回，绝不失败。
func (s *Splitter) Split(body []byte, realm, model string) ([]byte, bool) {
	if s == nil || len(body) == 0 {
		return body, false
	}
	st := s.st.Load()
	if st == nil || !st.policy.Enabled {
		return body, false
	}
	p := st.policy
	if !p.AppliesTo(realm, model) {
		return body, false
	}
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return body, false
	}
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return body, false
	}
	first, ok := msgs[0].(map[string]any)
	if !ok {
		return body, false
	}
	role, _ := first["role"].(string)
	if !isSystemRole(role) {
		return body, false
	}
	text, ok := first["content"].(string)
	if !ok || text == "" {
		return body, false
	}
	prefix := s.resolve(text, st)
	if prefix == "" || !strings.HasPrefix(text, prefix) {
		return body, false
	}
	tail := text[len(prefix):]
	insertAnchor := !p.NoAnchor && !nextIsTool(msgs, 1)
	exactExplicit := false
	if strings.TrimSpace(tail) == "" {
		// 剩余部分去空白后为空：默认不拆。例外是**显式配置**前缀且 system 恰好
		// 等于前缀（tail 为空）——既然手工配了前缀要拆，就只补一条固定锚点后发出，
		// 让前缀以 user 结尾（上游前缀缓存/预热才认）；无动态段可挪，不追加空消息。
		// 自动探索路径没有这个例外（探索锁定的前缀等于整条 system 时无意义）。
		if tail != "" || len(st.explicit) == 0 || !insertAnchor || anchorAt(msgs, 1, p.Anchor) {
			return body, false
		}
		exactExplicit = true
	}
	out := make([]any, 0, len(msgs)+2)
	head := make(map[string]any, len(first))
	for k, v := range first {
		head[k] = v
	}
	head["content"] = prefix
	out = append(out, head)
	if insertAnchor {
		out = append(out, map[string]any{"role": "user", "content": p.Anchor})
	}
	out = append(out, msgs[1:]...)
	if !exactExplicit {
		out = append(out, map[string]any{"role": p.TailRole, "content": tail})
	}
	obj["messages"] = out
	nb, err := json.Marshal(obj)
	if err != nil {
		return body, false
	}
	return nb, true
}

// resolve 取得本次应使用的前缀（空串 = 本次不拆）。
func (s *Splitter) resolve(text string, st *state) string {
	// 显式前缀优先：按长度降序取第一条命中（最长命中 = 动态段最短、缓存最省）。
	// 配了显式前缀就不探索、也不解锁——配置是权威，全部不命中即不拆。
	if len(st.explicit) > 0 {
		for _, prefix := range st.explicit {
			if strings.HasPrefix(text, prefix) {
				return prefix
			}
		}
		return ""
	}
	if v := s.locked.Load(); v != nil {
		if strings.HasPrefix(text, *v) {
			return *v
		}
		// 探索出来的前缀连续多次不匹配才解锁重探索（客户端换了模板），
		// 避免单条异形请求把稳定前缀打掉。
		s.mu.Lock()
		s.mismatch++
		unlock := s.mismatch >= st.policy.ExploreSamples
		if unlock {
			s.samples, s.seen, s.mismatch = nil, map[string]bool{}, 0
		}
		s.mu.Unlock()
		if unlock {
			s.locked.Store(nil)
		}
		return ""
	}
	if !st.policy.AutoExplore {
		return ""
	}
	return s.explore(text, st.policy)
}

// explore 采样并尝试锁定最长公共前缀；未达阈返回空串。
func (s *Splitter) explore(text string, p Policy) string {
	sample := text
	if len(sample) > p.MaxPrefixBytes {
		sample = trimToRuneBoundary(sample[:p.MaxPrefixBytes])
	}
	// 去重按**完整**文本的摘要算：两条 system 只在采样上限之外不同（截断后样本相同）
	// 仍是两条不同的样本，否则超长 system 会被截断成同一个样本、永远凑不够样本数。
	sum := sha256.Sum256([]byte(text))
	key := hex.EncodeToString(sum[:16])

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[key] {
		return "" // 同一条 system 已采样过：不重复计数
	}
	if len(s.samples) >= maxSamples {
		// system 形态太杂（样本已到硬上限仍凑不出够长的公共前缀）：不再采样，
		// 内存有界，且不锁定——乱拆比不拆更糟。
		return ""
	}
	s.seen[key] = true
	s.samples = append(s.samples, sample)
	if len(s.samples) < p.ExploreSamples {
		return ""
	}
	lcp := s.samples[0]
	for _, sm := range s.samples[1:] {
		lcp = commonPrefix(lcp, sm)
		if lcp == "" {
			return ""
		}
	}
	lcp = trimToRuneBoundary(lcp)
	if len(lcp) < p.MinPrefixBytes {
		return ""
	}
	s.locked.Store(&lcp)
	s.samples, s.seen = nil, map[string]bool{} // 锁定即释放样本
	return lcp
}

// commonPrefix 返回 a、b 的最长公共前缀（字节级）。
func commonPrefix(a, b string) string {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return a[:i]
}

// trimToRuneBoundary 把末尾被切断的多字节字符回退到字符边界（UTF-8 安全）。
// 只在尾部不构成完整 rune 时才裁剪——完整字符的末字节本就是续字节，不能按
// RuneStart 判（那样会把好端端的字符削掉）。
func trimToRuneBoundary(s string) string {
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		if r == utf8.RuneError && size <= 1 {
			s = s[:len(s)-1]
			continue
		}
		break
	}
	return s
}

// isSystemRole 报告角色是否承载系统提示（上游 role 白名单不含 developer，出站会归一，
// 这里两种都认）。
func isSystemRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "system", "developer":
		return true
	}
	return false
}

// anchorAt 报告 msgs[idx] 是否就是拆分插入的固定锚点消息（仅 role/content 两键）。
// 幂等守卫：显式前缀下 system 已等于前缀的 body 再拆时，紧邻 system 的锚点已在位，
// 不能重复插入第二条锚点。
func anchorAt(msgs []any, idx int, anchor string) bool {
	if idx >= len(msgs) {
		return false
	}
	m, ok := msgs[idx].(map[string]any)
	if !ok || len(m) != 2 {
		return false
	}
	role, _ := m["role"].(string)
	content, _ := m["content"].(string)
	return strings.TrimSpace(role) == "user" && content == anchor
}

// nextIsTool 报告 msgs[idx] 是否为 tool 结果消息（越界返回 false）。
func nextIsTool(msgs []any, idx int) bool {
	if idx >= len(msgs) {
		return false
	}
	m, ok := msgs[idx].(map[string]any)
	if !ok {
		return false
	}
	role, _ := m["role"].(string)
	return strings.EqualFold(strings.TrimSpace(role), "tool")
}
