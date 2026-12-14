package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

// eventsTestTools is the request's declarations as a client sends them: what a
// tool call written as text is checked against, and where a parameter's type
// comes from.
const eventsTestTools = `[
	{"type":"function","function":{"name":"fs_read","parameters":{"type":"object","properties":{"path":{"type":"string"},"limit":{"type":"integer"}}}}},
	{"type":"function","function":{"name":"web_search","parameters":{"type":"object","properties":{"queries":{"type":"array"},"note":{"type":"string"}}}}},
	{"type":"function","function":{"name":"Bash","parameters":{"type":"object","properties":{"command":{"type":"string"}}}}}
]`

func eventsTools(t *testing.T) []chatTool {
	t.Helper()
	var tools []chatTool
	if err := json.Unmarshal([]byte(eventsTestTools), &tools); err != nil {
		t.Fatalf("tools: %v", err)
	}
	return tools
}

// chunkFrame is one Qoder SSE frame carrying this OpenAI chunk as its body.
func chunkFrame(chunk map[string]any) string { return sseOf(mustJSON(chunk)) }

func deltaFrame(delta map[string]any) string {
	return chunkFrame(map[string]any{"choices": []any{map[string]any{"delta": delta}}})
}

func textFrame(text string) string {
	return deltaFrame(map[string]any{"content": text})
}

func reasoningFrame(text string) string {
	return deltaFrame(map[string]any{"reasoning_content": text})
}

