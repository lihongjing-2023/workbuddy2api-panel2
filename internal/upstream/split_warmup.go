// split_warmup.go 拆分前缀预热（config system_split.warmup_*，配合 internal/sysplit）。
//
// 与 cache_warmup.go 的分工：
//   - cache_warmup 面向「客户端自己就带固定 system 前缀」的部署，**负责插锚点**，
//     并按 (域, 模型, 前导 system 块哈希) 记热度、按账号记预热状态；
//   - 本文件面向「system 由固定前缀 + 每轮动态段拼成」的部署：锚点已由 sysplit 在
//     拆分时插入，本文件**不再改 body**，只在出站体上识别「前导 system 块 + 紧随其后的
//     固定锚点」这条稳定前缀，登记热度并在本账号未预热时先发预热串。
//
// 为什么必须单独一条：拆分前的整条 system 每轮都变，按它记热度永远达不阈；
// 拆分后前导 system 块恒为固定前缀，热度与预热才有意义。
//
// 边界：
//   - 只在 system_split 插了锚点（紧随 system 块的消息就是锚点）时预热——没有锚点的
//     前缀不以 user 结尾，上游不落盘（见 cache_warmup.go 头注），预热纯属浪费；
//   - cache_warmup 已覆盖该模型时不重复预热（拆分后的前缀就是它的前导 system 块，
//     两条路径会打同一段前缀）；
//   - 预热是网关自发请求（AgentType=auxiliary，不占号池在途名额、不进请求日志），
//     失败只记日志，绝不让真实请求失败或变慢。
package upstream

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

const (
	// DefaultSplitWarmThreshold 触发预热的出现次数（与 cache_warmup 同口径）。
	DefaultSplitWarmThreshold = 3
	// DefaultSplitWarmWindowSeconds 计数时间窗（秒）。
	DefaultSplitWarmWindowSeconds = 60
	// splitWarmMaxEntries 热度/状态条目上限，超出按最久未用淘汰。
	splitWarmMaxEntries = 128
	// splitWarmMaxRunning 同时在跑的预热上限，避免预热风暴。
	splitWarmMaxRunning = 2
)

// SplitWarmupPolicy 拆分前缀预热策略（config system_split.warmup_* 的运行时形态）。
type SplitWarmupPolicy struct {
	// Enabled 总开关；false = 不计数、不预热（行为与没有该功能一致）。
	Enabled bool `json:"enabled"`
	// Models 预热模型清单（"realm:model" 精确到域 / 裸 "model" 两域共用）；空 = 不预热。
	Models []string `json:"models,omitempty"`
	// Anchor 拆分时插入的锚点内容；空回落 "start"。必须与 sysplit 实际插入的一致，
	// 否则识别不到锚点、不预热（宁可不预热，也不发一条与真实请求前缀对不上的串）。
	Anchor string `json:"anchor,omitempty"`
	// Threshold 时间窗内出现多少次才触发预热；<=0 回落默认 3。
	Threshold int `json:"threshold,omitempty"`
	// WindowSeconds 计数时间窗（秒）；<=0 回落默认 60。
	WindowSeconds int `json:"window_seconds,omitempty"`
}

// Normalized 返回规范化副本（默认值补全 + 清单小写去重）。
func (p SplitWarmupPolicy) Normalized() SplitWarmupPolicy {
	p.Anchor = strings.TrimSpace(p.Anchor)
	if p.Anchor == "" {
		p.Anchor = DefaultCacheWarmAnchor
	}
	if p.Threshold <= 0 {
		p.Threshold = DefaultSplitWarmThreshold
	}
	if p.WindowSeconds <= 0 {
		p.WindowSeconds = DefaultSplitWarmWindowSeconds
	}
	p.Models = normalizeRealmModelList(p.Models)
	return p
}

