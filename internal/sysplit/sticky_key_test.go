package sysplit_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/session"
	"github.com/misakano7545/workbuddy2api-panel/internal/sysplit"
)

// 回归：同前缀、不同动态段的两个请求，拆分前派生键不同（→ 被分到不同账号），
// 拆分后派生键相同（→ 粘在同一账号，前缀缓存可复用）。
func TestSplitMakesDerivedStickyKeyStable(t *testing.T) {
	static := strings.Repeat("你按管理员统一规则回复当前一对一会话。", 400) // ≈ 31KB 静态规则
	mk := func(tail string) []byte {
		raw, err := json.Marshal(map[string]any{
			"model": "hy4flash-free",
			"messages": []any{
				map[string]any{"role": "system", "content": static + tail},
				map[string]any{"role": "assistant", "content": "历史回复"},
				map[string]any{"role": "user", "content": "本轮提问 " + tail},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	a, b := mk("对话节奏：对方最后一条消息在 31 秒前；本轮必须优先回应：Thank you sweetheart。"),
		mk("对话节奏：对方最后一条消息在 41 秒前；本轮必须优先回应：I send it。")

	// 拆分前：整条 system 逐字进键 → 两轮键不同。
	if session.ExtractKeyMode(a, true) == session.ExtractKeyMode(b, true) {
		t.Fatal("拆分前两条请求的派生键本应不同（动态段不同）")
	}

	// 显式前缀拆分。
	s := sysplit.New(sysplit.Policy{Enabled: true, Prefix: static})
	sa, ok := s.Split(a, "cn", "hy4flash-free")
	if !ok {
		t.Fatal("应拆分")
	}
	sb, ok := s.Split(b, "cn", "hy4flash-free")
	if !ok {
		t.Fatal("应拆分")
	}
	ka, kb := session.ExtractKeyMode(sa, true), session.ExtractKeyMode(sb, true)
	if ka == "" || kb == "" {
		t.Fatalf("拆分后应仍能派生键：%q / %q", ka, kb)
	}
	if ka != kb {
		t.Fatalf("拆分后同前缀请求的派生键必须相同：%s vs %s", ka, kb)
	}

	// 自动探索同样收敛到同一个键。
	e := sysplit.New(sysplit.Policy{Enabled: true, AutoExplore: true, MinPrefixBytes: 512, ExploreSamples: 3})
	// 前两条样本不足时不拆（探索中），第三条达阈锁定。
	e.Split(a, "cn", "hy4flash-free")
	e.Split(b, "cn", "hy4flash-free")
	e.Split(mk("对话节奏：对方最后一条消息在 5 秒前；本轮必须优先回应：ok。"), "cn", "hy4flash-free")
	if _, locked := e.Prefix(); !locked {
		t.Fatal("三条不同样本后应锁定前缀")
	}
	ea, ok := e.Split(a, "cn", "hy4flash-free")
	if !ok {
		t.Fatal("探索锁定后应拆分")
	}
	eb, ok := e.Split(b, "cn", "hy4flash-free")
	if !ok {
		t.Fatal("探索锁定后应拆分")
	}
	if session.ExtractKeyMode(ea, true) != session.ExtractKeyMode(eb, true) {
		t.Fatal("探索锁定后同前缀请求的派生键必须相同")
	}
}
