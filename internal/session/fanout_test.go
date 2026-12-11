package session

import (
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/redisstore"
)

// 本文件覆盖「多账号粘性并发」（FanoutConfig）：
//   - 窗口内请求少 → 只用绑定号（哪怕它正忙）；
//   - 请求量上来 → 打开第 2/3 个号，按在途占用率挑最闲的；
//   - 顺序请求（在途全 0）→ 仍然回到绑定号，不因为开了功能而每轮跳号；
//   - 窗口过期 / 解绑 → 扩散状态收敛或清空。

// fanEnv 池 + 各号的在途占用率（测试用 Util 注入，不依赖真实 pool）。
type fanEnv struct {
	uids []string
	util map[string]float64
}

func (e *fanEnv) available() []string { return append([]string(nil), e.uids...) }
func (e *fanEnv) utilOf(uid string) float64 {
	return e.util[uid]
}

// newFanRouter 构造开启并发扩散的路由器。
func newFanRouter(env *fanEnv, f FanoutConfig) *Router {
	return New(Config{
		TTL:               time.Minute,
		Store:             redisstore.Noop{},
		Available:         env.available,
		AvailableForModel: func(string) []string { return env.available() },
		Fanout:            f,
		Util:              env.utilOf,
	})
}

func fanDefaults() FanoutConfig {
	return FanoutConfig{Enabled: true, Window: time.Minute, Threshold: 50, MaxAccounts: 4}
}

// resolveN 连续解析 n 次，返回每次选中的号。
func resolveN(t *testing.T, r *Router, key string, n int) []string {
	t.Helper()
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		uid, ok := r.ResolveForModel(key, "")
		if !ok {
			t.Fatalf("第 %d 次解析没有可用号", i+1)
		}
		out = append(out, uid)
	}
	return out
}

// TestFanoutBelowThresholdSingleAccount 窗口内请求不足阈值时只用绑定号，
// 不因为绑定号在途更高就把请求摊到空闲号上（「请求少就少量号」）。
func TestFanoutBelowThresholdSingleAccount(t *testing.T) {
	env := &fanEnv{uids: []string{"a1", "a2"}, util: map[string]float64{"a1": 0.9, "a2": 0}}
	r := newFanRouter(env, fanDefaults())
	r.Bind("conv", "a1")

	for i, uid := range resolveN(t, r, "conv", 49) {
		if uid != "a1" {
			t.Fatalf("第 %d 次（未达阈值）应仍用绑定号 a1, got %q", i+1, uid)
		}
	}
	// 第 50 次达到阈值 → 宽度 2，a1 更忙 → 摊到 a2。
	if got := resolveN(t, r, "conv", 1)[0]; got != "a2" {
		t.Fatalf("达到阈值后应摊到最闲的 a2, got %q", got)
	}
}

// TestFanoutSequentialStaysOnBinding 顺序请求（所有号在途为 0）即使宽度已经
// 打开，也仍然回到 MRU 首位——多轮上下文的前缀缓存不能因为开了功能而跳号。
func TestFanoutSequentialStaysOnBinding(t *testing.T) {
	env := &fanEnv{uids: []string{"a1", "a2", "a3"}, util: map[string]float64{}}
	r := newFanRouter(env, fanDefaults())
	r.Bind("conv", "a1")

	for i, uid := range resolveN(t, r, "conv", 200) {
		if uid != "a1" {
			t.Fatalf("第 %d 次顺序请求应回到绑定号 a1, got %q", i+1, uid)
		}
	}
}

// TestFanoutCapsWidth 宽度受 MaxAccounts 封顶，不会因为请求量爆表吃穿号池。
func TestFanoutCapsWidth(t *testing.T) {
	env := &fanEnv{uids: []string{"a1", "a2", "a3", "a4", "a5"}, util: map[string]float64{}}
	for _, u := range env.uids {
		env.util[u] = 0
	}
	r := newFanRouter(env, FanoutConfig{Enabled: true, Window: time.Minute, Threshold: 10, MaxAccounts: 2})
	r.Bind("conv", "a1")

	resolveN(t, r, "conv", 200) // 宽度公式会算出 21，必须被压到 2
	got := r.fan["conv"]
	if got == nil {
		t.Fatal("扩散状态应存在")
	}
	if len(got.accounts) > 1 {
		t.Fatalf("MaxAccounts=2 时扩散出去的号最多 1 个, got %v", got.accounts)
	}
}