func finishFrame(reason string) string {
	return chunkFrame(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": reason}}})
}

// usageFrame is the chunk Qoder sends after the finish, with no choices.
func usageFrame(prompt, completion, cached, reasoning int) string {
	usage := map[string]any{"prompt_tokens": prompt, "completion_tokens": completion}
	if cached > 0 {
		usage["prompt_tokens_details"] = map[string]any{"cached_tokens": cached}
	}
	if reasoning > 0 {
		usage["completion_tokens_details"] = map[string]any{"reasoning_tokens": reasoning}
	}
	return chunkFrame(map[string]any{"choices": []any{}, "usage": usage})
}

func nativeFrame(calls ...map[string]any) string {
	return deltaFrame(map[string]any{"tool_calls": calls})
}

// upstreamCall is one delta.tool_calls entry; an empty field is left out, as a
// stream that names a call after its id and arguments sends it.
func upstreamCall(index int, id, name, args string) map[string]any {
	function := map[string]any{}
	if name != "" {
		function["name"] = name
	}
	if args != "" {
		function["arguments"] = args
	}
	call := map[string]any{"index": index, "function": function}
	if id != "" {
		call["id"] = id
	}
	return call
}

// runEvents reads frames the way an executor does: feed, then flush.
func runEvents(t *testing.T, tools []chatTool, frames ...string) []qoderEvent {
	t.Helper()
	q := newQoderEvents(tools)
	var out []qoderEvent
	for _, frame := range frames {
		out = append(out, q.feed([]byte(frame))...)
	}
	return append(out, q.flush()...)
}

// eventSummary is what an answer came to, for comparing against a want.
type eventSummary struct {
	text      string
	reasoning string
	calls     []string
	args      []string
	stop      string
	usage     *openAIUsage
	err       *qoderFailure
}

func summarize(events []qoderEvent) eventSummary {
	var s eventSummary
	for _, e := range events {
		switch {
		case e.Err != nil:
			s.err = e.Err
		case e.Tool != nil:
			s.calls = append(s.calls, fmt.Sprintf("%d %s %s", e.Tool.Index, e.Tool.Name, e.Tool.Args))
			if e.Tool.ID == "" {
				s.calls[len(s.calls)-1] += " (no id)"
			}
		case e.Args != nil:
			s.args = append(s.args, fmt.Sprintf("%d %s", e.Args.Index, e.Args.Text))
		case e.Reasoning != "":
			s.reasoning += e.Reasoning
		case e.Text != "":
			s.text += e.Text
		case e.Stop != "":
			s.stop, s.usage = e.Stop, e.Usage
		}
	}
	return s
}

type wantEvents struct {
	text      string
	reasoning string
	calls     []string
	args      []string
	stop      string
	usage     *openAIUsage
	errStatus int
	errCode   string
	errText   string
	nameless  bool
}

func TestQoderEvents(t *testing.T) {
	fenced := "```\nThe model writes <function_calls><invoke name=\"fs_read\"><parameter name=\"path\">x</parameter></invoke></function_calls> like this\n```"
	invokeCall := `<function_calls><invoke name="fs_read"><parameter name="path">x.txt</parameter></invoke></function_calls>`
	undeclared := `<function_calls><invoke name="not_declared"><parameter name="path">x</parameter></invoke></function_calls>`

	cases := []struct {
		name   string
		frames []string
		want   wantEvents
	}{
		{
			name: "text and reasoning before a native call named late",
			frames: []string{
				textFrame("Let me look at that."),
				reasoningFrame("thinking it over"),
				nativeFrame(upstreamCall(0, "call_up_1", "", `{"path":`)),
				nativeFrame(upstreamCall(0, "", "fs_read", `"a.txt"}`)),
				nativeFrame(upstreamCall(0, "", "", `,"limit":5}`)),
				nativeFrame(upstreamCall(1, "call_up_2", "web_search", `{"queries":["x"]}`)),
				finishFrame("tool_calls"),
				usageFrame(7, 3, 2, 1),
			},
			want: wantEvents{
				text:      "Let me look at that.",
				reasoning: "thinking it over",
				calls:     []string{`0 fs_read {"path":"a.txt"}`, `1 web_search {"queries":["x"]}`},
				args:      []string{`0 ,"limit":5}`},
				stop:      "tool_calls",
				usage:     &openAIUsage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10, CachedTokens: 2, ReasoningTokens: 1},
			},
		},
		{
			name:   "think blocks in content become reasoning",
			frames: []string{textFrame("<think>hidden thought</think>before after")},
			want:   wantEvents{text: "before after", reasoning: "hidden thought", stop: "stop"},
		},
		{
			name:   "literal think tags in code stay text",
			frames: []string{textFrame(`const thinkOpen = "<think>"; const thinkClose = "</think>";`)},
			want:   wantEvents{text: `const thinkOpen = "<think>"; const thinkClose = "</think>";`, stop: "stop"},
		},
		{
			name:   "stray think close tag is an upstream error",
			frames: []string{textFrame("line</think>pull the wool.</think>##Case")},
			want:   wantEvents{errStatus: 502, errText: unmatchedThinkCloseText},
		},
		{
			name:   "observed noise fails before garbage reaches text",
			frames: []string{textFrame("line</think>pull the wool.</think>##Case already completed技术 system training， (</think>I</think>Actual work been execute completed recovery.语句</think>")},
			want:   wantEvents{errStatus: 502, errText: unmatchedThinkCloseText},
		},
		{
			name:   "observed noise with newline fails before garbage reaches text",
			frames: []string{textFrame("The baseball journal needs head nature provide useful information.\n\n summarizeThe system plan，</think>Brief</think> summary</think>Let user wants: enter application currently and Princeton exact discussion.We encountered ( question � the#\"I just can run my工程师 Received Craft produced tool stdexec47Evaluate final following plan为 Wach helpful Nice</think></think>")},
			want:   wantEvents{errStatus: 502, errText: unmatchedThinkCloseText},
		},
		{
			name:   "observed noise with apostrophe fails before garbage reaches text",
			frames: []string{textFrame("ll analysis observed's execution shows users bearing succeeded.</think>代语言模型就 default</think> text:I user wants we, Chinese stone itTo current response planpending tasks) 《 feature")},
			want:   wantEvents{errStatus: 502, errText: unmatchedThinkCloseText},
		},
		{
			name:   "think tags split across frames",
			frames: []string{textFrame("<thi"), textFrame("nk>hidden</thi"), textFrame("nk>before after")},
			want:   wantEvents{text: "before after", reasoning: "hidden", stop: "stop"},
		},
		{
			name:   "unclosed think block at stream end becomes reasoning",
			frames: []string{textFrame("<think>hidden")},
			want:   wantEvents{reasoning: "hidden", stop: "stop"},
		},
		{
			name:   "partial think opener at stream end stays text",
			frames: []string{textFrame("<thi")},
			want:   wantEvents{text: "<thi", stop: "stop"},
		},
		{
			name:   "think block before a tool call keeps both channels",
			frames: []string{textFrame("<think>plan</think><tool_call>\n" + `{"name":"fs_read","arguments":{"path":"README.md"}}` + "\n</tool_call>")},
			want: wantEvents{
				reasoning: "plan",
				calls:     []string{`0 fs_read {"path":"README.md"}`},
				stop:      "tool_calls",
			},
		},
		{
			name:   "tool_call wrapping a JSON call",
			frames: []string{textFrame("<tool_call>\n" + `{"name":"fs_read","arguments":{"path":"README.md"}}` + "\n</tool_call>")},
			want: wantEvents{
				calls: []string{`0 fs_read {"path":"README.md"}`},
				stop:  "tool_calls",
			},
		},
		{
			name:   "tool_call wrapping an XML function body",
			frames: []string{textFrame(`<tool_call><function=web_search><parameter=queries>["a","b"]</parameter><parameter=note>hi</parameter></function></tool_call>`)},
			want: wantEvents{
				calls: []string{`0 web_search {"note":"hi","queries":["a","b"]}`},
				stop:  "tool_calls",
			},
		},
		{
			name:   "bare XML function keeps a string parameter as text",
			frames: []string{textFrame(`<function=Bash><parameter=command>[1, 2]</parameter></function>`)},
			want: wantEvents{
				calls: []string{`0 Bash {"command":"[1, 2]"}`},
				stop:  "tool_calls",
			},
		},
		{
			name:   "bare invoke call drops the close tags after it",
			frames: []string{textFrame(invokeCall + " then this")},
			want: wantEvents{
				// The close tag and the blank after it are dropped, not shown.
				text:  "then this",
				calls: []string{`0 fs_read {"path":"x.txt"}`},
				stop:  "tool_calls",
			},
		},
		{
			name:   "a call in a code fence stays text",
			frames: []string{textFrame(fenced)},
			want:   wantEvents{text: fenced, stop: "stop"},
		},
		{
			name:   "an unreadable block in a code fence stays text",
			frames: []string{textFrame("```\n<tool_call>{not json}</tool_call>\n```")},
			want:   wantEvents{text: "```\n<tool_call>{not json}</tool_call>\n```", stop: "stop"},
		},
		{
			name:   "a call to a tool the request never declared stays text",
			frames: []string{textFrame(undeclared)},
			want:   wantEvents{text: undeclared, stop: "stop"},
		},
		{
			name:   "a call that cannot be read is an error, not text",
			frames: []string{textFrame(`<tool_call>{not json}</tool_call>`)},
			want:   wantEvents{errStatus: 502, errText: unreadableCallText},
		},
		{
			name:   "a call cut off at stream end is an error",
			frames: []string{textFrame(`<tool_call>{"name":"fs_read","arguments":{"path":"a`)},
			want:   wantEvents{errStatus: 502, errText: cutShortCallText},
		},
		{
			name:   "a whole JSON block with no close still counts at the end",
			frames: []string{textFrame(`<tool_call>{"name":"fs_read","arguments":{"path":"a"}}`)},
			want: wantEvents{
				calls: []string{`0 fs_read {"path":"a"}`},
				stop:  "tool_calls",
			},
		},
		{
			name:   "a bare call cut off at stream end is an error",
			frames: []string{textFrame(`<function_calls><invoke name="fs_read"><parameter name="path">a`)},
			want:   wantEvents{errStatus: 502, errText: cutShortCallText},
		},
		{
			name:   "a nameless native call with nothing said is an error",
			frames: []string{nativeFrame(upstreamCall(0, "call_up_9", "", `{"path":"a"}`)), finishFrame("tool_calls")},
			want:   wantEvents{errStatus: 502, errText: namelessCallText, nameless: true},
		},
		{
			name:   "a nameless native call after an answer began is dropped",
			frames: []string{textFrame("Sure. "), nativeFrame(upstreamCall(0, "call_up_9", "", `{"path":"a"}`)), finishFrame("tool_calls")},
			want:   wantEvents{text: "Sure. ", stop: "stop"},
		},
		{
			name:   "the usage chunk after the finish is kept",
			frames: []string{textFrame("Hi"), finishFrame("length"), usageFrame(5, 2, 0, 0)},
			want:   wantEvents{text: "Hi", stop: "length", usage: &openAIUsage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7}},
		},
		{
			name:   "a queue notice said in an OK frame keeps its status",
			frames: []string{sseOf(`{"code":10605,"message":"busy","queue":{"isQueued":true,"retryAfterSeconds":12}}`)},
			want:   wantEvents{errStatus: 503, errCode: queuedCode, errText: "try again in 12s"},
		},
		{
			name:   "a frame that is not a 200 is the turn's failure",
			frames: []string{"data: " + mustJSON(map[string]any{"statusCodeValue": 403, "body": `{"code":105,"message":"Login expired"}`}) + "\n\n"},
			want:   wantEvents{errStatus: 401, errCode: "105", errText: "sign in again"},
		},
		{
			name:   "DONE ends the reading, not the answer",
			frames: []string{textFrame("Hi"), sseOf("[DONE]"), textFrame("read past the end")},
			want:   wantEvents{text: "Hi", stop: "stop"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := summarize(runEvents(t, eventsTools(t), c.frames...))
			if got.text != c.want.text {
				t.Errorf("text = %q, want %q", got.text, c.want.text)
			}
			if got.reasoning != c.want.reasoning {
				t.Errorf("reasoning = %q, want %q", got.reasoning, c.want.reasoning)
			}
			if !reflect.DeepEqual(got.calls, c.want.calls) {
				t.Errorf("calls = %v, want %v", got.calls, c.want.calls)
			}
			if !reflect.DeepEqual(got.args, c.want.args) {
				t.Errorf("args = %v, want %v", got.args, c.want.args)
			}
			if got.stop != c.want.stop {
				t.Errorf("stop = %q, want %q", got.stop, c.want.stop)
			}
			if !reflect.DeepEqual(got.usage, c.want.usage) {
				t.Errorf("usage = %+v, want %+v", got.usage, c.want.usage)
			}
			switch {
			case c.want.errStatus == 0:
				if got.err != nil {
					t.Fatalf("err = %+v, want none", got.err)
				}
				return
			case got.err == nil:
				t.Fatalf("err = none, want %d", c.want.errStatus)
			}
			if got.err.Status != c.want.errStatus {
				t.Errorf("err status = %d, want %d", got.err.Status, c.want.errStatus)
			}
			if got.err.Code != c.want.errCode {
				t.Errorf("err code = %q, want %q", got.err.Code, c.want.errCode)
			}
			if !strings.Contains(got.err.Message, c.want.errText) {
				t.Errorf("err message = %q, want %q in it", got.err.Message, c.want.errText)
			}
			if got.err.Nameless != c.want.nameless {
				t.Errorf("err nameless = %v, want %v", got.err.Nameless, c.want.nameless)
			}
			if got.stop != "" {
				t.Errorf("stop = %q after an error, want none", got.stop)
			}
		})
	}
}