// AppliesTo 报告该模型是否在预热清单里（清单为空 = 不预热，与 cache_warmup 同口径）。
func (p SplitWarmupPolicy) AppliesTo(realm, model string) bool {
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

func (p SplitWarmupPolicy) window() time.Duration {
	return time.Duration(p.WindowSeconds) * time.Second
}

// splitWarmHot 一个 (域, 模型, 前导 system 块) 的跨账号热度。
type splitWarmHot struct {
	count       int
	windowStart time.Time
	lastSeen    time.Time
	prefix      cacheWarmPrefix
}

// splitWarmAcct 一个 (账号, 域, 模型, 前导 system 块) 的预热状态。
type splitWarmAcct struct {
	prewarmed bool
	warming   bool
}

// splitWarmPlan 「本次出站前需要先预热」的执行计划。
type splitWarmPlan struct {
	acctKey string
	prefix  cacheWarmPrefix
	policy  SplitWarmupPolicy
}

// SetSplitWarmupPolicy 热更新拆分前缀预热策略；nil = 关闭。
// 策略变化时清空计数表：清单/锚点/阈值换了，旧的预热结论不再作数。
func (c *Client) SetSplitWarmupPolicy(p *SplitWarmupPolicy) {
	if c == nil {
		return
	}
	c.splitWarmMu.Lock()
	c.splitWarmHot = map[string]*splitWarmHot{}
	c.splitWarmAcct = map[string]*splitWarmAcct{}
	c.splitWarmLast = map[string]string{}
	c.splitWarmMu.Unlock()
	if p == nil || !p.Enabled {
		c.splitWarmPolicy.Store(nil)
		return
	}
	out := p.Normalized()
	c.splitWarmPolicy.Store(&out)
}

// SplitWarmupPolicy 返回当前策略快照（可能为 nil）；返回指针指向不可变副本。
func (c *Client) SplitWarmupPolicy() *SplitWarmupPolicy {
	if c == nil {
		return nil
	}
	return c.splitWarmPolicy.Load()
}

// planSplitWarm 在**已改写好的出站 body** 上识别拆分前缀并登记热度，
// 返回非 nil 表示「本账号该前缀还没预热过、且前缀已热」，调用方应在发真实请求前先预热。
//
// 只读 body，不做任何改写（锚点由 sysplit 在拆分时插入）。
func (c *Client) planSplitWarm(prepared []byte, realm, uid string) *splitWarmPlan {
	if c == nil || len(prepared) == 0 {
		return nil
	}
	p := c.splitWarmPolicy.Load()
	if p == nil || len(p.Models) == 0 {
		return nil
	}
	var obj map[string]any
	if json.Unmarshal(prepared, &obj) != nil {
		return nil
	}
	model, _ := obj["model"].(string)
	_, bare := SplitRealmPrefix(model)
	if !p.AppliesTo(realm, bare) {
		return nil
	}
	// 通用预热已覆盖该模型：拆分后的前缀就是它的前导 system 块，两条路径会打同一段，
	// 不重复预热。
	if cp := c.cacheWarmPolicy.Load(); cp != nil && cp.AppliesTo(realm, bare) {
		return nil
	}
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return nil
	}
	sysEnd := leadingSystemCount(msgs)
	if sysEnd == 0 || sysEnd >= len(msgs) {
		return nil
	}
	following, _ := msgs[sysEnd].(map[string]any)
	if !isAnchorMessage(following, p.Anchor) {
		// 拆分没插锚点（no_anchor / 前缀后紧跟 tool 结果）：前缀不以 user 结尾，
		// 上游不落盘，预热没有意义。
		return nil
	}
	systemMsgs := make([]any, 0, sysEnd)
	systemMsgs = append(systemMsgs, msgs[:sysEnd]...)
	prefix := cacheWarmPrefix{
		systemMsgs: systemMsgs,
		anchorMsg:  following,
		cacheKey:   strField(obj, "prompt_cache_key"),
		model:      bare,
		realm:      realmKey(realm),
	}
	if prefix.cacheKey == "" {
		// 出站没有 prompt_cache_key：上游不启用前缀缓存（同 cache_warmup 的判据），
		// 预热串发出去也不会落盘。
		c.warnMissingCacheKey(realm, bare)
		return nil
	}
	return c.noteSplitWarm(uid, prefix, *p)
}

