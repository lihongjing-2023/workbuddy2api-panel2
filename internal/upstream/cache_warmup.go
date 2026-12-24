// cache_warmup.go 缓存预热（隐藏开关式模型清单，见 config cache_warmup.models）。
//
// 背景：调用方每次请求带一条约 13000 token 的固定 system 提示，上游前缀缓存按
// 128 token 对齐、命中量 = 已落盘前缀长度；只有「作为完整请求发出过、且以 user
// 消息结尾」的串才会落盘，纯 system 或以 assistant 结尾的串都不落盘。于是固定
// system 前缀在冷号上必然 miss。
//
// 做法（实测口径）：
//  1. 固定锚点：出站 messages 在**前导 system 块之后**插一条固定不变的 user 消息
//     （默认 content="start"）。所有请求统一构造成 [system..., ANCHOR, ...真实消息]，
//     锚点字节级一致、绝不带时间戳/nonce/随机 ID——前缀一变缓存即视为新串。
//  2. 热度（跨账号）：按 (域, 模型, system 块哈希) 记 {count, windowStart}。同一
//     system 前缀在窗口内出现 ≥N 次即视为「热前缀」——A 号预热过之后，B 号路由到
//     同一模型 + 同一 system 哈希时直接继承这份热度。
//  3. 预热状态（按账号）：上游前缀缓存按账号隔离，A 号落盘的前缀对 B 号无效，
//     故 prewarmed/warming 记在 (账号, 域, 模型, system 哈希) 上。
//  4. **先预热再发真实请求**：本次出站的账号还没预热过该前缀、且前缀已热 →
//     先发预热串（messages=[system..., ANCHOR]、max_tokens=1、关思考），再发真实
//     请求（system + ANCHOR + 真实消息）。预热连发 2 次：第 1 次落盘，第 2 次确认
//     命中（hit>0 才算成功，成功后 prewarmed=true）。
//  5. 兜底：真实请求回来仍是 hit=0（预热失败/被并发跳过）且前缀已热 → 异步补一次
//     预热；本次 hit>0 直接标记 prewarmed（缓存本来就在工作）。
//  6. system 内容变化 → 哈希变化 → 新条目、计数归零、重新预热。
//
// 边界：
//   - 只对 cache_warmup.models 清单内的模型生效（清单为空 = 整条链路零改动，
//     prepareBody 不多做一次解析）。
//   - 请求没有前导 system 消息 → 不插锚点、不计数（没有可预热的前缀）。
//   - 预热是网关自发请求，走 sendPrepared（不重新过 prepareBody，避免思考档位
//     策略把「关思考」改写掉、也避免锚点被会话字段标注成每请求不同的字节），
//     标记 AgentType=auxiliary，不占号池在途名额、不进请求日志。
//   - 预热失败一律只记日志：绝不因此让真实请求失败或变慢（同步预热有超时上限）。
package upstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

const (
	// DefaultCacheWarmAnchor 锚点默认内容。实测 start / hi / [warmup] 效果相同，
	// 取一个固定非空值即可（空串不落盘，assistant 角色也不落盘）。
	DefaultCacheWarmAnchor = "start"
	// DefaultCacheWarmThreshold 触发预热的出现次数（建议 3）。
	DefaultCacheWarmThreshold = 3
	// DefaultCacheWarmWindowSeconds 计数时间窗（建议 60s）。
	DefaultCacheWarmWindowSeconds = 60

	// cacheWarmTimeout 一次预热（落盘 + 确认）总超时。
	cacheWarmTimeout = 60 * time.Second
	// cacheWarmMaxEntries 热度/状态条目上限，超出按最久未用淘汰
	// （防 system 千变万化把内存打满）。
	cacheWarmMaxEntries = 256
	// cacheWarmMaxRunning 同时在跑的预热上限，避免预热风暴。
	cacheWarmMaxRunning = 4
	// cacheWarmBodyLimit 读预热响应体的上限（只取 usage，不需要全文）。
	cacheWarmBodyLimit = 4 << 20
)