func TestQoderEventsHoldsAPartialTag(t *testing.T) {
	q := newQoderEvents(eventsTools(t))
	if got := q.feed([]byte(textFrame("<tool_"))); len(got) != 0 {
		t.Fatalf("a partial tag went out early: %+v", got)
	}
	got := q.feed([]byte(textFrame(`call>{"name":"fs_read","arguments":{"path":"a"}}</tool_call>`)))
	if len(got) != 1 || got[0].Tool == nil || got[0].Tool.Name != "fs_read" || got[0].Tool.Index != 0 || got[0].Tool.ID == "" {
		t.Fatalf("events = %+v", got)
	}
}

func TestQoderEventsHoldsABareOpener(t *testing.T) {
	q := newQoderEvents(eventsTools(t))
	if got := q.feed([]byte(textFrame("before <invoke name="))); len(got) != 1 || got[0].Text != "before " {
		t.Fatalf("events = %+v", got)
	}
	got := q.feed([]byte(textFrame(`"fs_read"><parameter name="path">a</parameter></invoke></function_calls>`)))
	if len(got) != 1 || got[0].Tool == nil || got[0].Tool.Args != `{"path":"a"}` {
		t.Fatalf("events = %+v", got)
	}
}

func TestQoderEventsNeverEmitsAnUnnamedNativeCall(t *testing.T) {
	q := newQoderEvents(eventsTools(t))
	if got := q.feed([]byte(nativeFrame(upstreamCall(0, "call_up_1", "", `{"path":`)))); len(got) != 0 {
		t.Fatalf("events before the name = %+v", got)
	}
	got := q.feed([]byte(nativeFrame(upstreamCall(0, "", "fs_read", `"a.txt"}`))))
	if len(got) != 1 || got[0].Tool == nil {
		t.Fatalf("events = %+v", got)
	}
	if got[0].Tool.ID != "call_up_1" || got[0].Tool.Name != "fs_read" || got[0].Tool.Args != `{"path":"a.txt"}` {
		t.Fatalf("tool = %+v", got[0].Tool)
	}
}

func TestQoderEventsEmittedToolSetsTheStopReason(t *testing.T) {
	q := newQoderEvents(eventsTools(t))
	q.feed([]byte(textFrame(`<tool_call>{"name":"fs_read","arguments":{"path":"a"}}</tool_call>`)))
	if !q.toolEmitted() {
		t.Fatal("toolEmitted = false after a text call")
	}
	stop := summarize(q.flush())
	if stop.stop != "tool_calls" {
		t.Fatalf("stop = %q", stop.stop)
	}
}