// noteSplitWarm 登记一次「该固定前缀又出现了一次」，达阈且本账号未预热时产出预热计划。
func (c *Client) noteSplitWarm(uid string, prefix cacheWarmPrefix, p SplitWarmupPolicy) *splitWarmPlan {
	hash := cacheWarmHash(prefix.systemMsgs)
	hotKey := cacheWarmHotKey(prefix.realm, prefix.model, hash)
	acctKey := cacheWarmAcctKey(uid, prefix.realm, prefix.model, hash)
	lastKey := cacheWarmLastKey(uid, prefix.realm, prefix.model)
	now := time.Now()

	c.splitWarmMu.Lock()
	defer c.splitWarmMu.Unlock()
	if c.splitWarmHot == nil {
		c.splitWarmHot = map[string]*splitWarmHot{}
		c.splitWarmAcct = map[string]*splitWarmAcct{}
		c.splitWarmLast = map[string]string{}
	}
	hot := c.splitWarmHot[hotKey]
	if hot == nil {
		if len(c.splitWarmHot) >= splitWarmMaxEntries {
			c.evictSplitWarmLocked(now, p.window())
		}
		hot = &splitWarmHot{}
		c.splitWarmHot[hotKey] = hot
	}
	if hot.windowStart.IsZero() || now.Sub(hot.windowStart) > p.window() {
		hot.count = 0
		hot.windowStart = now
	}
	hot.count++
	hot.lastSeen = now
	hot.prefix = prefix

	acct := c.splitWarmAcct[acctKey]
	if acct == nil {
		acct = &splitWarmAcct{}
		c.splitWarmAcct[acctKey] = acct
	}
	c.splitWarmLast[lastKey] = acctKey

	if hot.count < p.Threshold || acct.prewarmed || acct.warming {
		return nil
	}
	if c.splitWarmRunning.Load() >= splitWarmMaxRunning {
		return nil
	}
	acct.warming = true
	c.splitWarmRunning.Add(1)
	return &splitWarmPlan{acctKey: acctKey, prefix: prefix, policy: p}
}

// evictSplitWarmLocked 淘汰：先删窗口外的最久未用条目，仍超限则删最久未用的一条。
func (c *Client) evictSplitWarmLocked(now time.Time, window time.Duration) {
	var oldestKey string
	var oldest time.Time
	for k, e := range c.splitWarmHot {
		if now.Sub(e.lastSeen) > 10*window {
			delete(c.splitWarmHot, k)
			continue
		}
		if oldestKey == "" || e.lastSeen.Before(oldest) {
			oldestKey, oldest = k, e.lastSeen
		}
	}
	if len(c.splitWarmHot) >= splitWarmMaxEntries && oldestKey != "" {
		delete(c.splitWarmHot, oldestKey)
	}
}

// prewarmSplitBeforeSend 在发真实请求**之前**同步预热一次（调用方已判定需要）。
// 失败只记日志：预热是尽力而为，绝不能因此让真实请求失败或无限期挂起。
func (c *Client) prewarmSplitBeforeSend(ctx context.Context, a *auth.Auth, meta ChatMeta, plan *splitWarmPlan) {
	if plan == nil || a == nil {
		return
	}
	defer c.finishSplitWarm(plan.acctKey)
	log.Printf("INFO: [split-warmup] 出站前预热 model=%s realm=%s uid=%s（拆分前缀已热，本账号未预热）",
		plan.prefix.model, plan.prefix.realm, shortUIDForLog(a.UID))
	wctx, cancel := context.WithTimeout(ctx, cacheWarmTimeout)
	defer cancel()
	if c.runCacheWarmup(wctx, a, meta, plan.prefix, splitWarmAsCachePolicy(plan.policy)) {
		c.markSplitWarmed(plan.acctKey)
	}
}