// TestFanoutShrinksOnWindowExpiry 窗口过期后计数归零，宽度收敛回单号，
// 之前扩散出来的号被清掉。
func TestFanoutShrinksOnWindowExpiry(t *testing.T) {
	env := &fanEnv{uids: []string{"a1", "a2"}, util: map[string]float64{}}
	r := newFanRouter(env, fanDefaults())
	r.Bind("conv", "a1")

	resolveN(t, r, "conv", 60)
	if fs := r.fan["conv"]; fs == nil || len(fs.accounts) == 0 {
		t.Fatalf("60 次请求后应有扩散出去的号, got %+v", fs)
	}

	// 模拟窗口过期（时间不可注入，直接回拨窗口起点）。
	r.fan["conv"].winStart = time.Now().Add(-2 * time.Minute)
	env.util["a1"] = 0.9 // 绑定号很忙也必须收敛回单号

	if got := resolveN(t, r, "conv", 1)[0]; got != "a1" {
		t.Fatalf("窗口过期后应回到绑定号 a1, got %q", got)
	}
	if fs := r.fan["conv"]; len(fs.accounts) != 0 {
		t.Fatalf("窗口过期后扩散号应被清空, got %v", fs.accounts)
	}
}

// TestFanoutDisabledIgnoresUtil 关闭时完全走单号路径（负载不参与决策）。
func TestFanoutDisabledIgnoresUtil(t *testing.T) {
	env := &fanEnv{uids: []string{"a1", "a2"}, util: map[string]float64{"a1": 1, "a2": 0}}
	r := newFanRouter(env, FanoutConfig{Enabled: false, Window: time.Minute, Threshold: 1})
	r.Bind("conv", "a1")

	for i, uid := range resolveN(t, r, "conv", 100) {
		if uid != "a1" {
			t.Fatalf("关闭并发扩散后第 %d 次应仍用绑定号, got %q", i+1, uid)
		}
	}
	if len(r.fan) != 0 {
		t.Fatalf("关闭时不应产生扩散状态, got %v", r.fan)
	}
}

// TestFanoutUnbindClearsState 解绑时扩散状态一起清掉，避免下次首次分配
// 带着一批来历不明的候选。
func TestFanoutUnbindClearsState(t *testing.T) {
	env := &fanEnv{uids: []string{"a1", "a2", "a3"}, util: map[string]float64{}}
	r := newFanRouter(env, fanDefaults())
	r.Bind("conv", "a1")
	resolveN(t, r, "conv", 60)

	if !r.Unbind("conv") {
		t.Fatal("绑定应存在")
	}
	if r.fan["conv"] != nil {
		t.Fatalf("解绑后扩散状态应删除, got %+v", r.fan["conv"])
	}
}

// TestFanoutNoAvailableAccounts 池空时返回 ok=false（与单号路径同义），不 panic。
func TestFanoutNoAvailableAccounts(t *testing.T) {
	env := &fanEnv{uids: nil, util: map[string]float64{}}
	r := newFanRouter(env, fanDefaults())
	r.Bind("conv", "a1")
	for i := 0; i < 60; i++ {
		if uid, ok := r.ResolveForModel("conv", ""); ok || uid != "" {
			t.Fatalf("无可用号时应返回空, got %q ok=%v", uid, ok)
		}
	}
}

// TestFanoutFreshKeyAllocates 还没有绑定的高请求量 key：第一次由单号路径分配，
// 之后按窗口放大；全程都能拿到可用号。
func TestFanoutFreshKeyAllocates(t *testing.T) {
	env := &fanEnv{uids: []string{"a1", "a2"}, util: map[string]float64{}}
	r := newFanRouter(env, fanDefaults())

	for i, uid := range resolveN(t, r, "fresh", 60) {
		if uid != "a1" && uid != "a2" {
			t.Fatalf("第 %d 次解析拿到了池外账号 %q", i+1, uid)
		}
	}
	if got := r.entriesOf("fresh"); len(got) == 0 {
		t.Fatal("首次分配后应建立绑定")
	}
}

