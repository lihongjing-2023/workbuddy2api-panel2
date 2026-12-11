package reqlog

import (
	"testing"
	"time"
)

// Find 要能按请求 ID 取回完整事件（含 response）：内存环命中走快路径，
// 环里没有时必须能从归档里翻出来（面板点行取详情的前提）。
func TestFindByRequestID(t *testing.T) {
	dir := t.TempDir()
	r := New(Config{Enabled: true, Dir: dir, RetentionDays: 7})
	old := time.Now().Add(-2 * time.Hour)
	r.Record(Event{
		Time: old, RequestID: "req-old", Path: "/v1/chat/completions", Status: 200, OK: true,
		Response: "data: [DONE]\n\n", ResponseMode: "stream", ResponseBytes: 14,
	})
	r.Record(Event{
		Time: time.Now(), RequestID: "req-new", Path: "/v1/chat/completions", Status: 200, OK: true,
		Response: `{"ok":true}`, ResponseMode: "json",
	})

	// 内存环：最新两条都在，直接命中（还没落盘也能拿到）。
	e, ok, err := r.Find("req-new", time.Time{}, time.Time{})
	if err != nil || !ok {
		t.Fatalf("ring find: ok=%v err=%v", ok, err)
	}
	if e.Response != `{"ok":true}` || e.ResponseMode != "json" {
		t.Fatalf("ring 事件响应不完整: %+v", e)
	}

	// 只查归档：新开一个只读同一目录的 recorder，内存环是空的。
	r.Close()
	r2 := New(Config{Enabled: true, Dir: dir, RetentionDays: 7})
	defer r2.Close()
	e, ok, err = r2.Find("req-old", old.Add(-time.Hour), old.Add(time.Hour))
	if err != nil {
		t.Fatalf("archive find err: %v", err)
	}
	if !ok {
		t.Fatal("归档里应能找到 req-old（按时间窗收窄后的分片文件）")
	}
	if e.Response != "data: [DONE]\n\n" || e.ResponseMode != "stream" {
		t.Fatalf("归档事件响应不完整: %+v", e)
	}

	// 时间窗把文件全短路掉时如实「找不到」，不误报别的事件。
	if _, ok, _ := r2.Find("req-old", old.Add(48*time.Hour), old.Add(49*time.Hour)); ok {
		t.Error("时间窗外不该找到")
	}
	if _, ok, _ := r2.Find("", time.Time{}, time.Time{}); ok {
		t.Error("空 ID 不该命中任何事件")
	}
}
