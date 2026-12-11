package pool

import (
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// TestUtil 在途占用率：会话并发扩散按它挑相对最闲的号。
// 账号不存在返回 1（最忙，绝不把扩散引到死号上）；在途不限返回 0（最闲）。
func TestUtil(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.SetMaxInFlight(4)

	if got := p.Util("u1"); got != 0 {
		t.Fatalf("空闲账号占用率应为 0, got %v", got)
	}
	if !p.Acquire("u1") || !p.Acquire("u1") {
		t.Fatal("4 个名额内应能占到 2 个")
	}
	if got := p.Util("u1"); got != 0.5 {
		t.Fatalf("2/4 在途的占用率应为 0.5, got %v", got)
	}
	if got := p.Util("nope"); got != 1 {
		t.Fatalf("账号不存在应视为最忙（1）, got %v", got)
	}

	p.SetMaxInFlight(0) // 不限在途
	if got := p.Util("u1"); got != 0 {
		t.Fatalf("在途不限时应视为最闲（0）, got %v", got)
	}
}
