package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

// Qoder's own failure codes. Only 105 marks a lapsed sign-in; a 401 or 403
// carrying another code is something else (a queued request, a refused input).
const (
	queuedCode = "10605"
	// resourceLimitSubCode is Qoder's queue / resource-limit qualifier carried in
	// subCode when a request is queued or throttled under a 403 frame.
	resourceLimitSubCode = "RESOURCE_LIMIT"

	// allowanceCode is QoDuck's daily free allowance running out: Qoder offers to
	// continue at normal model prices using credits, which the plugin cannot
	// accept for the account holder. The refusal arrives as a 403, so it has to be
	// read before the status is taken for a lapsed sign-in.
	allowanceCode = "145"
	// paidConfirmSubCode names that same refusal when Qoder spells it in subCode.
	paidConfirmSubCode = "MODEL_PAID_CONFIRM_REQUIRED"

	// maxFailureUnwrapDepth bounds how many nested JSON envelopes or stringified
	// JSON messages classifyUpstream peels back.
	maxFailureUnwrapDepth = 5
)

var quotaCodes = map[string]bool{"110": true, "112": true, "113": true, "114": true, "115": true, "116": true, "117": true, "118": true, "119": true, "122": true}
var requestCodes = map[string]bool{"406": true, "416": true, "430": true, "80411": true, "80412": true, "100400": true, "100401": true, "100403": true}

// qoderFailure is a normalized upstream refusal.
type qoderFailure struct {
	Status     int
	Message    string
	Code       string
	RetryAfter int
	Lapsed     bool
	Queue      bool
	Nameless   bool
	// CredentialScoped marks a refusal that spends the account's credit pools,
	// which every model of the credential draws from, rather than a limit on the
	// requested model alone.
	CredentialScoped bool
}

func decisionError(f *qoderFailure) error {
	if f == nil {
		return nil
	}
	status := f.Status
	if status == 0 {
		status = 502
	}
	err := pluginabi.NewError(failureCode(f), f.Message, status)
	err.RetryAfterSeconds = f.RetryAfter
	err.CredentialScoped = f.CredentialScoped
	return err
}

func failureCode(f *qoderFailure) string {
	switch {
	case f.Lapsed:
		return "reauth_required"
	case f.Queue:
		return "upstream_busy"
	case f.Status == 429:
		return "quota_exhausted"
	case f.Status >= 400 && f.Status < 500:
		return "invalid_request"
	case f.Status >= 500:
		return "upstream_error"
	default:
		return "upstream_error"
	}
}

// queuePayload carries Qoder's queue state, whether nested under "queue" or
// flattened inside a stringified inner message.
type queuePayload struct {
	IsQueued          *bool    `json:"isQueued"`
	ServiceAvailable  *bool    `json:"serviceAvailable"`
	RetryAfterSeconds *float64 `json:"retryAfterSeconds"`
	WaitTime          *float64 `json:"waitTime"`
	QueueCount        *float64 `json:"queueCount"`
	QueueType         string   `json:"queueType"`
	ModelKey          string   `json:"modelKey"`
}

func (q *queuePayload) hasSignal() bool {
	if q == nil {
		return false
	}
	return q.IsQueued != nil || q.ServiceAvailable != nil ||
		q.RetryAfterSeconds != nil || q.WaitTime != nil ||
		q.QueueCount != nil || q.QueueType != "" || q.ModelKey != ""
}

func (q *queuePayload) isQueuedOrUnavailable() bool {
	if q == nil {
		return false
	}
	return (q.IsQueued != nil && *q.IsQueued) || (q.ServiceAvailable != nil && !*q.ServiceAvailable)
}

func (q *queuePayload) retrySeconds() int {
	if q == nil {
		return 0
	}
	if q.RetryAfterSeconds != nil && *q.RetryAfterSeconds > 0 {
		return int(*q.RetryAfterSeconds)
	}
	if q.WaitTime != nil && *q.WaitTime > 0 {
		return int(*q.WaitTime)
	}
	return 0
}

