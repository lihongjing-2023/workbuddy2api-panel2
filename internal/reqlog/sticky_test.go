package reqlog

import (
	"testing"
	"time"
)

// stickyEv 造一条带粘性字段的事件（只填本用例关心的字段）。
func stickyEv(base time.Time, off int, id, key, state string, msgs int, digest, lastRole, lastDigest string) Event {
	return Event{
		Time: base.Add(time.Duration(off) * time.Second), RequestID: id,
		Status: 200, OK: true, Outcome: OutcomeSuccess,
		Model: "glm-5.3", Account: "甲(uid1)",
		StickyKey: key, StickyState: state, StickyUID: "uid1",
		MsgCount: msgs, MsgDigest: digest,
		MsgLastRole: lastRole, MsgLastDigest: lastDigest, MsgLastLen: msgs * 11,
	}
}

// 粘性会话索引：按会话键聚合成一行，回答「粘住了吗 / 粘在谁身上 / 消息长到多长」。
//
// 关键点：归档 + 内存环去重（RequestID 相同只算一次），否则刚 flush 完的请求会被
// 重复计数，「请求数」「命中率」直接翻倍。
func TestStickySessionsAggregation(t *testing.T) {
	dir := t.TempDir()
	r := New(Config{Enabled: true, Dir: dir, MaxBytes: 1 << 20, RetentionDays: 7})
	base := time.Now().Add(-time.Minute).Truncate(time.Second)

	// 会话 A：三轮——首轮新会话，后两轮命中；消息 1 → 3 → 5。
	r.Record(stickyEv(base, 0, "a1", "sess-A", StickyNew, 1, "d1", "user", "l1"))
	r.Record(stickyEv(base, 10, "a2", "sess-A", StickyHit, 3, "d2", "assistant", "l2"))
	r.Record(stickyEv(base, 20, "a3", "sess-A", StickyHit, 5, "d3", "user", "l3"))
	// 会话 B：一轮降级（绑定号此刻不可用）。
	r.Record(stickyEv(base, 30, "b1", "sess-B", StickyDemoted, 2, "e1", "user", "m1"))
	// 不参与粘性的请求（没有会话键）不该进索引。
	r.Record(Event{Time: base.Add(40 * time.Second), RequestID: "nokey", Status: 200, OK: true, Outcome: OutcomeSuccess})
	r.Close()

	rows, err := r.StickySessions(100, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("会话数 = %d, want 2（无会话键的请求不进索引）: %+v", len(rows), rows)
	}
	// 按最近活跃倒序：B 在后。
	if rows[0].Key != "sess-B" || rows[1].Key != "sess-A" {
		t.Fatalf("顺序应按最近活跃倒序，实际 %q / %q", rows[0].Key, rows[1].Key)
	}

	a := rows[1]
	if a.Requests != 3 || a.Hits != 2 {
		t.Fatalf("会话 A 请求数/命中数 = %d/%d, want 3/2（归档与内存环不能重复计数）", a.Requests, a.Hits)
	}
	if a.States[StickyNew] != 1 || a.States[StickyHit] != 2 || a.States[StickyDemoted] != 0 {
		t.Fatalf("状态分布 = %+v, want new=1 hit=2", a.States)
	}
	if a.FirstMsgCount != 1 || a.LastMsgCount != 5 || a.MaxMsgCount != 5 {
		t.Fatalf("消息条数 首/末/最大 = %d/%d/%d, want 1/5/5", a.FirstMsgCount, a.LastMsgCount, a.MaxMsgCount)
	}
	if a.LastMsgRole != "user" || a.LastMsgDigest != "l3" {
		t.Fatalf("最后一条 = %q/%q, want user/l3", a.LastMsgRole, a.LastMsgDigest)
	}
	if a.LastState != StickyHit || a.LastRequestID != "a3" || a.LastStickyUID != "uid1" {
		t.Fatalf("最近一次 = %q/%q/%q, want hit/a3/uid1", a.LastState, a.LastRequestID, a.LastStickyUID)
	}
	if len(a.Accounts) != 1 || a.Accounts[0] != "甲(uid1)" || len(a.Models) != 1 || a.Models[0] != "glm-5.3" {
		t.Fatalf("账号/模型 = %v / %v", a.Accounts, a.Models)
	}

	// 会话键是精确等值：给子串不该把别的会话捞进来。
	only, err := r.StickySessions(100, Filter{StickyKey: "sess-A"})
	if err != nil {
		t.Fatal(err)
	}
	if len(only) != 1 || only[0].Key != "sess-A" {
		t.Fatalf("按会话键精确筛选 = %+v, want 仅 sess-A", only)
	}
	none, err := r.StickySessions(100, Filter{StickyKey: "sess"})
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Fatalf("会话键是精确匹配而不是包含匹配，子串应查不到任何会话: %+v", none)
	}
}