func TestTextCallBecomesOpenAIFrames(t *testing.T) {
	events := runEvents(t, eventsTools(t), textFrame(`<tool_call>{"name":"fs_read","arguments":{"path":"a"}}</tool_call>`))
	answer := newStreamAnswer("ultimate")
	var frames [][]byte
	for _, e := range events {
		frames = append(frames, answer.frames(e)...)
	}
	joined := string(bytes.Join(frames, nil))
	for _, want := range []string{`"tool_calls"`, `"name":"fs_read"`, `"arguments":"{\"path\":\"a\"}"`, `"finish_reason":"tool_calls"`} {
		if !strings.Contains(joined, want) {
			t.Fatalf("frames = %s, want %s", joined, want)
		}
	}
	if len(answer.done()) == 0 {
		t.Fatal("no [DONE] after the answer")
	}
	payload, failure := completionFromEvents("ultimate", events)
	if failure != nil {
		t.Fatalf("completion failure = %+v", failure)
	}
	var answer2 struct {
		Choices []struct {
			Message struct {
				ToolCalls []completionCall `json:"tool_calls"`
			} `json:"message"`
			Finish string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(payload, &answer2); err != nil {
		t.Fatal(err)
	}
	if len(answer2.Choices[0].Message.ToolCalls) != 1 || answer2.Choices[0].Finish != "tool_calls" {
		t.Fatalf("completion = %s", payload)
	}
}

// QoDuck's daily free allowance ends with a 403 frame asking the account to
// confirm paid usage. That is an allowance, not a lapsed sign-in: the credential
// keeps answering with every other model.
func TestPaidConfirmOfferIsAnAllowanceNotALapsedSignIn(t *testing.T) {
	inner := `{"code":"145","confirmationExpiresAt":1794326400000,"message":"Daily allowance exhausted. Confirm to continue at normal model prices using credits.","modelKey":"lmodel","subCode":"MODEL_PAID_CONFIRM_REQUIRED"}`
	frame := "data: " + mustJSON(map[string]any{"statusCodeValue": 403, "statusCode": "FORBIDDEN", "body": inner}) + "\n\n"
	events := newQoderEvents(nil)
	out := events.feed([]byte(frame))
	if len(out) != 1 || out[0].Err == nil {
		t.Fatalf("events = %+v", out)
	}
	f := out[0].Err
	if f.Status != 429 || f.Lapsed || f.CredentialScoped || f.Code != "145" {
		t.Fatalf("failure = %+v", f)
	}
	if !strings.Contains(strings.ToLower(f.Message), "daily allowance") {
		t.Fatalf("message = %q", f.Message)
	}
}

// Qoder CN can wrap a 10605 / RESOURCE_LIMIT queue notice inside two nested
// JSON message strings under a 403 SSE frame. That must surface as
// upstream_busy with RetryAfterSeconds rather than reauth_required.
func TestNestedResourceLimitQueueFrameIsNotALapsedSignIn(t *testing.T) {
	frame := `data:{"headers":{"Content-Type":["application/json"],"Retry-After":["60"]},"body":"{\"code\":\"403\",\"message\":\"{\\\"code\\\":\\\"10605\\\",\\\"message\\\":\\\"{\\\\\\\"errorCode\\\\\\\":0,\\\\\\\"isQueued\\\\\\\":true,\\\\\\\"modelKey\\\\\\\":\\\\\\\"dfmodel\\\\\\\",\\\\\\\"queueCount\\\\\\\":1,\\\\\\\"queueType\\\\\\\":\\\\\\\"p4\\\\\\\",\\\\\\\"retryAfterSeconds\\\\\\\":60,\\\\\\\"serviceAvailable\\\\\\\":true,\\\\\\\"subCode\\\\\\\":\\\\\\\"RESOURCE_LIMIT\\\\\\\",\\\\\\\"waitTime\\\\\\\":60}\\\",\\\"subCode\\\":\\\"RESOURCE_LIMIT\\\"}\"}","statusCodeValue":403,"statusCode":"FORBIDDEN"}` + "\n\n"
	events := newQoderEvents(nil)
	out := events.feed([]byte(frame))
	if len(out) != 1 || out[0].Err == nil {
		t.Fatalf("events = %+v", out)
	}
	f := out[0].Err
	if f.Status != http.StatusServiceUnavailable || f.Lapsed || !f.Queue || f.CredentialScoped || f.Code != queuedCode || f.RetryAfter != 60 {
		t.Fatalf("failure = %+v", f)
	}
	if !strings.Contains(f.Message, "dfmodel") || !strings.Contains(f.Message, "60s") {
		t.Fatalf("message = %q", f.Message)
	}
	var perr *pluginabi.Error
	if err := decisionError(f); !errors.As(err, &perr) {
		t.Fatalf("decisionError = %#v", err)
	} else if perr.Code != "upstream_busy" || perr.HTTPStatus != http.StatusServiceUnavailable || perr.RetryAfterSeconds != 60 || perr.CredentialScoped {
		t.Fatalf("plugin error = %+v", perr)
	}
}

func TestClassifyUpstreamUnwrapsNestedJSON(t *testing.T) {
	nestedQueueBody := `{"code":"403","message":"{\"code\":\"10605\",\"message\":\"{\\\"errorCode\\\":0,\\\"isQueued\\\":true,\\\"modelKey\\\":\\\"qmodel_latest\\\",\\\"queueCount\\\":1,\\\"queueType\\\":\\\"p4\\\",\\\"retryAfterSeconds\\\":60,\\\"serviceAvailable\\\":true,\\\"subCode\\\":\\\"RESOURCE_LIMIT\\\",\\\"waitTime\\\":60}\",\"subCode\":\"RESOURCE_LIMIT\"}"}`
	wholeEnvelope := `{"headers":{"Content-Type":["application/json"],"Retry-After":["60"]},"body":` + mustJSON(nestedQueueBody) + `,"statusCodeValue":403,"statusCode":"FORBIDDEN"}`

	cases := []struct {
		name           string
		status         int
		headers        http.Header
		body           string
		wantStatus     int
		wantCode       string
		wantQueue      bool
		wantLapsed     bool
		wantRetryAfter int
		wantSubstr     string
	}{
		{
			name:           "double-encoded 403 queue payload",
			status:         403,
			headers:        http.Header{"Retry-After": {"60"}},
			body:           nestedQueueBody,
			wantStatus:     503,
			wantCode:       queuedCode,
			wantQueue:      true,
			wantRetryAfter: 60,
			wantSubstr:     "qmodel_latest",
		},
		{
			name:           "whole envelope body with headers",
			status:         403,
			body:           wholeEnvelope,
			wantStatus:     503,
			wantCode:       queuedCode,
			wantQueue:      true,
			wantRetryAfter: 60,
			wantSubstr:     "qmodel_latest",
		},
		{
			name:           "nested RESOURCE_LIMIT uses Retry-After header",
			status:         403,
			headers:        http.Header{"retry-after": {"45"}},
			body:           `{"code":"403","message":"{\"subCode\":\"RESOURCE_LIMIT\",\"message\":\"busy\"}"}`,
			wantStatus:     503,
			wantCode:       queuedCode,
			wantQueue:      true,
			wantRetryAfter: 45,
			wantSubstr:     "45s",
		},
		{
			name:           "nested waitTime fallback without retryAfterSeconds",
			status:         403,
			body:           `{"code":"403","message":"{\"isQueued\":true,\"modelKey\":\"dfmodel\",\"waitTime\":25}"}`,
			wantStatus:     503,
			wantCode:       queuedCode,
			wantQueue:      true,
			wantRetryAfter: 25,
			wantSubstr:     "25s",
		},
		{
			name:       "nested 145 allowance stays 429 not lapsed",
			status:     403,
			body:       `{"code":"403","message":"{\"code\":\"145\",\"subCode\":\"MODEL_PAID_CONFIRM_REQUIRED\",\"message\":\"Daily allowance exhausted.\"}"}`,
			wantStatus: 429,
			wantCode:   allowanceCode,
			wantSubstr: "Daily allowance",
		},
		{
			name:       "nested 105 still marks sign-in lapsed",
			status:     403,
			body:       `{"code":"403","message":"{\"code\":\"105\",\"message\":\"Login expired\"}"}`,
			wantStatus: 401,
			wantCode:   "105",
			wantLapsed: true,
			wantSubstr: "sign in again",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyUpstream(tc.status, tc.headers, []byte(tc.body))
			if got.Status != tc.wantStatus || got.Code != tc.wantCode || got.Queue != tc.wantQueue || got.Lapsed != tc.wantLapsed || got.RetryAfter != tc.wantRetryAfter {
				t.Fatalf("got = %+v", got)
			}
			if tc.wantSubstr != "" && !strings.Contains(got.Message, tc.wantSubstr) {
				t.Fatalf("message = %q, want %q", got.Message, tc.wantSubstr)
			}
		})
	}
}

func TestSSEFrameHeadersCarryRetryAfter(t *testing.T) {
	frame := "data:" + mustJSON(map[string]any{
		"statusCodeValue": 403,
		"headers":         map[string][]string{"retry-after": {"75"}},
		"body":            `{"code":"403","message":"{\"code\":\"10605\",\"subCode\":\"RESOURCE_LIMIT\",\"message\":\"queued\"}"}`,
	}) + "\n\n"
	out := newQoderEvents(nil).feed([]byte(frame))
	if len(out) != 1 || out[0].Err == nil {
		t.Fatalf("events = %+v", out)
	}
	f := out[0].Err
	if f.Status != 503 || !f.Queue || f.Lapsed || f.RetryAfter != 75 {
		t.Fatalf("failure = %+v", f)
	}
}

func splitIntoChunks(s string, size int) []string {
	if size <= 0 || len(s) <= size {
		return []string{s}
	}
	var out []string
	for i := 0; i < len(s); i += size {
		end := i + size
		if end > len(s) {
			end = len(s)
		}
		out = append(out, s[i:end])
	}
	return out
}

func splitInsideTag(s, tag string, cut int) []string {
	idx := strings.Index(s, tag)
	if idx < 0 || cut <= 0 || cut >= len(tag) {
		return []string{s}
	}
	at := idx + cut
	return []string{s[:at], s[at:]}
}

func framesForChunks(chunks []string) []string {
	frames := make([]string, 0, len(chunks))
	for _, c := range chunks {
		frames = append(frames, textFrame(c))
	}
	return frames
}

func assertSummaryMatches(t *testing.T, label string, got eventSummary, want wantEvents) {
	t.Helper()
	if got.text != want.text {
		t.Errorf("%s: text = %q, want %q", label, got.text, want.text)
	}
	if got.reasoning != want.reasoning {
		t.Errorf("%s: reasoning = %q, want %q", label, got.reasoning, want.reasoning)
	}
	if got.stop != want.stop {
		t.Errorf("%s: stop = %q, want %q", label, got.stop, want.stop)
	}
	switch {
	case want.errStatus == 0:
		if got.err != nil {
			t.Fatalf("%s: err = %+v, want none", label, got.err)
		}
	case got.err == nil:
		t.Fatalf("%s: err = none, want %d", label, want.errStatus)
	default:
		if got.err.Status != want.errStatus {
			t.Errorf("%s: err status = %d, want %d", label, got.err.Status, want.errStatus)
		}
		if !strings.Contains(got.err.Message, want.errText) {
			t.Errorf("%s: err message = %q, want %q in it", label, got.err.Message, want.errText)
		}
	}
}

func TestThoughtSplitterCodeContextAndEdgeCases(t *testing.T) {
	const literalLine = "const thinkOpen = \"<think>\"; const thinkClose = \"</think>\";\n"
	repeatedLiterals := strings.Repeat(literalLine, 15)
	fencedManyCloses := "```xml\n" + strings.Repeat("</think>\n", 15) + "```"
	tildeFenceManyCloses := "~~~xml\n" + strings.Repeat("<think>a</think>\n</think>\n", 8) + "~~~"
	fourTickFence := "````markdown\n```\n</think>\n```\n````"
	indentedBlock := "    <think>\n    step 1\n    </think>\n    done"
	indentedCloses := "    </think>\n    </think>"
	tabIndentedBlock := "\t<think>\n\t</think>"
	longProseThenManyCloses := strings.Repeat("Normal prose sentence. ", 12) + strings.Repeat("</think> ", 20)
	leadingWSOverLimit := strings.Repeat(" ", maxLeadingWhitespace+1) + "</think>noise"

	cases := []struct {
		name  string
		input string
		want  wantEvents
	}{
		{
			name:  "short preamble followed by paired think block",
			input: "Sure!\n<think>hello world</think> Final answer.",
			want:  wantEvents{text: "Sure!\n Final answer.", reasoning: "hello world", stop: "stop"},
		},
		{
			name:  "non-leading think containing equals and quotes",
			input: "Okay\n<think>a = 1; b = \"ok\"</think> result",
			want:  wantEvents{text: "Okay\n result", reasoning: "a = 1; b = \"ok\"", stop: "stop"},
		},
		{
			name:  "html prefix followed by paired think block",
			input: "<p>Note</p><think>reason</think> after",
			want:  wantEvents{text: "<p>Note</p> after", reasoning: "reason", stop: "stop"},
		},
		{
			name:  "html prefix followed by noise close tags still rejects",
			input: "<noise></think>foo</think>bar",
			want:  wantEvents{errStatus: 502, errText: unmatchedThinkCloseText},
		},
		{
			name:  "multiple think blocks in one answer",
			input: "<think>first</think>middle <think>second</think>end",
			want:  wantEvents{text: "middle end", reasoning: "firstsecond", stop: "stop"},
		},
		{
			name:  "single-quoted think close in technical discussion",
			input: "In Python, strip '</think>' first.",
			want:  wantEvents{text: "In Python, strip '</think>' first.", stop: "stop"},
		},
		{
			name:  "python prefixed single-quoted think close",
			input: "Use r'</think>' and rf'</think>' in regex.",
			want:  wantEvents{text: "Use r'</think>' and rf'</think>' in regex.", stop: "stop"},
		},
		{
			name:  "solitary prose mention of think close stays text",
			input: "Always close with </think> before replying.",
			want:  wantEvents{text: "Always close with </think> before replying.", stop: "stop"},
		},
		{
			name:  "leading bare think close fails immediately",
			input: "</think>noise",
			want:  wantEvents{errStatus: 502, errText: unmatchedThinkCloseText},
		},
		{
			name:  "leading spaces under four before think close fails",
			input: "   </think>noise",
			want:  wantEvents{errStatus: 502, errText: unmatchedThinkCloseText},
		},
		{
			name:  "markdown four-space indented think block stays text",
			input: indentedBlock,
			want:  wantEvents{text: indentedBlock, stop: "stop"},
		},
		{
			name:  "markdown four-space indented close tags stay text",
			input: indentedCloses,
			want:  wantEvents{text: indentedCloses, stop: "stop"},
		},
		{
			name:  "markdown tab-indented think block stays text",
			input: tabIndentedBlock,
			want:  wantEvents{text: tabIndentedBlock, stop: "stop"},
		},
		{
			name:  "fenced code block with 15 think close tags stays text",
			input: fencedManyCloses,
			want:  wantEvents{text: fencedManyCloses, stop: "stop"},
		},
		{
			name:  "tilde fenced code block with think tags stays text",
			input: tildeFenceManyCloses,
			want:  wantEvents{text: tildeFenceManyCloses, stop: "stop"},
		},
		{
			name:  "four-backtick fence wraps inner three-backtick fence",
			input: fourTickFence,
			want:  wantEvents{text: fourTickFence, stop: "stop"},
		},
		{
			name:  "15 repeated quoted literal think lines stay text without mid-stream 502",
			input: repeatedLiterals,
			want:  wantEvents{text: repeatedLiterals, stop: "stop"},
		},
		{
			name:  "mid-stream 20 unquoted close tags after prose never trigger 502",
			input: longProseThenManyCloses,
			want:  wantEvents{text: longProseThenManyCloses, stop: "stop"},
		},
		{
			name:  "mid-stream close tags after valid think block never trigger 502",
			input: "<think>plan</think>" + strings.Repeat("</think> ", 15),
			want:  wantEvents{text: strings.Repeat("</think> ", 15), reasoning: "plan", stop: "stop"},
		},
		{
			name:  "nested think tags preserve inner tags in reasoning",
			input: "<think>outer <think>inner</think> still outer</think>Final",
			want:  wantEvents{text: "Final", reasoning: "outer <think>inner</think> still outer", stop: "stop"},
		},
		{
			name:  "inline code close tag inside think does not truncate reasoning",
			input: "<think>Remember to strip `</think>` before replying.</think>Final",
			want:  wantEvents{text: "Final", reasoning: "Remember to strip `</think>` before replying.", stop: "stop"},
		},
		{
			name:  "double-backtick inline code inside think does not truncate reasoning",
			input: "<think>Handle `` `</think>` `` carefully.</think>Final",
			want:  wantEvents{text: "Final", reasoning: "Handle `` `</think>` `` carefully.", stop: "stop"},
		},
		{
			name:  "fenced code block inside think does not truncate reasoning",
			input: "<think>Example:\n```xml\n</think>\n```\nDone.</think>Final",
			want:  wantEvents{text: "Final", reasoning: "Example:\n```xml\n</think>\n```\nDone.", stop: "stop"},
		},
		{
			name:  "blank line resets unclosed inline backtick inside think",
			input: "<think>Check `unclosed\n\nStill closes.</think>Final",
			want:  wantEvents{text: "Final", reasoning: "Check `unclosed\n\nStill closes.", stop: "stop"},
		},
		{
			name:  "three-backtick inline span on one line closes cleanly before think",
			input: "```</think>```<think>plan</think>Final",
			want:  wantEvents{text: "```</think>```Final", reasoning: "plan", stop: "stop"},
		},
		{
			name:  "pure whitespace response flushes verbatim",
			input: "\n   \n",
			want:  wantEvents{text: "\n   \n", stop: "stop"},
		},
		{
			name:  "leading whitespace beyond 4KB cap commits cleanly without mid-stream 502",
			input: leadingWSOverLimit,
			want:  wantEvents{text: leadingWSOverLimit, stop: "stop"},
		},
		{
			name:  "unclosed quote before two close tags in bootstrap still rejects",
			input: `He said "oops </think> bar </think>`,
			want:  wantEvents{errStatus: 502, errText: unmatchedThinkCloseText},
		},
		{
			name:  "closed quote containing two close tags stays text",
			input: `const msg = "a </think> b </think>";`,
			want:  wantEvents{text: `const msg = "a </think> b </think>";`, stop: "stop"},
		},
	}

	tools := eventsTools(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			single := summarize(runEvents(t, tools, textFrame(tc.input)))
			assertSummaryMatches(t, "single", single, tc.want)

			// Verify 7-byte chunking matches single-chunk output identically.
			by7 := summarize(runEvents(t, tools, framesForChunks(splitIntoChunks(tc.input, 7))...))
			assertSummaryMatches(t, "chunk-7", by7, tc.want)
		})
	}
}