func mergeQueue(dst, src *queuePayload) *queuePayload {
	if src == nil || !src.hasSignal() {
		return dst
	}
	out := &queuePayload{}
	if dst != nil {
		*out = *dst
	}
	if src.IsQueued != nil {
		v := *src.IsQueued
		out.IsQueued = &v
	}
	if src.ServiceAvailable != nil {
		v := *src.ServiceAvailable
		out.ServiceAvailable = &v
	}
	if src.RetryAfterSeconds != nil {
		v := *src.RetryAfterSeconds
		out.RetryAfterSeconds = &v
	}
	if src.WaitTime != nil {
		v := *src.WaitTime
		out.WaitTime = &v
	}
	if src.QueueCount != nil {
		v := *src.QueueCount
		out.QueueCount = &v
	}
	if qt := strings.TrimSpace(src.QueueType); qt != "" {
		out.QueueType = qt
	}
	if mk := strings.TrimSpace(src.ModelKey); mk != "" {
		out.ModelKey = mk
	}
	return out
}

// classification bodies: Qoder's code says what a failure is.
type failureBody struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
	// SubCode qualifies Code: 145's paid-confirmation offer and 10605's
	// RESOURCE_LIMIT queue notice are spelled here.
	SubCode string          `json:"subCode"`
	Details json.RawMessage `json:"details"`
	Error   json.RawMessage `json:"error"`
	Queue   *queuePayload   `json:"queue"`
	// Envelope fields when an upstream HTTP response or SSE frame is passed whole.
	StatusCodeValue *int                `json:"statusCodeValue"`
	Headers         map[string][]string `json:"headers"`
	Body            string              `json:"body"`
	// Inline queue fields when Qoder serializes the queue state directly inside
	// a nested message JSON string.
	IsQueued          *bool    `json:"isQueued"`
	ServiceAvailable  *bool    `json:"serviceAvailable"`
	RetryAfterSeconds *float64 `json:"retryAfterSeconds"`
	WaitTime          *float64 `json:"waitTime"`
	QueueCount        *float64 `json:"queueCount"`
	QueueType         string   `json:"queueType"`
	ModelKey          string   `json:"modelKey"`
}

func normalizeHeaders(raw map[string][]string) http.Header {
	if len(raw) == 0 {
		return nil
	}
	h := make(http.Header, len(raw))
	for k, vals := range raw {
		for _, v := range vals {
			h.Add(k, v)
		}
	}
	return h
}

func mergeHeaders(base http.Header, extra map[string][]string) http.Header {
	if len(extra) == 0 {
		return base
	}
	merged := make(http.Header, len(base)+len(extra))
	for k, vals := range base {
		merged[http.CanonicalHeaderKey(k)] = append([]string(nil), vals...)
	}
	for k, vals := range extra {
		ck := http.CanonicalHeaderKey(k)
		if len(merged[ck]) == 0 {
			merged[ck] = append([]string(nil), vals...)
		}
	}
	return merged
}

type parsedFailure struct {
	code    string
	subCode string
	message string
	queue   *queuePayload
	headers http.Header
}

