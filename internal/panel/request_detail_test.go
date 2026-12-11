package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
)

// 列表不带回包正文（单条最大几百 KB），只给 has_response 标记；
// 点开一行时用 request_detail 取这一条的完整内容（含 context / response）。
// 两条都要钉：漏了「剥离」→ 列表体积失控；漏了「详情」→ 点开一片空白。
func TestRequestLogsStripsResponseAndDetailServesIt(t *testing.T) {
	const raw = "data: {\"choices\":[{\"delta\":{\"content\":\"你好\"}}]}\n\ndata: [DONE]\n\n"
	dir := t.TempDir()
	rl := reqlog.New(reqlog.Config{Enabled: true, Dir: dir, RetentionDays: 7})
	at := time.Now().Add(-2 * time.Minute)
	rl.Record(reqlog.Event{
		Time: at, RequestID: "req-x", Path: "/v1/chat/completions", Status: 200, OK: true,
		Model: "glm-5.2", Response: raw, ResponseMode: "stream", ResponseBytes: len(raw),
	})
	// 归档是异步写的：Close 会先刷盘再停，测试才能从磁盘读回。
	rl.Close()
	p := New(Config{Version: "test", APIKey: "k", RequestLog: rl})

	call := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer k")
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}

	rec := call("/panel/api/request_logs?limit=10")
	if rec.Code != http.StatusOK {
		t.Fatalf("列表应 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var list struct {
		Entries []struct {
			RequestID     string `json:"request_id"`
			Response      string `json:"response"`
			HasResponse   bool   `json:"has_response"`
			ResponseBytes int    `json:"response_bytes"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if len(list.Entries) != 1 || list.Entries[0].RequestID != "req-x" {
		t.Fatalf("列表条目不符: %+v", list.Entries)
	}
	if list.Entries[0].Response != "" {
		t.Errorf("列表不该带回包正文，得到 %q", list.Entries[0].Response)
	}
	if !list.Entries[0].HasResponse {
		t.Error("有响应的条目应带 has_response=true，否则前端不知道能不能点开")
	}

	rec = call("/panel/api/request_detail?id=req-x&t=" + strconv.FormatInt(at.Unix(), 10))
	if rec.Code != http.StatusOK {
		t.Fatalf("详情应 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var detail struct {
		Entry struct {
			RequestID    string `json:"request_id"`
			Response     string `json:"response"`
			ResponseMode string `json:"response_mode"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if detail.Entry.Response != raw {
		t.Errorf("详情响应原文不符:\n got=%q\nwant=%q", detail.Entry.Response, raw)
	}
	if detail.Entry.ResponseMode != "stream" {
		t.Errorf("response_mode = %q", detail.Entry.ResponseMode)
	}

	// 不存在的 ID：如实 404（前端据此说「详情已不可用」），不编内容。
	if rec := call("/panel/api/request_detail?id=nope"); rec.Code != http.StatusNotFound {
		t.Errorf("未知 ID 应 404, got %d (%s)", rec.Code, rec.Body.String())
	}
	// 缺 ID 是调用方错误，400 而不是拿全量日志兜底。
	if rec := call("/panel/api/request_detail"); rec.Code != http.StatusBadRequest {
		t.Errorf("缺 id 应 400, got %d", rec.Code)
	}
}