// cacheWarmFailBackoff 预热连续失败后的退避序列（第 N 次失败取第 N 项，封顶最后一项）。
// 只在「确认没命中」时推进；成功即清零。见 cacheWarmAcct.fails。
var cacheWarmFailBackoff = []time.Duration{
	time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute,
}

// cacheWarmNoKeyLogEvery 「出站缺 prompt_cache_key」告警的限频周期（每个 域|模型 一条）。
const cacheWarmNoKeyLogEvery = 10 * time.Minute

// cacheWarmMinPinyinPrefixBytes 「必败预热」的字节门槛（只用于失败日志里的提示，
// 不改变预热行为）：实测上游只对总长 ≥约 1024 token 的请求落盘，中英混排约 3 字节/token，
// 取 3072 作为「肯定太短」的保守边界。
const cacheWarmMinPinyinPrefixBytes = 3072

// CacheWarmupPolicy 缓存预热策略（config cache_warmup 节的运行时形态）。
//
// 字段带 json tag：面板保存后按 config 原样落盘/回显，热更新走同一个结构。
type CacheWarmupPolicy struct {
	// Enabled 总开关；false = 不插锚点、不计数、不预热（行为与没有该功能一致）。
	Enabled bool `json:"enabled"`
	// Models 手动维护的预热模型清单（"realm:model" 精确到域 / 裸 "model" 两域共用）。
	// 与 thinking.no_think_models 同语法、同归一化口径。
	Models []string `json:"models,omitempty"`
	// Anchor 锚点内容；空回落 DefaultCacheWarmAnchor。
	Anchor string `json:"anchor,omitempty"`
	// Threshold 时间窗内出现多少次才触发预热；<=0 回落 DefaultCacheWarmThreshold。
	Threshold int `json:"threshold,omitempty"`
	// WindowSeconds 计数时间窗（秒）；<=0 回落 DefaultCacheWarmWindowSeconds。
	WindowSeconds int `json:"window_seconds,omitempty"`
}

// Normalized 返回规范化副本（默认值补全 + 清单小写去重）。Client 存的是规范化结果。
func (p CacheWarmupPolicy) Normalized() CacheWarmupPolicy {
	p.Anchor = strings.TrimSpace(p.Anchor)
	if p.Anchor == "" {
		p.Anchor = DefaultCacheWarmAnchor
	}
	if p.Threshold <= 0 {
		p.Threshold = DefaultCacheWarmThreshold
	}
	if p.WindowSeconds <= 0 {
		p.WindowSeconds = DefaultCacheWarmWindowSeconds
	}
	p.Models = normalizeRealmModelList(p.Models)
	return p
}

// AppliesTo 报告该模型是否在预热清单里。入参可带 realm 前缀；精确键优先，裸名两域共用。
func (p CacheWarmupPolicy) AppliesTo(realm, model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return false
	}
	full := realmKey(realm) + ":" + model
	for _, entry := range p.Models {
		if entry == full || entry == model {
			return true
		}
	}
	return false
}

func (p CacheWarmupPolicy) window() time.Duration {
	return time.Duration(p.WindowSeconds) * time.Second
}

// cacheWarmPrefix 一条可预热的前缀：前导 system 块 + 锚点（出站形态，原样复用，
// 保证预热串与真实请求的前缀字节一致）。
type cacheWarmPrefix struct {
	systemMsgs []any
	anchorMsg  map[string]any
	cacheKey   string // 本次出站的 prompt_cache_key（预热沿用同一槽位）
	model      string
	realm      string
}

// cacheWarmHot 一个 (域, 模型, system 块) 的跨账号热度。
type cacheWarmHot struct {
	count       int
	windowStart time.Time
	lastSeen    time.Time
	prefix      cacheWarmPrefix
}