// parseFailure peels back nested JSON envelopes and stringified JSON message
// fields (up to maxFailureUnwrapDepth layers) and merges the innermost code,
// subCode, queue state, message and headers.
func parseFailure(headers http.Header, body []byte) parsedFailure {
	out := parsedFailure{
		message: strings.TrimSpace(string(body)),
		headers: headers,
	}
	current := bytes.TrimSpace(body)
	for depth := 0; depth < maxFailureUnwrapDepth; depth++ {
		if len(current) == 0 || current[0] != '{' {
			break
		}
		var layer failureBody
		if json.Unmarshal(current, &layer) != nil {
			break
		}
		out.headers = mergeHeaders(out.headers, layer.Headers)
		if c := rawCode(layer.Code); c != "" && (c != "0" || out.code == "") {
			out.code = c
		}
		if sc := strings.TrimSpace(layer.SubCode); sc != "" {
			out.subCode = sc
		}
		out.queue = mergeQueue(out.queue, layer.Queue)
		inline := &queuePayload{
			IsQueued:          layer.IsQueued,
			ServiceAvailable:  layer.ServiceAvailable,
			RetryAfterSeconds: layer.RetryAfterSeconds,
			WaitTime:          layer.WaitTime,
			QueueCount:        layer.QueueCount,
			QueueType:         strings.TrimSpace(layer.QueueType),
			ModelKey:          strings.TrimSpace(layer.ModelKey),
		}
		if inline.hasSignal() {
			out.queue = mergeQueue(out.queue, inline)
		}
		if b := strings.TrimSpace(layer.Body); b != "" {
			out.message = b
			if strings.HasPrefix(b, "{") {
				current = []byte(b)
				continue
			}
			break
		}
		if m := strings.TrimSpace(layer.Message); m != "" {
			if strings.HasPrefix(m, "{") && json.Valid([]byte(m)) {
				out.message = m
				current = []byte(m)
				continue
			}
			out.message = m
			if len(layer.Details) > 0 {
				var details struct {
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				if json.Unmarshal(layer.Details, &details) == nil && details.Error.Message != "" {
					out.message += ": " + details.Error.Message
				}
			}
			break
		}
		if errObj := bytes.TrimSpace(layer.Error); len(errObj) > 0 && errObj[0] == '{' {
			current = errObj
			continue
		}
		break
	}
	return out
}

func rawCode(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

// classifyUpstream maps an HTTP failure or an error frame to a normalized
// failure with the status the client should see.
func classifyUpstream(status int, headers http.Header, body []byte) *qoderFailure {
	if status < 400 || status > 599 {
		status = 502
	}
	parsed := parseFailure(headers, body)
	message := parsed.message
	code := parsed.code
	subCode := parsed.subCode
	if message == "" {
		message = http.StatusText(status)
	}
	hint := retryAfterHint(parsed.headers)
	if parsed.queue.isQueuedOrUnavailable() || code == queuedCode || strings.EqualFold(subCode, resourceLimitSubCode) {
		wait := parsed.queue.retrySeconds()
		if wait <= 0 {
			wait = hint
		}
		hasExplicitWait := wait > 0
		if wait <= 0 {
			wait = 30
		}
		outCode := code
		if outCode == "" || outCode == "401" || outCode == "403" || outCode == "429" || outCode == "503" {
			outCode = queuedCode
		}
		if !parsed.queue.isQueuedOrUnavailable() && !hasExplicitWait {
			return &qoderFailure{Status: 503, Code: outCode, Message: "Qoder queued the request; try again shortly", RetryAfter: wait, Queue: true}
		}
		what := "queued the request"
		if parsed.queue != nil && parsed.queue.ServiceAvailable != nil && !*parsed.queue.ServiceAvailable && (parsed.queue.IsQueued == nil || !*parsed.queue.IsQueued) {
			what = "is busy"
		}
		model := ""
		if parsed.queue != nil && parsed.queue.ModelKey != "" {
			model = " for " + parsed.queue.ModelKey
		}
		return &qoderFailure{Status: 503, Code: outCode, Message: fmt.Sprintf("Qoder %s%s; try again in %ds", what, model, wait), RetryAfter: wait, Queue: true}
	}
	// QoDuck's free allowance is per model and per day, and Qoder answers its end
	// with a 403 that asks the account to confirm paid usage. It stays
	// model-scoped and is never a lapsed sign-in: the other models of the same
	// credential are untouched. Qoder's own sentence already says what to do, so
	// it is passed through rather than wrapped in another prefix.
	if code == allowanceCode || subCode == paidConfirmSubCode {
		if strings.HasPrefix(message, "{") || message == http.StatusText(status) {
			message = "Qoder's daily free allowance for this model is used up; confirm paid usage in Qoder or choose another model"
		}
		return &qoderFailure{Status: 429, Code: code, Message: message}
	}
	// Qoder's quota codes spend the account's plan, add-on and organisation
	// credit pools, so the refusal applies to every model of the credential.
	if quotaCodes[code] {
		return &qoderFailure{Status: 429, Code: code, Message: "Qoder usage limit reached: " + message, RetryAfter: hint, CredentialScoped: true}
	}
	if requestCodes[code] {
		return &qoderFailure{Status: 400, Code: code, Message: fmt.Sprintf("Qoder refused the request (%s): %s", code, message)}
	}
	if strings.Contains(strings.ToLower(message), "error in upstream response") {
		return &qoderFailure{Status: 502, Code: code, Message: message}
	}
	switch {
	case code == "105":
		return &qoderFailure{Status: 401, Code: code, Message: "Qoder sign-in has expired; sign in again", Lapsed: true}
	case status == 401 || status == 403:
		return &qoderFailure{Status: 401, Code: code, Message: "Qoder sign-in has expired; sign in again", Lapsed: true}
	case status == 429 || strings.Contains(strings.ToLower(message), "quota"):
		// A 429 without a quota code is a rate limit on this request and stays
		// model-scoped; wording that names the quota is the account's pools.
		covered := strings.Contains(strings.ToLower(message), "quota")
		return &qoderFailure{Status: 429, Code: code, Message: "Qoder usage limit reached: " + message, RetryAfter: hint, CredentialScoped: covered}
	}
	return &qoderFailure{Status: status, Code: code, Message: message}
}

// retryAfterHint is how long Qoder says a limit still runs, in whole seconds, or
// 0 when it says nothing. A 429 that states its window in Retry-After is the only
// deadline a quota refusal carries; CPA reads the number as the cooldown it
// applies, so without it the account is retried long before the window is over.
func retryAfterHint(headers http.Header) int {
	value := ""
	if headers != nil {
		value = strings.TrimSpace(headers.Get("Retry-After"))
		if value == "" {
			for k, vals := range headers {
				if strings.EqualFold(k, "Retry-After") && len(vals) > 0 {
					value = strings.TrimSpace(vals[0])
					break
				}
			}
		}
	}
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds > 0 {
			return seconds
		}
		return 0
	}
	at, err := http.ParseTime(value)
	if err != nil {
		return 0
	}
	wait := time.Until(at)
	if wait <= 0 {
		return 0
	}
	if seconds := int(wait / time.Second); seconds > 0 {
		return seconds
	}
	return 1
}

// qoderToolCall is a tool call the answer asked for. Its name and id are known
// on the first event; later ones carry argument text for the same index.
type qoderToolCall struct {
	Index int
	ID    string
	Name  string
	Args  string
}

type qoderToolArgs struct {
	Index int
	Text  string
}

type openAIUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	CachedTokens     int `json:"-"`
	ReasoningTokens  int `json:"-"`
}