// TestFanoutGateOnlyCountsAllowedRequests 门控关掉时请求既不扩散、也不计入窗口：
// handler 只对「命中拆分前缀预热」的请求放开，其它请求不该把宽度顶上去。
func TestFanoutGateOnlyCountsAllowedRequests(t *testing.T) {
	env := &fanEnv{uids: []string{"a1", "a2"}, util: map[string]float64{"a1": 0.9, "a2": 0}}
	r := newFanRouter(env, fanDefaults())
	r.Bind("conv", "a1")

	for i := 0; i < 80; i++ { // 80 次门控关闭：全部单号，且不累计计数
		uid, _, ok := r.ResolveForModelGate("conv", "", false)
		if !ok || uid != "a1" {
			t.Fatalf("门控关闭时第 %d 次应为单号 a1, got %q ok=%v", i+1, uid, ok)
		}
	}
	// 放开后的第一次仍是窗口内第 1 次 → 宽度 1 → 绑定号（哪怕它更忙）。
	if uid, _, ok := r.ResolveForModelGate("conv", "", true); !ok || uid != "a1" {
		t.Fatalf("放开后的首次应仍为单号 a1, got %q ok=%v", uid, ok)
	}
}

// TestFanoutWideFlag wide 标记只在「真的摊到别的号」时为 true：面板靠它把多号并发
// 与降级/重绑区分开（两者都表现为同一会话出现多个账号）。
func TestFanoutWideFlag(t *testing.T) {
	env := &fanEnv{uids: []string{"a1", "a2"}, util: map[string]float64{"a1": 0.9, "a2": 0}}
	r := newFanRouter(env, fanDefaults())
	r.Bind("conv", "a1")

	for i := 0; i < 49; i++ {
		uid, _, ok, wide := r.ResolveForModelWide("conv", "", true)
		if !ok || uid != "a1" || wide {
			t.Fatalf("第 %d 次（未达阈值）应为 a1 且 wide=false, got %q ok=%v wide=%v", i+1, uid, ok, wide)
		}
	}
	uid, _, ok, wide := r.ResolveForModelWide("conv", "", true)
	if !ok || uid != "a2" || !wide {
		t.Fatalf("达到阈值后应摊到 a2 且 wide=true, got %q ok=%v wide=%v", uid, ok, wide)
	}

	// 门控关闭：即使宽度已开也不摊，wide 必须为 false。
	if u, _, _, w := r.ResolveForModelWide("conv", "", false); w || u != "a1" {
		t.Fatalf("门控关闭时应为单号 a1 且 wide=false, got %q wide=%v", u, w)
	}
}

// TestSetFanoutHotApply 面板保存即热生效：打开/关闭/改阈值都不需要重建 Router，
// 且旧的窗口计数会被清空（新阈值下旧计数没有可比性）。
func TestSetFanoutHotApply(t *testing.T) {
	env := &fanEnv{uids: []string{"a1", "a2"}, util: map[string]float64{"a1": 0.9, "a2": 0}}
	r := newFanRouter(env, fanDefaults())
	r.Bind("conv", "a1")

	resolveN(t, r, "conv", 60) // 打开状态下已经扩散过
	if len(r.fan) == 0 {
		t.Fatal("应已有扩散状态")
	}

	r.SetFanout(FanoutConfig{Enabled: false})
	if got := r.Fanout(); got.Enabled {
		t.Fatal("关闭后快照应为 Enabled=false")
	}
	if len(r.fan) != 0 {
		t.Fatalf("热改应清空扩散状态, got %v", r.fan)
	}
	for i, uid := range resolveN(t, r, "conv", 60) {
		if uid != "a1" {
			t.Fatalf("关闭后第 %d 次应为单号, got %q", i+1, uid)
		}
	}

	// 重新打开：从零计数，第 1 次不给宽度。
	r.SetFanout(FanoutConfig{Enabled: true, Window: time.Minute, Threshold: 3, MaxAccounts: 2})
	if uid := resolveN(t, r, "conv", 1)[0]; uid != "a1" {
		t.Fatalf("重新打开后窗口从零计数，首次应为 a1, got %q", uid)
	}
	// 第 3 次达到阈值（宽度 2）→ 摊到最闲的 a2。
	if uid := resolveN(t, r, "conv", 2)[1]; uid != "a2" {
		t.Fatalf("达到阈值后应摊到 a2, got %q", uid)
	}
}