// cacheWarmAcct 一个 (账号, 域, 模型, system 块) 的预热状态。
type cacheWarmAcct struct {
	prewarmed bool
	warming   bool
	// fails / failUntil 预热连续失败后的退避状态。
	//
	// 为什么需要：有些前缀**注定预热不成功**——实测（2026-12-12）上游只对「总长
	// ≥约 1024 token」的请求落盘：同一个 system 前缀 + 短 user 的请求连发三次都
	// 命中 0，而同一前缀 + 长 user（prompt ≥1024）第一次写完第二次就命中。于是
	// 「固定前缀只有几百 token」的预热串永远落不了盘，而旧逻辑只清 warming、不记
	// 失败，**每个请求都白烧 2 次预热调用**，日志刷满「第 2 次预热未命中 → 兜底
	// 预热」的循环。这里按 1m/5m/15m/30m 退避，止住风暴；短前缀的提示见失败日志。
	fails     int
	failUntil time.Time
}

// cacheWarmPlan 「本次出站前需要先预热」的执行计划（非 nil 时由 ChatStreamContext 同步执行）。
type cacheWarmPlan struct {
	acctKey string
	prefix  cacheWarmPrefix
	policy  *CacheWarmupPolicy
}

// SetCacheWarmupPolicy 热更新预热策略；nil = 关闭（行为退回没有该功能）。
// 策略变化时清空计数表：清单/锚点/阈值换了，旧的预热结论不再作数。
func (c *Client) SetCacheWarmupPolicy(p *CacheWarmupPolicy) {
	if c == nil {
		return
	}
	c.cacheWarmMu.Lock()
	c.cacheWarmHot = map[string]*cacheWarmHot{}
	c.cacheWarmAcct = map[string]*cacheWarmAcct{}
	c.cacheWarmLast = map[string]string{}
	c.cacheWarmMu.Unlock()
	if p == nil || !p.Enabled {
		c.cacheWarmPolicy.Store(nil)
		return
	}
	out := p.Normalized()
	c.cacheWarmPolicy.Store(&out)
}

// CacheWarmupPolicy 返回当前策略快照（可能为 nil）；返回指针指向不可变副本。
func (c *Client) CacheWarmupPolicy() *CacheWarmupPolicy {
	if c == nil {
		return nil
	}
	return c.cacheWarmPolicy.Load()
}

// applyCacheWarmAnchor 在**已改写好的出站 body** 上插锚点并登记热度/账号状态。
//
// 放在 prepareBody 尾部（prepareBodyOpt 之后）而不是管线内部：锚点必须晚于会话
// 轮级字段注入——stampCurrentTurn 会给「最后一条 user 消息」写每请求不同的
// conversationRequestId，锚点一旦被标注就不是字节级稳定的前缀了。
// 策略未启用或模型不在清单内时直接原样返回（零额外解析）。
//
// 第二个返回值非 nil 表示「本账号该前缀还没预热过、且前缀已热」，调用方应在
// 发真实请求**之前**先跑一次预热。
func (c *Client) applyCacheWarmAnchor(prepared []byte, realm, uid string) ([]byte, *cacheWarmPlan) {
	if c == nil {
		return prepared, nil
	}
	p := c.cacheWarmPolicy.Load()
	if p == nil || len(prepared) == 0 {
		return prepared, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(prepared, &obj); err != nil {
		return prepared, nil
	}
	model, _ := obj["model"].(string)
	_, bare := SplitRealmPrefix(model)
	if !p.AppliesTo(realm, bare) {
		return prepared, nil
	}
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return prepared, nil
	}
	sysEnd := leadingSystemCount(msgs)
	if sysEnd == 0 {
		// 没有可预热的前缀：不插锚点、不计数。
		return prepared, nil
	}
	// 出站没有 prompt_cache_key 时跳过预热：无法保证预热串与真实请求落在同一个
	// 缓存槽（上游按该字段区分缓存槽），插锚点、记热度、发预热串都可能是白烧。
	cacheKey := strField(obj, "prompt_cache_key")
	if cacheKey == "" {
		c.warnMissingCacheKey(realm, bare)
		return prepared, nil
	}
	systemMsgs := make([]any, 0, sysEnd)
	systemMsgs = append(systemMsgs, msgs[:sysEnd]...)
	// 只有 system 的请求（sysEnd == len(msgs)）没有后续消息，下标要先判越界。
	var following map[string]any
	if sysEnd < len(msgs) {
		following, _ = msgs[sysEnd].(map[string]any)
	}
	if following != nil {
		if role, _ := following["role"].(string); strings.EqualFold(strings.TrimSpace(role), "tool") {
			// system 块后紧跟 tool 结果：在它前面插一条 user 消息会把「tool 结果必须
			// 紧跟其 tool_calls」打断（上游 400）。宁可这一条不预热，也不把真实流量打挂。
			return prepared, nil
		}
	}
	anchor := map[string]any{"role": "user", "content": p.Anchor}
	if following != nil && isAnchorMessage(following, p.Anchor) {
		// 已是同内容锚点（重试/续写路径重建 body 时会走到）：沿用既有那条，
		// 不再插第二条——两条锚点会让前缀与预热串对不上。
		anchor = following
	} else {
		next := make([]any, 0, len(msgs)+1)
		next = append(next, msgs[:sysEnd]...)
		next = append(next, anchor)
		next = append(next, msgs[sysEnd:]...)
		obj["messages"] = next
	}
	prefix := cacheWarmPrefix{
		systemMsgs: systemMsgs,
		anchorMsg:  anchor,
		cacheKey:   cacheKey,
		model:      bare,
		realm:      realmKey(realm),
	}
	plan := c.noteCacheWarmPrepared(uid, prefix, p)
	out, err := json.Marshal(obj)
	if err != nil {
		return prepared, nil
	}
	return out, plan
}