// 时间线按时间正序（旧 → 新），「同一个会话的消息怎么变的」才看得出门道；
// 且只包含这一个会话键的事件。
func TestStickyTimelineAscending(t *testing.T) {
	dir := t.TempDir()
	r := New(Config{Enabled: true, Dir: dir, MaxBytes: 1 << 20, RetentionDays: 7})
	base := time.Now().Add(-time.Minute).Truncate(time.Second)

	r.Record(stickyEv(base, 0, "a1", "sess-A", StickyNew, 1, "d1", "user", "l1"))
	r.Record(stickyEv(base, 10, "a2", "sess-A", StickyHit, 3, "d2", "assistant", "l2"))
	r.Record(stickyEv(base, 20, "a3", "sess-A", StickyHit, 5, "d3", "user", "l3"))
	r.Record(stickyEv(base, 15, "b1", "sess-B", StickyHit, 2, "e1", "user", "m1"))
	r.Close()

	rows, err := r.StickyTimeline("sess-A", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("时间线条数 = %d, want 3（只含该会话键）: %+v", len(rows), rows)
	}
	wantIDs := []string{"a1", "a2", "a3"}
	for i, id := range wantIDs {
		if rows[i].RequestID != id {
			t.Fatalf("时间线应按时间正序，实际第 %d 条 = %q, want %q", i, rows[i].RequestID, id)
		}
	}
	// 消息条数逐轮递增、摘要逐轮变化、最后一条角色有 user → assistant 的切换。
	for i := 1; i < len(rows); i++ {
		if rows[i].MsgCount <= rows[i-1].MsgCount {
			t.Fatalf("第 %d 条消息数应大于上一条: %d vs %d", i, rows[i].MsgCount, rows[i-1].MsgCount)
		}
		if rows[i].MsgDigest == rows[i-1].MsgDigest {
			t.Fatalf("第 %d 条整段摘要应与上一条不同（消息变了）", i)
		}
	}
	if rows[1].MsgLastRole != "assistant" {
		t.Fatalf("第二轮最后一条应为 assistant，实际 %q", rows[1].MsgLastRole)
	}
	if rows[0].StickyState != StickyNew || rows[2].StickyState != StickyHit {
		t.Fatalf("每条都要带本次的粘性去向: %+v", rows)
	}

	if got, err := r.StickyTimeline("", 100); err != nil || len(got) != 0 {
		t.Fatalf("空会话键应返回空（不猜）: %+v %v", got, err)
	}
}

// 归档写入是异步的：刚完成的请求可能还没落盘，而「本次粘性成功了吗」恰恰要看最新那一条。
// 聚合必须合并内存环，否则面板上会出现「刚发的请求查不到」。
func TestStickySessionsIncludeUnflushedRecent(t *testing.T) {
	dir := t.TempDir()
	r := New(Config{Enabled: true, Dir: dir, MaxBytes: 1 << 20, RetentionDays: 7})
	defer r.Close()
	base := time.Now().Add(-time.Minute).Truncate(time.Second)

	r.Record(stickyEv(base, 0, "a1", "sess-A", StickyNew, 1, "d1", "user", "l1"))
	r.Record(stickyEv(base, 1, "a2", "sess-A", StickyHit, 3, "d2", "assistant", "l2"))

	rows, err := r.StickySessions(100, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Requests != 2 || rows[0].Hits != 1 {
		t.Fatalf("未落盘的请求也要进索引且不重复计数: %+v", rows)
	}

	tl, err := r.StickyTimeline("sess-A", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl) != 2 || tl[0].RequestID != "a1" || tl[1].RequestID != "a2" {
		t.Fatalf("时间线应含未落盘的最新一条且正序: %+v", tl)
	}
}
