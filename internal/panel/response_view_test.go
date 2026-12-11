package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// 响应内容页签的解析必须同时喂得动三种协议：OpenAI chat（流式/非流式）、
// /v1/responses 事件流、Anthropic messages。用 node 真跑 app.js 里的渲染函数，
// 断言「思考 / 回复 / 工具调用 / usage」四段都出来了，且增量不会被记两遍
// （responses 的 response.output_text.delta 曾同时命中通用 delta 兜底）。
func TestAppJSResponseView(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; response view test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('let evDetailRow = null;');
const e = src.indexOf('// 筛选下拉记住上次选择');
if (s < 0 || e < 0 || e < s) throw new Error('response view block not found');
const ctx = {
  JSON, Object, String, console,
  esc: x => String(x == null ? '' : x),
  formatEventNum: n => String(n),
  $: () => ({}), setHTML: () => {}, api: async () => ({}),
  fmtLocalDateTime: () => '', renderEventContext: () => '',
};
vm.createContext(ctx);
vm.runInContext(src.slice(s, e) + '\nthis.render = evRenderResponse; this.digest = evDigestResponse;', ctx);

const out = {};

// 1) OpenAI chat 流式：思考 + 正文 + 分片到达的工具调用 + usage。
const frames = [
  { choices: [{ delta: { reasoning_content: '想一下' } }] },
  { choices: [{ delta: { content: '你好' } }] },
  { choices: [{ delta: { tool_calls: [{ index: 0, id: 't1', function: { name: 'search', arguments: '{"q"' } }] } }] },
  { choices: [{ delta: { content: '！' } }], usage: { prompt_tokens: 7, completion_tokens: 3, total_tokens: 10 } },
];
const streamRaw = frames.map(o => 'data: ' + JSON.stringify(o)).join('\n\n') + '\n\ndata: [DONE]\n\n';
const d1 = ctx.digest(streamRaw, 'stream');
const h1 = ctx.render({ response: streamRaw, response_mode: 'stream', response_bytes: streamRaw.length });
out.sText = d1.text;
out.sThink = d1.thinking;
out.sToolName = d1.tools[0] && d1.tools[0].name;
out.sToolArgs = d1.tools[0] && d1.tools[0].arguments;
out.sUsage = d1.usage && d1.usage.total_tokens;
out.sFrames = d1.frames.length;
out.sHtmlThink = h1.indexOf('思考过程') >= 0 && h1.indexOf('想一下') >= 0;
out.sHtmlText = h1.indexOf('回复内容') >= 0 && h1.indexOf('你好！') >= 0;
out.sHtmlTool = h1.indexOf('工具调用（1）') >= 0 && h1.indexOf('search') >= 0;
out.sHtmlUsage = h1.indexOf('用量 usage') >= 0 && h1.indexOf('输入 token') >= 0;
out.sHtmlTimeline = h1.indexOf('逐帧时间线（5 帧') >= 0;
out.sHtmlRaw = h1.indexOf('SSE 原文') >= 0;

// 2) /v1/responses 事件流：增量只能记一遍，completed 带 usage/status。
const rf = [
  { type: 'response.output_text.delta', delta: 'A' },
  { type: 'response.reasoning_summary_text.delta', delta: 'R' },
  { type: 'response.output_item.added', output_index: 0, item: { type: 'function_call', name: 'run', call_id: 'c9' } },
  { type: 'response.function_call_arguments.delta', output_index: 0, delta: '{"x":1}' },
  { type: 'response.completed', response: { object: 'response', status: 'completed', usage: { input_tokens: 1, output_tokens: 2, total_tokens: 3 } } },
];
const respRaw = rf.map(o => 'event: ' + o.type + '\ndata: ' + JSON.stringify(o)).join('\n\n') + '\n\n';
const d2 = ctx.digest(respRaw, 'stream');
out.rText = d2.text;
out.rThink = d2.thinking;
out.rFinish = d2.finish;
out.rTool = d2.tools[0] && d2.tools[0].name;
out.rArgs = d2.tools[0] && d2.tools[0].arguments;
out.rUsage = d2.usage && d2.usage.total_tokens;

// 3) 非流式 chat：message 里一次性给出思考 / 正文 / 工具调用 / usage。
const jsonRaw = JSON.stringify({
  choices: [{ message: { reasoning_content: '深思', content: '答案', tool_calls: [{ id: 'c1', function: { name: 'fn', arguments: '{"a":1}' } }] }, finish_reason: 'stop' }],
  usage: { prompt_tokens: 5, completion_tokens: 6, total_tokens: 11 },
});
const d3 = ctx.digest(jsonRaw, 'json');
out.jText = d3.text;
out.jThink = d3.thinking;
out.jFinish = d3.finish;
out.jTool = d3.tools[0] && d3.tools[0].name;
out.jUsage = d3.usage && d3.usage.total_tokens;
const h3 = ctx.render({ response: jsonRaw, response_mode: 'json' });
out.jHtml = h3.indexOf('fn') >= 0 && h3.indexOf('合计 token') >= 0 && h3.indexOf('JSON 原文') >= 0;

// 3b) Anthropic /v1/messages 非流式：content 块数组（text / thinking / tool_use）。
const anthRaw = JSON.stringify({
  type: 'message', role: 'assistant', stop_reason: 'tool_use',
  content: [
    { type: 'thinking', thinking: '琢磨' },
    { type: 'text', text: '给你查' },
    { type: 'tool_use', id: 'tu1', name: 'lookup', input: { q: 'x' } },
  ],
  usage: { input_tokens: 8, output_tokens: 4 },
});
const d4 = ctx.digest(anthRaw, 'json');
out.aText = d4.text;
out.aThink = d4.thinking;
out.aFinish = d4.finish;
out.aTool = d4.tools[0] && d4.tools[0].name;
out.aArgs = d4.tools[0] && d4.tools[0].arguments;

// 4) 没有记录响应时给出可操作的空态，不能空白。
out.empty = ctx.render({}).indexOf('没有记录响应内容') >= 0;

process.stdout.write(JSON.stringify(out));`

	f, err := os.CreateTemp(t.TempDir(), "respview-*.cjs")
	if err != nil {
		t.Fatalf("temp file: %v", err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatalf("write script: %v", err)
	}
	f.Close()

	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("node failed: %v\n%s", err, out)
	}
	var got struct {
		SText         string `json:"sText"`
		SThink        string `json:"sThink"`
		SToolName     string `json:"sToolName"`
		SToolArgs     string `json:"sToolArgs"`
		SUsage        int    `json:"sUsage"`
		SFrames       int    `json:"sFrames"`
		SHtmlThink    bool   `json:"sHtmlThink"`
		SHtmlText     bool   `json:"sHtmlText"`
		SHtmlTool     bool   `json:"sHtmlTool"`
		SHtmlUsage    bool   `json:"sHtmlUsage"`
		SHtmlTimeline bool   `json:"sHtmlTimeline"`
		SHtmlRaw      bool   `json:"sHtmlRaw"`
		RText         string `json:"rText"`
		RThink        string `json:"rThink"`
		RFinish       string `json:"rFinish"`
		RTool         string `json:"rTool"`
		RArgs         string `json:"rArgs"`
		RUsage        int    `json:"rUsage"`
		JText         string `json:"jText"`
		JThink        string `json:"jThink"`
		JFinish       string `json:"jFinish"`
		JTool         string `json:"jTool"`
		JUsage        int    `json:"jUsage"`
		JHtml         bool   `json:"jHtml"`
		AText         string `json:"aText"`
		AThink        string `json:"aThink"`
		AFinish       string `json:"aFinish"`
		ATool         string `json:"aTool"`
		AArgs         string `json:"aArgs"`
		Empty         bool   `json:"empty"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("bad json: %v\n%s", err, out)
	}
	if got.SText != "你好！" || got.SThink != "想一下" {
		t.Errorf("chat 流式增量拼接不对: text=%q think=%q", got.SText, got.SThink)
	}
	if got.SToolName != "search" || got.SToolArgs != `{"q"` {
		t.Errorf("工具分片应按 index 合并: name=%q args=%q", got.SToolName, got.SToolArgs)
	}
	if got.SUsage != 10 || got.SFrames != 5 {
		t.Errorf("usage=%d frames=%d (want 10, 5)", got.SUsage, got.SFrames)
	}
	if !got.SHtmlThink || !got.SHtmlText || !got.SHtmlTool || !got.SHtmlUsage || !got.SHtmlTimeline || !got.SHtmlRaw {
		t.Errorf("流式页面缺段: %+v", got)
	}
	if got.RText != "A" || got.RThink != "R" {
		t.Errorf("responses 事件流增量被重复计入: text=%q think=%q", got.RText, got.RThink)
	}
	if got.RFinish != "completed" || got.RTool != "run" || got.RArgs != `{"x":1}` || got.RUsage != 3 {
		t.Errorf("responses 汇总不对: finish=%q tool=%q args=%q usage=%d", got.RFinish, got.RTool, got.RArgs, got.RUsage)
	}
	if got.JText != "答案" || got.JThink != "深思" || got.JFinish != "stop" || got.JTool != "fn" || got.JUsage != 11 {
		t.Errorf("非流式解析不对: %+v", got)
	}
	if !got.JHtml {
		t.Error("非流式页面应给出工具调用 + usage + 原文兜底")
	}
	if got.AText != "给你查" || got.AThink != "琢磨" || got.AFinish != "tool_use" || got.ATool != "lookup" {
		t.Errorf("Anthropic 非流式解析不对: %+v", got)
	}
	if strings.TrimSpace(got.AArgs) != `{"q":"x"}` {
		t.Errorf("Anthropic 工具入参不对: %q", got.AArgs)
	}
	if !got.Empty {
		t.Error("没有响应时应给出可操作空态")
	}
	if strings.Contains(got.SText, "想一下") {
		t.Error("思考内容混进了回复正文")
	}
}