// qoderEvent is one normalized piece of Qoder's reply.
type qoderEvent struct {
	Text      string
	Reasoning string
	Tool      *qoderToolCall
	Args      *qoderToolArgs
	Stop      string
	Usage     *openAIUsage
	Err       *qoderFailure
}

// sseDecoder turns arbitrary stream chunks into complete `data:` payload lines.
type sseDecoder struct {
	pending []byte
}

func (d *sseDecoder) feed(chunk []byte) []string {
	d.pending = append(d.pending, chunk...)
	var out []string
	for {
		i := bytes.IndexByte(d.pending, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimSpace(string(d.pending[:i]))
		d.pending = d.pending[i+1:]
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func (d *sseDecoder) flush() []string {
	line := strings.TrimSpace(string(d.pending))
	d.pending = nil
	if line == "" {
		return nil
	}
	return []string{line}
}

// qoderEvents reads Qoder's SSE frames and yields normalized events.
type qoderEvents struct {
	dec     sseDecoder
	split   *splitter
	thought thoughtSplitter
	native  map[int]*nativeCall
	index   int
	finish  string
	usage   *openAIUsage
	sawTool bool
	// said is whether any of the answer went out: text, reasoning or a call,
	// which a client may already show.
	said bool
	// done is Qoder's [DONE]: nothing more is read, but the answer still ends.
	done bool
	// closed is an answer that already ended, in an error or its stop.
	closed bool
}

// nativeCall is one tool call Qoder streams the OpenAI way. Its index is the
// client-facing one, assigned when the model first names the call.
type nativeCall struct {
	ID    string
	Name  string
	Args  string
	Index int
	Named bool
}

func newQoderEvents(tools []chatTool) *qoderEvents {
	return &qoderEvents{split: newSplitter(tools), native: map[int]*nativeCall{}, index: -1}
}

func (q *qoderEvents) feed(chunk []byte) []qoderEvent {
	var out []qoderEvent
	for _, line := range q.dec.feed(chunk) {
		out = append(out, q.line(line)...)
	}
	return out
}

// toolEmitted reports whether the answer carried a tool call, which makes the
// stop reason tool_calls.
func (q *qoderEvents) toolEmitted() bool { return q.sawTool }

// flush ends the answer: the text still held, the calls in it, and the stop with
// the usage Qoder sent after its finish.
func (q *qoderEvents) flush() []qoderEvent {
	var out []qoderEvent
	for _, line := range q.dec.flush() {
		out = append(out, q.line(line)...)
	}
	if q.closed {
		return out
	}
	pieces, ok := q.flushContent()
	out = append(out, pieces...)
	if !ok {
		q.closed = true
		return out
	}
	// A native call the model began and never named is never given: a client
	// keeps an unnamed tool in its history and other providers refuse it. Its
	// arguments, held while it waited for the name, go nowhere, not into the
	// text either. With nothing said before it the reply is no answer: a 502
	// the executor may retry. After an answer began the call is dropped and the
	// answer ends as it would have without it, so the text, reasoning and named
	// calls already given are kept.
	nameless := 0
	for _, call := range q.native {
		if !call.Named {
			nameless++
		}
	}
	if nameless > 0 && !q.said {
		q.closed = true
		return append(out, qoderEvent{Err: &qoderFailure{Status: 502, Message: namelessCallText, Nameless: true}})
	}
	q.closed = true
	stop := "stop"
	if q.sawTool {
		stop = "tool_calls"
	} else if q.finish == "length" {
		stop = "length"
	}
	return append(out, qoderEvent{Stop: stop, Usage: q.usage})
}

// pieces turns the splitter's findings into events: a call takes the next
// client-facing index and an id of its own, text passes through, and a call
// that can't be read ends the turn as a 502.
func (q *qoderEvents) pieces(found []callPiece) ([]qoderEvent, bool) {
	var out []qoderEvent
	for _, f := range found {
		switch {
		case f.Call != nil:
			q.index++
			q.sawTool = true
			q.said = true
			out = append(out, qoderEvent{Tool: &qoderToolCall{Index: q.index, ID: randomCallID(), Name: f.Call.Name, Args: f.Call.Args}})
		case f.Error != "":
			return append(out, qoderEvent{Err: &qoderFailure{Status: 502, Message: f.Error}}), false
		case f.Text != "":
			q.said = true
			out = append(out, qoderEvent{Text: f.Text})
		}
	}
	return out, true
}

func (q *qoderEvents) content(text string) ([]qoderEvent, bool) {
	var out []qoderEvent
	for _, piece := range q.thought.feed(text) {
		if piece.Err != "" {
			return append(out, qoderEvent{Err: &qoderFailure{Status: 502, Message: piece.Err}}), false
		}
		if piece.Reasoning != "" {
			q.said = true
			out = append(out, qoderEvent{Reasoning: piece.Reasoning})
		}
		if piece.Text != "" {
			pieces, ok := q.pieces(q.split.feed(piece.Text))
			out = append(out, pieces...)
			if !ok {
				return out, false
			}
		}
	}
	return out, true
}

func (q *qoderEvents) flushContent() ([]qoderEvent, bool) {
	var out []qoderEvent
	for _, piece := range q.thought.flush() {
		if piece.Err != "" {
			return append(out, qoderEvent{Err: &qoderFailure{Status: 502, Message: piece.Err}}), false
		}
		if piece.Reasoning != "" {
			q.said = true
			out = append(out, qoderEvent{Reasoning: piece.Reasoning})
		}
		if piece.Text != "" {
			pieces, ok := q.pieces(q.split.feed(piece.Text))
			out = append(out, pieces...)
			if !ok {
				return out, false
			}
		}
	}
	pieces, ok := q.pieces(q.split.flush())
	out = append(out, pieces...)
	return out, ok
}

type sseFrame struct {
	StatusCodeValue *int                `json:"statusCodeValue"`
	Headers         map[string][]string `json:"headers"`
	Body            string              `json:"body"`
}

type streamDelta struct {
	Content          *string          `json:"content"`
	ReasoningContent string           `json:"reasoning_content"`
	ToolCalls        []streamToolCall `json:"tool_calls"`
}

type streamToolCall struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

type streamChunk struct {
	Choices []struct {
		Delta        streamDelta `json:"delta"`
		FinishReason *string     `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		TotalTokens         int `json:"total_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
	Error   *failureBody    `json:"error"`
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
}

func (q *qoderEvents) line(line string) []qoderEvent {
	if q.closed || q.done || !strings.HasPrefix(line, "data:") {
		return nil
	}
	payload := strings.TrimSpace(line[len("data:"):])
	if payload == "" {
		return nil
	}
	var frame sseFrame
	if json.Unmarshal([]byte(payload), &frame) != nil {
		return nil
	}
	inner := strings.TrimSpace(frame.Body)
	if frame.StatusCodeValue != nil && *frame.StatusCodeValue != 200 {
		body := inner
		if body == "" {
			body = payload
		}
		q.closed = true
		return []qoderEvent{{Err: classifyUpstream(*frame.StatusCodeValue, normalizeHeaders(frame.Headers), []byte(body))}}
	}
	if inner == "" {
		return nil
	}
	if inner == "[DONE]" {
		q.done = true
		return nil
	}
	var chunk streamChunk
	if json.Unmarshal([]byte(inner), &chunk) != nil {
		return nil
	}
	// A refusal said inside an OK frame (a Lingma 1.0 domain's "Model not
	// exist" or 105) is the turn's failure, not a chunk to read past into an
	// empty answer.
	if len(chunk.Choices) == 0 && (chunk.Error != nil || (len(chunk.Code) > 0 && chunk.Message != "")) {
		q.closed = true
		return []qoderEvent{{Err: classifyUpstream(502, nil, []byte(inner))}}
	}
	var out []qoderEvent
	delta := streamDelta{}
	if len(chunk.Choices) > 0 {
		delta = chunk.Choices[0].Delta
		if finish := chunk.Choices[0].FinishReason; finish != nil && *finish != "" {
			q.finish = *finish
		}
	}
	if delta.ReasoningContent != "" {
		q.said = true
		out = append(out, qoderEvent{Reasoning: delta.ReasoningContent})
	}
	if delta.Content != nil {
		pieces, ok := q.content(*delta.Content)
		out = append(out, pieces...)
		if !ok {
			q.closed = true
			return out
		}
	}
	for _, tc := range delta.ToolCalls {
		index := 0
		if tc.Index != nil {
			index = *tc.Index
		}
		name := strings.TrimSpace(tc.Function.Name)
		args := rawArguments(tc.Function.Arguments)
		if tc.ID == "" && name == "" && args == "" {
			continue
		}
		call := q.native[index]
		if call == nil {
			call = &nativeCall{}
			q.native[index] = call
		}
		if tc.ID != "" {
			call.ID = tc.ID
		}
		if !call.Named {
			// An id or arguments can arrive before the name. Never give an
			// unnamed tool: clients keep it and other providers refuse it.
			call.Args += args
			if name == "" {
				continue
			}
			pieces, ok := q.flushContent()
			out = append(out, pieces...)
			if !ok {
				q.closed = true
				return out
			}
			if call.ID == "" {
				call.ID = randomCallID()
			}
			q.index++
			call.Index, call.Name, call.Named = q.index, name, true
			q.sawTool, q.said = true, true
			out = append(out, qoderEvent{Tool: &qoderToolCall{Index: call.Index, ID: call.ID, Name: call.Name, Args: call.Args}})
			continue
		}
		if args != "" {
			call.Args += args
			out = append(out, qoderEvent{Args: &qoderToolArgs{Index: call.Index, Text: args}})
		}
	}
	if u := chunk.Usage; u != nil {
		usage := &openAIUsage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, TotalTokens: u.TotalTokens}
		if usage.TotalTokens == 0 {
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		}
		if u.PromptTokensDetails != nil {
			usage.CachedTokens = u.PromptTokensDetails.CachedTokens
		}
		if u.CompletionTokensDetails != nil {
			usage.ReasoningTokens = u.CompletionTokensDetails.ReasoningTokens
		}
		q.usage = usage
	}
	return out
}

func rawArguments(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return strings.TrimSpace(string(raw))
}

// randomChatID is the id an OpenAI answer carries.
func randomChatID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "chatcmpl-000000000000000000000000"
	}
	return "chatcmpl-" + hex.EncodeToString(b)
}