// leadingSystemCount 前导 system 消息条数（role 大小写不敏感；normalizeRoles 已把
// developer 归一成 system）。
func leadingSystemCount(msgs []any) int {
	n := 0
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			break
		}
		role, _ := m["role"].(string)
		if !strings.EqualFold(strings.TrimSpace(role), "system") {
			break
		}
		n++
	}
	return n
}

// isAnchorMessage 该消息是否就是锚点（user 角色 + 内容与锚点逐字节相同）。
func isAnchorMessage(m map[string]any, anchor string) bool {
	role, _ := m["role"].(string)
	if !strings.EqualFold(strings.TrimSpace(role), "user") {
		return false
	}
	content, ok := m["content"].(string)
	return ok && content == anchor
}

// cacheWarmHash 前导 system 块的稳定哈希（键的组成部分）。
func cacheWarmHash(systemMsgs []any) string {
	raw, err := json.Marshal(systemMsgs)
	if err != nil {
		raw = []byte{}
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// cacheWarmHotKey 热度键：域 + 模型 + system 哈希（跨账号共享）。
func cacheWarmHotKey(realm, model, hash string) string {
	return realmKey(realm) + "|" + strings.ToLower(strings.TrimSpace(model)) + "|" + hash
}

// cacheWarmAcctKey 账号级状态键：账号 + 域 + 模型 + system 哈希。
// 账号是硬隔离因子：上游前缀缓存按账号隔离，A 号落盘的前缀对 B 号无效。
func cacheWarmAcctKey(uid, realm, model, hash string) string {
	return uid + "|" + cacheWarmHotKey(realm, model, hash)
}

func cacheWarmLastKey(uid, realm, model string) string {
	return uid + "|" + realmKey(realm) + "|" + strings.ToLower(strings.TrimSpace(model))
}

// noteCacheWarmPrepared 登记一次「该 system 前缀又出现了一次」，返回是否需要在
// 发真实请求前先预热（热度达阈 + 本账号未预热 + 无在途预热 + 未超并发上限）。
func (c *Client) noteCacheWarmPrepared(uid string, prefix cacheWarmPrefix, p *CacheWarmupPolicy) *cacheWarmPlan {
	hash := cacheWarmHash(prefix.systemMsgs)
	hotKey := cacheWarmHotKey(prefix.realm, prefix.model, hash)
	acctKey := cacheWarmAcctKey(uid, prefix.realm, prefix.model, hash)
	now := time.Now()

	c.cacheWarmMu.Lock()
	defer c.cacheWarmMu.Unlock()
	if c.cacheWarmHot == nil {
		c.cacheWarmHot = map[string]*cacheWarmHot{}
		c.cacheWarmAcct = map[string]*cacheWarmAcct{}
		c.cacheWarmLast = map[string]string{}
	}
	hot := c.cacheWarmHot[hotKey]
	if hot == nil {
		if len(c.cacheWarmHot) >= cacheWarmMaxEntries {
			c.evictCacheWarmLocked(now, p.window())
		}
		hot = &cacheWarmHot{}
		c.cacheWarmHot[hotKey] = hot
	}
	if hot.windowStart.IsZero() || now.Sub(hot.windowStart) > p.window() {
		// 窗口过期：计数归零重算。
		hot.count = 0
		hot.windowStart = now
	}
	hot.count++
	hot.lastSeen = now
	hot.prefix = prefix

	acct := c.cacheWarmAcct[acctKey]
	if acct == nil {
		acct = &cacheWarmAcct{}
		c.cacheWarmAcct[acctKey] = acct
	}
	c.cacheWarmLast[cacheWarmLastKey(uid, prefix.realm, prefix.model)] = acctKey

	if hot.count < p.Threshold || acct.prewarmed || acct.warming || now.Before(acct.failUntil) {
		return nil
	}
	if c.cacheWarmRunning.Load() >= cacheWarmMaxRunning {
		return nil
	}
	acct.warming = true
	c.cacheWarmRunning.Add(1)
	return &cacheWarmPlan{acctKey: acctKey, prefix: prefix, policy: p}
}

// evictCacheWarmLocked 淘汰：先删窗口外的最久未用条目，仍超限则删最久未用的一条。
func (c *Client) evictCacheWarmLocked(now time.Time, window time.Duration) {
	var oldestKey string
	var oldest time.Time
	for k, e := range c.cacheWarmHot {
		if now.Sub(e.lastSeen) > 10*window {
			delete(c.cacheWarmHot, k)
			continue
		}
		if oldestKey == "" || e.lastSeen.Before(oldest) {
			oldestKey, oldest = k, e.lastSeen
		}
	}
	if len(c.cacheWarmHot) >= cacheWarmMaxEntries && oldestKey != "" {
		delete(c.cacheWarmHot, oldestKey)
	}
}

// prewarmBeforeSend 在发真实请求**之前**同步预热一次（调用方已判定需要）。
//
// 失败只记日志：预热是尽力而为，绝不能因此让真实请求失败或无限期挂起
// （总时长受 cacheWarmTimeout 约束，且跟随调用方 ctx——客户端断连即中止）。
func (c *Client) prewarmBeforeSend(ctx context.Context, a *auth.Auth, meta ChatMeta, plan *cacheWarmPlan) {
	if plan == nil || a == nil {
		return
	}
	defer c.finishCacheWarm(plan.acctKey)
	log.Printf("INFO: [warmup] 出站前预热 model=%s realm=%s uid=%s（前缀已热，本账号未预热）",
		plan.prefix.model, plan.prefix.realm, shortUIDForLog(a.UID))
	wctx, cancel := context.WithTimeout(ctx, cacheWarmTimeout)
	defer cancel()
	if c.runCacheWarmup(wctx, a, meta, plan.prefix, plan.policy) {
		c.markCacheWarmed(plan.acctKey)
	} else {
		c.markCacheWarmFailed(plan.acctKey, prefixBytesOf(plan.prefix))
	}
}

// finishCacheWarm 收尾：清 warming、释放在途名额。
func (c *Client) finishCacheWarm(acctKey string) {
	c.cacheWarmRunning.Add(-1)
	c.cacheWarmMu.Lock()
	if cur := c.cacheWarmAcct[acctKey]; cur != nil {
		cur.warming = false
	}
	c.cacheWarmMu.Unlock()
}

func (c *Client) markCacheWarmed(acctKey string) {
	c.cacheWarmMu.Lock()
	if cur := c.cacheWarmAcct[acctKey]; cur != nil {
		cur.prewarmed = true
		// 成功即清零退避：下一轮若再失败，从最短间隔重来。
		cur.fails = 0
		cur.failUntil = time.Time{}
	}
	c.cacheWarmMu.Unlock()
}

// markCacheWarmFailed 记一次「预热没有确认命中」，按序列退避。
//
// 触发场景几乎总是同一个：出站 body 没有 prompt_cache_key（上游不启用前缀缓存），
// 或者上游这条链路不支持前缀缓存。退避只为止血——不让每个请求都白烧 2 次预热调用、
// 把日志刷成循环；根因靠 warnMissingCacheKey 那条 WARN 定位。
func (c *Client) markCacheWarmFailed(acctKey string, prefixBytes int) {
	now := time.Now()
	c.cacheWarmMu.Lock()
	cur := c.cacheWarmAcct[acctKey]
	if cur == nil {
		c.cacheWarmMu.Unlock()
		return
	}
	cur.fails++
	backoff := cacheWarmFailBackoff[len(cacheWarmFailBackoff)-1]
	if cur.fails <= len(cacheWarmFailBackoff) {
		backoff = cacheWarmFailBackoff[cur.fails-1]
	}
	cur.failUntil = now.Add(backoff)
	fails := cur.fails
	c.cacheWarmMu.Unlock()
	// 短前缀是「必败预热」：上游只对总长 ≥约 1024 token 的请求落盘（实测同一个
	// system 前缀 + 短 user 连发三次都 0 命中，换成 ≥1024 token 的请求第二次就中）。
	// 这种情况直接点出来，避免把「前缀太短」误读成「账号/网关有问题」。
	hint := ""
	if prefixBytes > 0 && prefixBytes < cacheWarmMinPinyinPrefixBytes {
		hint = fmt.Sprintf("；该前缀仅 %d 字节，低于上游 ≈1024 token 的落盘门槛，预热必然失败——考虑关掉这条前缀的预热（或让请求本身带上更长的上下文）", prefixBytes)
	}
	log.Printf("WARN: [warmup] 预热未确认命中（连续第 %d 次），%s 内不再尝试%s",
		fails, backoff, hint)
}

// warnMissingCacheKey 出站 body 没有 prompt_cache_key 时的限频告警（每个 域|模型 一条/10m）。
//
// 为什么值得单独立一条日志：上游只在请求带该字段时才启用前缀缓存，缺了它表现是
// 「真实请求 cache=0%、预热每轮『第 2 次未命中 has=false』、兜底预热无限重试」。
// 之前这个形态在日志里没有任何指向，只能靠猜。
func (c *Client) warnMissingCacheKey(realm, model string) {
	key := realmKey(realm) + "|" + strings.ToLower(strings.TrimSpace(model))
	now := time.Now()
	c.cacheWarmMu.Lock()
	if c.cacheWarmNoKey == nil {
		c.cacheWarmNoKey = map[string]time.Time{}
	}
	last, seen := c.cacheWarmNoKey[key]
	if seen && now.Sub(last) < cacheWarmNoKeyLogEvery {
		c.cacheWarmMu.Unlock()
		return
	}
	c.cacheWarmNoKey[key] = now
	c.cacheWarmMu.Unlock()
	log.Printf("WARN: [warmup] 出站 body 没有 prompt_cache_key（model=%s realm=%s），已跳过锚点与预热：无法保证预热串与真实请求共用同一缓存槽（浏览器/中转少了该字段时才会走到这里）",
		model, realmKey(realm))
}

// runCacheWarmup 连发 2 次预热：第 1 次落盘，第 2 次确认命中（hit>0 才算成功）。
// 返回是否确认命中。
func (c *Client) runCacheWarmup(ctx context.Context, a *auth.Auth, meta ChatMeta, prefix cacheWarmPrefix, p *CacheWarmupPolicy) bool {
	body, err := c.buildCacheWarmBody(prefix)
	if err != nil {
		log.Printf("WARN: [warmup] 构造预热请求失败 model=%s: %v", prefix.model, err)
		return false
	}
	warmMeta := meta
	warmMeta.Model = prefix.model
	warmMeta.AgentType = AgentTypeAuxiliary
	for i := 0; i < 2; i++ {
		rc, status, respBody, err := c.sendPrepared(ctx, a, body, "", warmMeta, nil)
		if err != nil || status >= 400 || rc == nil {
			log.Printf("WARN: [warmup] 第 %d 次预热失败 model=%s status=%d err=%v body=%s",
				i+1, prefix.model, status, err, truncate(string(respBody), 200))
			return false
		}
		raw, rerr := io.ReadAll(io.LimitReader(rc, cacheWarmBodyLimit))
		rc.Close()
		if rerr != nil {
			log.Printf("WARN: [warmup] 第 %d 次预热读流失败 model=%s: %v", i+1, prefix.model, rerr)
			return false
		}
		if i == 0 {
			// 第 1 次只负责落盘，命中与否都继续发第 2 次。
			continue
		}
		hit, ok := warmupHitTokens(raw)
		if !ok || hit <= 0 {
			log.Printf("WARN: [warmup] 第 2 次预热未命中 model=%s（hit=%d has=%v）：前缀未落盘，窗口后可重试", prefix.model, hit, ok)
			return false
		}
		log.Printf("INFO: [warmup] 预热完成 model=%s realm=%s（确认命中 hit=%d）", prefix.model, prefix.realm, hit)
		return true
	}
	return false
}

// NoteCacheWarmupOutcome 上游响应回来后由 handler 报告本次缓存命中量（兜底路径）。
//
//   - hit>0：缓存本来就在工作 → 标记该账号已预热，后续不再重复预热；
//   - hit==0 且前缀已热、本账号仍未预热、无在途预热 → 异步补一次预热
//     （出站前预热失败/被并发上限跳过时的补救）；
//   - usage 没给缓存字段 → 不动作（无法判定命中与否）。
func (c *Client) NoteCacheWarmupOutcome(a *auth.Auth, realm, model string, meta ChatMeta, hitTokens int64, hasHit bool) {
	if c == nil || a == nil || !hasHit {
		return
	}
	p := c.cacheWarmPolicy.Load()
	if p == nil {
		return
	}
	_, bare := SplitRealmPrefix(model)
	// 计数条目按**实际出站账号的域**登记（prepareBody 用的是 a.Realm()），
	// 这里必须同口径查表，否则路由域与账号域不一致时永远查不到条目、预热永不触发。
	if r := a.Realm(); r != "" {
		realm = r
	}
	if !p.AppliesTo(realm, bare) {
		return
	}
	lastKey := cacheWarmLastKey(a.UID, realm, bare)

	c.cacheWarmMu.Lock()
	acctKey := c.cacheWarmLast[lastKey]
	acct := c.cacheWarmAcct[acctKey]
	if acct == nil {
		c.cacheWarmMu.Unlock()
		return
	}
	if hitTokens > 0 {
		acct.prewarmed = true
		acct.fails, acct.failUntil = 0, time.Time{}
		c.cacheWarmMu.Unlock()
		return
	}
	if acct.prewarmed || acct.warming || time.Now().Before(acct.failUntil) ||
		c.cacheWarmRunning.Load() >= cacheWarmMaxRunning {
		c.cacheWarmMu.Unlock()
		return
	}
	// 找到该账号条目对应的热度记录（取前缀快照）；不热就不补预热。
	hot := c.hotForAcctLocked(acctKey)
	if hot == nil || hot.count < p.Threshold {
		c.cacheWarmMu.Unlock()
		return
	}
	acct.warming = true
	c.cacheWarmRunning.Add(1)
	prefix := hot.prefix
	c.cacheWarmMu.Unlock()

	log.Printf("INFO: [warmup] 兜底预热 model=%s realm=%s uid=%s（出站前未预热，本次 hit=0）",
		bare, realmKey(realm), shortUIDForLog(a.UID))
	go func() {
		defer c.finishCacheWarm(acctKey)
		ctx, cancel := context.WithTimeout(context.Background(), cacheWarmTimeout)
		defer cancel()
		if c.runCacheWarmup(ctx, a, meta, prefix, p) {
			c.markCacheWarmed(acctKey)
		} else {
			c.markCacheWarmFailed(acctKey, prefixBytesOf(prefix))
		}
	}()
}

// prefixBytesOf 前导 system 块的字节数（短前缀提示用；非字符串内容记 0）。
func prefixBytesOf(prefix cacheWarmPrefix) int {
	n := 0
	for _, raw := range prefix.systemMsgs {
		if m, ok := raw.(map[string]any); ok {
			if s, ok := m["content"].(string); ok {
				n += len(s)
			}
		}
	}
	return n
}

// hotForAcctLocked 按账号键反查热度条目（键的后三段就是热度键）。
// 调用方必须已持锁。
func (c *Client) hotForAcctLocked(acctKey string) *cacheWarmHot {
	idx := strings.Index(acctKey, "|")
	if idx < 0 {
		return nil
	}
	return c.cacheWarmHot[acctKey[idx+1:]]
}

// buildCacheWarmBody 构造预热串：messages=[system..., ANCHOR]、max_tokens=1、关思考。
//
// 关闭思考的形态按模型分流（不可混用）：清单内（thinking.no_think_models）的模型
// 写 reasoning_effort(snake)="no_think" 并删掉 camel / thinking / 顶层 no_think 布尔；
// 其余模型写 reasoning_effort="off"（deepseek 实测 off/none 可关思考）。
// 不带 tools / stream_options 之外的额外字段——预热串只要前缀一致，输出 1 token 即止。
func (c *Client) buildCacheWarmBody(prefix cacheWarmPrefix) ([]byte, error) {
	msgs := make([]any, 0, len(prefix.systemMsgs)+1)
	msgs = append(msgs, prefix.systemMsgs...)
	msgs = append(msgs, prefix.anchorMsg)
	obj := map[string]any{
		"model":          prefix.model,
		"messages":       msgs,
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
		"max_tokens":     1,
	}
	// 预热串不过 prepareBody，GPT 系的 max_tokens 下限（<16 一律 400 code=11133）
	// 在这里自己抬——清单里若写了 gpt 模型，1 会被上游整包拒掉。
	if strings.Contains(strings.ToLower(prefix.model), "gpt-") {
		obj["max_tokens"] = gptMinMaxTokens
	}
	if prefix.cacheKey != "" {
		obj["prompt_cache_key"] = prefix.cacheKey
	}
	if p := c.EffortPolicy(); p != nil && p.NoThinkSupported(prefix.realm, prefix.model) {
		enableNoThink(obj)
	} else {
		stripEffort(obj)
		delete(obj, "thinking")
		obj["reasoning_effort"] = EffortOff
	}
	return json.Marshal(obj)
}

// warmupHitTokens 从预热响应 SSE 里取末帧 usage 的缓存命中量。
func warmupHitTokens(raw []byte) (int64, bool) {
	var hit int64
	var ok bool
	for _, line := range strings.Split(string(raw), "\n") {
		payload, found := strings.CutPrefix(strings.TrimSpace(line), "data:")
		if !found {
			continue
		}
		payload = strings.TrimSpace(payload)
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var frame map[string]any
		if json.Unmarshal([]byte(payload), &frame) != nil {
			continue
		}
		usage, isMap := frame["usage"].(map[string]any)
		if !isMap {
			continue
		}
		if v, has := UsageCacheHitTokens(usage); has {
			hit, ok = int64(v), true
		}
	}
	return hit, ok
}

// shortUIDForLog 日志用的 uid 短串（不回显完整 uid）。
func shortUIDForLog(uid string) string {
	if len(uid) > 8 {
		return uid[:8]
	}
	return uid
}

// cacheWarmRunningSnapshot 仅供测试/观测读取在途预热数。
func (c *Client) cacheWarmRunningSnapshot() int32 { return c.cacheWarmRunning.Load() }