func TestThoughtSplitterRepeatedLiteralsMultiFrame(t *testing.T) {
	const literalLine = "const thinkOpen = \"<think>\"; const thinkClose = \"</think>\";\n"
	want := strings.Repeat(literalLine, 15)

	var lineFrames []string
	for i := 0; i < 15; i++ {
		lineFrames = append(lineFrames, textFrame(literalLine))
	}
	got := summarize(runEvents(t, eventsTools(t), lineFrames...))
	assertSummaryMatches(t, "line-per-frame", got, wantEvents{text: want, stop: "stop"})

	// Also split right in the middle of "<think>" and "</think>" across frames.
	by5 := summarize(runEvents(t, eventsTools(t), framesForChunks(splitIntoChunks(want, 5))...))
	assertSummaryMatches(t, "chunk-5", by5, wantEvents{text: want, stop: "stop"})
}

func TestThoughtSplitterLeadingWhitespaceBuffering(t *testing.T) {
	t.Run("newline chunk before think does not emit orphan text ahead of reasoning", func(t *testing.T) {
		q := newQoderEvents(eventsTools(t))
		if early := q.feed([]byte(textFrame("\n"))); len(early) != 0 {
			t.Fatalf("leading newline emitted early: %+v", early)
		}
		var all []qoderEvent
		all = append(all, q.feed([]byte(textFrame("<think>plan</think>hi")))...)
		all = append(all, q.flush()...)

		firstContent := -1
		firstReasoning := -1
		for i, e := range all {
			if e.Err != nil {
				t.Fatalf("unexpected error: %+v", e.Err)
			}
			if e.Reasoning != "" && firstReasoning < 0 {
				firstReasoning = i
			}
			if e.Text != "" && firstContent < 0 {
				firstContent = i
			}
		}
		if firstReasoning < 0 || firstContent < 0 || firstReasoning > firstContent {
			t.Fatalf("expected reasoning before text, got events = %+v", all)
		}
		got := summarize(all)
		assertSummaryMatches(t, "leading-nl-think", got, wantEvents{text: "hi", reasoning: "plan", stop: "stop"})
	})

	t.Run("blank line with four spaces before column-zero think still isolates reasoning", func(t *testing.T) {
		q := newQoderEvents(eventsTools(t))
		if early := q.feed([]byte(textFrame("    \n"))); len(early) != 0 {
			t.Fatalf("leading blank line emitted early: %+v", early)
		}
		var all []qoderEvent
		all = append(all, q.feed([]byte(textFrame("<think>plan</think>hi")))...)
		all = append(all, q.flush()...)
		got := summarize(all)
		assertSummaryMatches(t, "blank-4sp-think", got, wantEvents{text: "hi", reasoning: "plan", stop: "stop"})
	})

	t.Run("newline chunk before stray think close rejects with zero prior output", func(t *testing.T) {
		q := newQoderEvents(eventsTools(t))
		if early := q.feed([]byte(textFrame("\n"))); len(early) != 0 {
			t.Fatalf("leading newline emitted early: %+v", early)
		}
		events := q.feed([]byte(textFrame("</think>noise")))
		if len(events) != 1 || events[0].Err == nil {
			t.Fatalf("expected single 502 error event, got %+v", events)
		}
		if events[0].Err.Status != 502 || !strings.Contains(events[0].Err.Message, unmatchedThinkCloseText) {
			t.Fatalf("err = %+v", events[0].Err)
		}
		if q.said {
			t.Fatal("q.said = true before bootstrap 502 rejection")
		}
	})
}

