package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
)

// 事件里必须带上**客户端实际收到的回包原文**，并按形态分 stream / json：
// 面板「响应内容」页签靠 response_mode 决定按帧看还是按结构看，不靠猜。
// 未截断时响应字符串应与真正写出去的 body 逐字节一致——差一个字节就不是
// 「客户端看到的东西」，排查时会得出错误结论。
func TestRequestEventRecordsResponse(t *testing.T) {
	cases := []struct {
		name     string
		stream   bool
		upstream string
		wantMode string
		wantHas  string
	}{
		{"流式按 SSE 原文", true, sseOK, "stream", "data: [DONE]"},
		// 非流式：上游给的是 SSE，网关聚合后回给客户端 JSON——事件里要记的是
		// **客户端收到的聚合体**，不是上游的原始帧。
		{"非流式按聚合 JSON 原文", false, sseOK, "json", `"content":"你好"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			up := newFakeUpstream(t, func(string) (int, string, bool) {
				return 200, c.upstream, c.stream
			})
			reqLog := reqlog.New(reqlog.Config{})
			h := NewHandler(Config{
				Pool:          testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
				Upstream:      up,
				RequestLog:    reqLog,
				RecordContext: true,
			})
			streamFlag := "false"
			if c.stream {
				streamFlag = "true"
			}
			req := httptest.NewRequest("POST", "/v1/chat/completions",
				strings.NewReader(`{"model":"glm-5.2","stream":`+streamFlag+`,"messages":[]}`))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
			}
			s := reqLog.Snapshot()
			if len(s.Recent) != 1 {
				t.Fatalf("recent = %+v", s.Recent)
			}
			e := s.Recent[0]
			if e.ResponseMode != c.wantMode {
				t.Errorf("response_mode = %q want %q", e.ResponseMode, c.wantMode)
			}
			if !strings.Contains(e.Response, c.wantHas) {
				t.Errorf("响应原文缺内容 %q: %q", c.wantHas, e.Response)
			}
			if e.ResponseTruncated {
				t.Error("小回包不该被标记截断")
			}
			if e.ResponseBytes != len(rec.Body.String()) {
				t.Errorf("response_bytes = %d, 实际写出 %d", e.ResponseBytes, len(rec.Body.String()))
			}
			if e.Response != rec.Body.String() {
				t.Errorf("响应原文必须与客户端收到的逐字节一致:\n got=%q\nwant=%q", e.Response, rec.Body.String())
			}
		})
	}
}

// 开关关闭时一条响应都不许记：响应里有模型输出与工具入参，属于用户数据。
func TestRequestEventResponseOffByDefault(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
	reqLog := reqlog.New(reqlog.Config{})
	h := NewHandler(Config{
		Pool:       testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream:   up,
		RequestLog: reqLog,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	e := reqLog.Snapshot().Recent[0]
	if e.Response != "" || e.ResponseMode != "" || e.ResponseBytes != 0 {
		t.Fatalf("关闭时不该记录响应: %+v", e)
	}
}

// 二进制回包（语音 mp3 / 图片文件）不记：既没法在面板展示，落盘只是噪音，
// 而且 base64/音频字节会把单条事件撑到读取上限之外。
func TestRespCaptureSkipsBinaryAndTruncates(t *testing.T) {
	c := newRespCapture(16)
	c.capture("application/json", []byte("0123456789"))
	c.capture("application/json", []byte("abcdefghij"))
	if c.mode != "json" || c.buf.String() != "0123456789abcdef" || !c.truncated {
		t.Fatalf("应按上限截断: mode=%q buf=%q truncated=%v", c.mode, c.buf.String(), c.truncated)
	}
	if c.total != 20 {
		t.Errorf("total 应记截断前的字节数，得到 %d", c.total)
	}

	b := newRespCapture(1024)
	b.capture("audio/mpeg", []byte{0x49, 0x44, 0x33, 0xff, 0x00})
	if b.buf.Len() != 0 || b.mode != "" {
		t.Fatalf("二进制不该被采集: mode=%q len=%d", b.mode, b.buf.Len())
	}

	s := newRespCapture(1024)
	s.capture("text/event-stream; charset=utf-8", []byte("data: {}\n\n"))
	if s.mode != "stream" {
		t.Errorf("SSE 应识别为 stream，得到 %q", s.mode)
	}

	// 截断点落在多字节字符中间时退到字符边界：中(3B) + 文(3B)，预算 4 只能留「中」。
	u := newRespCapture(4)
	u.capture("application/json", []byte("中文abc"))
	if u.buf.String() != "中" || !u.truncated {
		t.Errorf("多字节截断不对: buf=%q truncated=%v", u.buf.String(), u.truncated)
	}
}