// splitWarmAsCachePolicy 把拆分预热策略转成 runCacheWarmup 认的形态（复用同一套
// 预热串构造与发送逻辑，避免两份实现漂移）。
func splitWarmAsCachePolicy(p SplitWarmupPolicy) *CacheWarmupPolicy {
	out := CacheWarmupPolicy{
		Enabled:       true,
		Models:        p.Models,
		Anchor:        p.Anchor,
		Threshold:     p.Threshold,
		WindowSeconds: p.WindowSeconds,
	}
	return &out
}

// finishSplitWarm 收尾：清 warming、释放在途名额。
func (c *Client) finishSplitWarm(acctKey string) {
	c.splitWarmRunning.Add(-1)
	c.splitWarmMu.Lock()
	if cur := c.splitWarmAcct[acctKey]; cur != nil {
		cur.warming = false
	}
	c.splitWarmMu.Unlock()
}

func (c *Client) markSplitWarmed(acctKey string) {
	c.splitWarmMu.Lock()
	if cur := c.splitWarmAcct[acctKey]; cur != nil {
		cur.prewarmed = true
	}
	c.splitWarmMu.Unlock()
}

// splitWarmHotForAcctLocked 按账号键反查热度条目（账号键 = uid|热度键，去掉首段即热度键）。
// 调用方必须已持锁。
func (c *Client) splitWarmHotForAcctLocked(acctKey string) *splitWarmHot {
	idx := strings.Index(acctKey, "|")
	if idx < 0 {
		return nil
	}
	return c.splitWarmHot[acctKey[idx+1:]]
}

// NoteSplitWarmOutcome 上游响应回来后由 handler 报告本次缓存命中量（兜底路径）：
//
//   - hit>0：缓存本来就在工作 → 标记该账号已预热，后续不再重复预热；
//   - hit==0 且前缀已热、本账号仍未预热、无在途预热 → 异步补一次预热
//     （出站前预热失败/被并发上限跳过时的补救）；
//   - usage 没给缓存字段 → 不动作。
func (c *Client) NoteSplitWarmOutcome(a *auth.Auth, realm, model string, meta ChatMeta, hitTokens int64, hasHit bool) {
	if c == nil || a == nil || !hasHit {
		return
	}
	p := c.splitWarmPolicy.Load()
	if p == nil || len(p.Models) == 0 {
		return
	}
	_, bare := SplitRealmPrefix(model)
	if r := a.Realm(); r != "" {
		realm = r
	}
	if !p.AppliesTo(realm, bare) {
		return
	}
	lastKey := cacheWarmLastKey(a.UID, realm, bare)

	c.splitWarmMu.Lock()
	acctKey := c.splitWarmLast[lastKey]
	acct := c.splitWarmAcct[acctKey]
	if acct == nil {
		c.splitWarmMu.Unlock()
		return
	}
	if hitTokens > 0 {
		acct.prewarmed = true
		c.splitWarmMu.Unlock()
		return
	}
	if acct.prewarmed || acct.warming || c.splitWarmRunning.Load() >= splitWarmMaxRunning {
		c.splitWarmMu.Unlock()
		return
	}
	hot := c.splitWarmHotForAcctLocked(acctKey)
	if hot == nil || hot.count < p.Threshold {
		c.splitWarmMu.Unlock()
		return
	}
	acct.warming = true
	c.splitWarmRunning.Add(1)
	prefix := hot.prefix
	policy := *p
	c.splitWarmMu.Unlock()

	log.Printf("INFO: [split-warmup] 兜底预热 model=%s realm=%s uid=%s（出站前未预热，本次 hit=0）",
		bare, realmKey(realm), shortUIDForLog(a.UID))
	go func() {
		defer c.finishSplitWarm(acctKey)
		ctx, cancel := context.WithTimeout(context.Background(), cacheWarmTimeout)
		defer cancel()
		if c.runCacheWarmup(ctx, a, meta, prefix, splitWarmAsCachePolicy(policy)) {
			c.markSplitWarmed(acctKey)
		}
	}()
}