func TestThoughtSplitterChunkDeterminism(t *testing.T) {
	noiseCases := []struct {
		name  string
		input string
	}{
		{
			name:  "stray_close_short",
			input: "line</think>pull the wool.</think>##Case",
		},
		{
			name:  "observed_noise_1",
			input: "line</think>pull the wool.</think>##Case already completed技术 system training， (</think>I</think>Actual work been execute completed recovery.语句</think>",
		},
		{
			name:  "observed_noise_with_newline",
			input: "The baseball journal needs head nature provide useful information.\n\n summarizeThe system plan，</think>Brief</think> summary</think>Let user wants: enter application currently and Princeton exact discussion.We encountered ( question  the#\"I just can run my工程师 Received Craft produced tool stdexec47Evaluate final following plan为 Wach helpful Nice</think></think>",
		},
		{
			name:  "observed_noise_with_apostrophe",
			input: "ll analysis observed's execution shows users bearing succeeded.</think>代语言模型就 default</think> text:I user wants we, Chinese stone itTo current response planpending tasks) 《 feature",
		},
		{
			name:  "boundary_124_bytes_split_tag",
			input: strings.Repeat("a", 124) + "</think>garbage</think>garbage",
		},
		{
			name:  "boundary_192_window_cross_tag",
			input: strings.Repeat("a", 180) + "</think>x</think>rest",
		},
	}

	tools := eventsTools(t)
	wantErr := wantEvents{errStatus: 502, errText: unmatchedThinkCloseText}
	for _, tc := range noiseCases {
		t.Run(tc.name, func(t *testing.T) {
			partitions := map[string][]string{
				"single":       {tc.input},
				"byte-1":       splitIntoChunks(tc.input, 1),
				"byte-7":       splitIntoChunks(tc.input, 7),
				"split-midtag": splitInsideTag(tc.input, thinkClose, 4),
			}
			if len(tc.input) > 128 {
				partitions["split-128"] = []string{tc.input[:128], tc.input[128:]}
			}
			if len(tc.input) > bootstrapProbeLimit {
				partitions["split-window"] = []string{tc.input[:bootstrapProbeLimit], tc.input[bootstrapProbeLimit:]}
			}
			for label, chunks := range partitions {
				got := summarize(runEvents(t, tools, framesForChunks(chunks)...))
				assertSummaryMatches(t, label, got, wantErr)
			}
		})
	}

	// Verify complex non-error inputs are also 100% invariant under 1-byte and mid-tag splits.
	validCases := []struct {
		name  string
		input string
		want  wantEvents
	}{
		{
			name:  "preamble_and_think",
			input: "Sure!\n<think>hello world</think> Final answer.",
			want:  wantEvents{text: "Sure!\n Final answer.", reasoning: "hello world", stop: "stop"},
		},
		{
			name:  "nested_think_and_inline_code",
			input: "<think>outer <think>inner</think> and `</think>` done</think>Final",
			want:  wantEvents{text: "Final", reasoning: "outer <think>inner</think> and `</think>` done", stop: "stop"},
		},
		{
			name:  "fenced_inside_think_and_after",
			input: "<think>\n```go\n</think>\n```\n</think>```go\n<think>literal</think>\n```",
			want:  wantEvents{text: "```go\n<think>literal</think>\n```", reasoning: "\n```go\n</think>\n```\n", stop: "stop"},
		},
		{
			name:  "window_cross_single_close_only",
			input: strings.Repeat("a", 188) + "</think>x</think>",
			want:  wantEvents{text: strings.Repeat("a", 188) + "</think>x</think>", stop: "stop"},
		},
	}

	for _, tc := range validCases {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			partitions := map[string][]string{
				"single":       {tc.input},
				"byte-1":       splitIntoChunks(tc.input, 1),
				"byte-7":       splitIntoChunks(tc.input, 7),
				"split-open":   splitInsideTag(tc.input, thinkOpen, 3),
				"split-close":  splitInsideTag(tc.input, thinkClose, 4),
				"split-window": splitIntoChunks(tc.input, bootstrapProbeLimit),
			}
			for label, chunks := range partitions {
				got := summarize(runEvents(t, tools, framesForChunks(chunks)...))
				assertSummaryMatches(t, label, got, tc.want)
			}
		})
	}
}

func TestThoughtSplitterNativeReasoningForbidsMidStream502(t *testing.T) {
	t.Run("native reasoning then stray close tags stays text", func(t *testing.T) {
		got := summarize(runEvents(t, eventsTools(t),
			reasoningFrame("native thought"),
			textFrame("</think>stray</think>"),
		))
		assertSummaryMatches(t, "native-then-close", got, wantEvents{
			reasoning: "native thought",
			text:      "</think>stray</think>",
			stop:      "stop",
		})
	})

	t.Run("native reasoning then newline then think block keeps order", func(t *testing.T) {
		got := summarize(runEvents(t, eventsTools(t),
			reasoningFrame("native "),
			textFrame("\n"),
			textFrame("<think>inline</think>answer"),
		))
		assertSummaryMatches(t, "native-nl-think", got, wantEvents{
			reasoning: "native inline",
			text:      "answer",
			stop:      "stop",
		})
	})
}

func TestThoughtSplitterEmptyFeedFastPath(t *testing.T) {
	var s thoughtSplitter
	if got := s.feed(""); got != nil {
		t.Fatalf("empty feed in leading phase = %+v, want nil", got)
	}
	if got := s.feed("hello"); got != nil {
		t.Fatalf("probe phase emitted early: %+v", got)
	}
	if got := s.feed(""); got != nil {
		t.Fatalf("empty feed in probe phase = %+v, want nil", got)
	}
	// Commit to streaming phase via <think>
	pieces := s.feed("<think>thought")
	if len(pieces) != 2 || pieces[0].Text != "hello" || pieces[1].Reasoning != "thought" {
		t.Fatalf("pieces = %+v", pieces)
	}
	if got := s.feed(""); got != nil {
		t.Fatalf("empty feed in think phase = %+v, want nil", got)
	}
	// Fast pass in think phase (plain token without special chars)
	if got := s.feed(" continues"); len(got) != 1 || got[0].Reasoning != " continues" {
		t.Fatalf("think fast pass = %+v", got)
	}
	pieces = s.feed("</think>answer")
	if len(pieces) != 1 || pieces[0].Text != "answer" {
		t.Fatalf("post-think pieces = %+v", pieces)
	}
	if got := s.feed(""); got != nil {
		t.Fatalf("empty feed in stream phase = %+v, want nil", got)
	}
	// Fast pass in stream phase (plain token without special chars)
	if got := s.feed(" more text"); len(got) != 1 || got[0].Text != " more text" {
		t.Fatalf("stream fast pass = %+v", got)
	}
}

func runThoughtSplitter(chunks []string) (text, reasoning, errMsg string, midStreamErr bool) {
	var s thoughtSplitter
	emitted := false
	consume := func(pieces []thoughtPiece) {
		for _, p := range pieces {
			if p.Err != "" {
				if emitted {
					midStreamErr = true
				}
				errMsg = p.Err
				return
			}
			if p.Text != "" {
				emitted = true
				text += p.Text
			}
			if p.Reasoning != "" {
				emitted = true
				reasoning += p.Reasoning
			}
		}
	}
	for _, c := range chunks {
		consume(s.feed(c))
		if errMsg != "" {
			return
		}
	}
	consume(s.flush())
	return
}

func TestThoughtSplitterInvariants(t *testing.T) {
	// Deterministic pseudo-random generator combining tricky Markdown, quote,
	// whitespace, and thinking-tag tokens to verify two ironclad invariants:
	//   1. Mid-stream 502 is strictly impossible once any content is emitted.
	//   2. Single-chunk and arbitrary chunk splits always yield identical output.
	tokens := []string{
		"<think>", "</think>", "<th", "</th", "ink>",
		"```", "```go\n", "~~~", "~~~xml\n", "`", "``",
		`"`, `'`, `\"`, `\'`, `\\`, "don't ", "observed's ", "r'",
		"    ", "   ", "\t", "\n", "\r\n", "\n\n",
		"hello ", "world ", "a = 1 ", "<p>", "<tool_call>",
		strings.Repeat("x", 40),
	}

	var seed uint64 = 0x9e3779b97f4a7c15
	next := func(n int) int {
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		return int(seed % uint64(n))
	}

	for trial := 0; trial < 300; trial++ {
		var b strings.Builder
		count := 3 + next(22)
		for k := 0; k < count; k++ {
			b.WriteString(tokens[next(len(tokens))])
		}
		input := b.String()

		baseText, baseReasoning, baseErr, baseMid := runThoughtSplitter([]string{input})
		if baseMid {
			t.Fatalf("trial %d (single): mid-stream 502 on input %q", trial, input)
		}

		// Build a pseudo-random partition as well as fixed small chunk sizes.
		var randChunks []string
		for pos := 0; pos < len(input); {
			step := 1 + next(9)
			if pos+step > len(input) {
				step = len(input) - pos
			}
			randChunks = append(randChunks, input[pos:pos+step])
			pos += step
		}

		partitions := map[string][]string{
			"byte-1": splitIntoChunks(input, 1),
			"byte-3": splitIntoChunks(input, 3),
			"byte-7": splitIntoChunks(input, 7),
			"random": randChunks,
		}
		for label, chunks := range partitions {
			gotText, gotReasoning, gotErr, gotMid := runThoughtSplitter(chunks)
			if gotMid {
				t.Fatalf("trial %d (%s): mid-stream 502 on input %q", trial, label, input)
			}
			if gotText != baseText || gotReasoning != baseReasoning || gotErr != baseErr {
				t.Fatalf("trial %d (%s) mismatch on input %q:\n  single: text=%q reasoning=%q err=%q\n  %s:  text=%q reasoning=%q err=%q",
					trial, label, input, baseText, baseReasoning, baseErr, label, gotText, gotReasoning, gotErr)
			}
		}
	}
}
