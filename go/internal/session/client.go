// Package session provides the reusable AI conversation engine used by
// the LaTeX pipelines: an OpenAI-compatible client, a multi-turn
// session with a pluggable tool registry, a configurable context
// window and AI-driven auto-compaction when the window fills up.
package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"mineru-tools/internal/chatstream"
	"mineru-tools/internal/config"
	"mineru-tools/internal/logger"
)

// Client is a thin HTTP wrapper around an OpenAI-compatible chat
// completions endpoint. It is stateless and safe to share across
// goroutines; retry/backoff lives in CallWithRetry.
type Client struct {
	http       *http.Client // non-streaming: connect + read total timeout
	streamHTTP *http.Client // streaming: no total timeout, idle watchdog instead
	baseURL    string
	apiKey     string
	model      string
	// price 是该条目当时配置的费率：会话开始时冻进转录（t=meta
	// kind=price），费用统计按转录里冻的价算、不依赖跑报表时的
	// 配置（用户会多次改配置，T101 第二版）。
	price       config.PriceConfig
	api         string // wire protocol: "openai" (default) or "anthropic"
	requestBody map[string]interface{}
	log         *logger.Logger // optional; logs retry/backoff waits and stream progress when set

	// Vendor top-level request fields (sent beside model/messages, NOT
	// inside request_body.extra_body).
	thinking        map[string]any
	reasoningEffort string
	toolStream      bool // GLM: stream tool-call arguments alongside content

	// Streaming policy resolved from ModelConfig (default: on).
	stream     bool
	streamIdle time.Duration

	// Fallbacks applied when a call does not set them itself.
	maxTokens   int
	temperature float64

	// Request/retry controls resolved from ModelConfig (with defaults).
	maxAPIRetries int
	rateLimitCap  int
}

// SetLogger attaches a logger so retry/backoff waits become visible in
// the log file (the console stays untouched).
func (c *Client) SetLogger(l *logger.Logger) {
	c.log = l
}

// NewClient builds a Client from a resolved ModelConfig.
func NewClient(cfg config.ModelConfig) *Client {
	read := 400 * time.Second
	if cfg.APITimeout > 0 {
		read = time.Duration(cfg.APITimeout) * time.Second
	}
	connect := 60 * time.Second
	if cfg.APIConnectTimeout > 0 {
		connect = time.Duration(cfg.APIConnectTimeout) * time.Second
	}
	streamIdle := read
	if cfg.APIStreamIdleTimeout > 0 {
		streamIdle = time.Duration(cfg.APIStreamIdleTimeout) * time.Second
	}
	maxRetries := cfg.APIMaxRetries
	if maxRetries <= 0 {
		maxRetries = 3
	}
	rateLimit := cfg.RateLimitRetries
	if rateLimit <= 0 {
		// 429 限流重试上限（退避封顶 60s）。账户级错误（余额/配额）不走
		// 这条路——它们已经直接判定为 [SESSION_INSUFFICIENT_BALANCE] 立即
		// 返回，所以这里只是"真限流"的自恢复次数，20 次足够（用户指定）。
		rateLimit = 20
	}
	// The streaming client must NOT carry a total timeout: a healthy
	// long thinking/output stream would be killed by it. The connect /
	// first-byte wait stays bounded, and chatstream aborts on silence.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second}).DialContext
	tr.ResponseHeaderTimeout = connect
	return &Client{
		http:            &http.Client{Timeout: connect + read},
		streamHTTP:      &http.Client{Transport: tr},
		baseURL:         strings.TrimRight(cfg.BaseURL, "/"),
		apiKey:          cfg.APIKey,
		price:           cfg.Price,
		model:           cfg.Model,
		api:             strings.ToLower(strings.TrimSpace(cfg.API)),
		requestBody:     cfg.RequestBody,
		thinking:        cfg.Thinking,
		reasoningEffort: cfg.ReasoningEffort,
		toolStream:      cfg.ToolStream != nil && *cfg.ToolStream,
		stream:          cfg.Streaming(),
		streamIdle:      streamIdle,
		maxTokens:       cfg.MaxTokens,
		temperature:     cfg.Temperature,
		maxAPIRetries:   maxRetries,
		rateLimitCap:    rateLimit,
	}
}

// Model returns the configured model name.
func (c *Client) Model() string { return c.model }

// Price 返回创建该客户端的条目当时配置的费率。
func (c *Client) Price() config.PriceConfig { return c.price }

// Streaming reports whether this client uses SSE streaming.
func (c *Client) Streaming() bool { return c.stream }

// StreamIdleTimeout returns the silence budget used while streaming.
func (c *Client) StreamIdleTimeout() time.Duration { return c.streamIdle }

// RequestSummary renders the effective request parameters for debug
// logs: model, streaming, budget and the vendor thinking controls.
func (c *Client) RequestSummary(req *ChatRequest) string {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = c.maxTokens
	}
	temp := req.Temperature
	if temp <= 0 {
		temp = c.temperature
	}
	think := "default"
	if c.thinking != nil {
		if v, ok := c.thinking["type"]; ok {
			think = fmt.Sprint(v)
		} else {
			think = fmt.Sprint(c.thinking)
		}
	}
	effort := c.reasoningEffort
	if effort == "" {
		effort = "-"
	}
	clearThinking := "-"
	if c.thinking != nil {
		if v, ok := c.thinking["clear_thinking"]; ok {
			clearThinking = fmt.Sprint(v)
		}
	}
	return fmt.Sprintf("model=%s stream=%v tool_stream=%v max_tokens=%d temperature=%.2f thinking=%s clear_thinking=%s reasoning_effort=%s",
		c.model, c.stream, c.toolStream, maxTokens, temp, think, clearThinking, effort)
}

// ChatRequest mirrors the OpenAI chat completions schema.
type ChatRequest struct {
	Model          string           `json:"model"`
	Messages       []ChatMessage    `json:"messages"`
	Tools          []map[string]any `json:"tools,omitempty"`
	ToolChoice     any              `json:"tool_choice,omitempty"`
	MaxTokens      int              `json:"max_tokens"`
	Temperature    float64          `json:"temperature"`
	Stream         bool             `json:"stream"`
	StreamOptions  map[string]any   `json:"stream_options,omitempty"`
	ResponseFormat map[string]any   `json:"response_format,omitempty"`
	// User is a stable per-session identifier (the OpenAI `user` field).
	// Gateways use it for routing/affinity: new-api can hash on it so one
	// conversation always reaches the SAME upstream channel, which is what
	// keeps the vendor's prefix cache (per upstream key) warm across turns.
	User string `json:"user,omitempty"`
	// StreamHook (P7) receives throttled progressive snapshots of the
	// streaming message ("content" / "reasoning" + accumulated text, tail
	// capped). Per-request field: concurrent sessions sharing one client
	// must not overwrite each other's hook.
	StreamHook func(phase, text string) `json:"-"`
}

// ChatMessage is one message in a conversation. Content is either a
// string or a []map multimodal part list.
type ChatMessage struct {
	Role       string     `json:"role"`
	Content    any        `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// ReasoningContent 思维链（assistant 消息）：逐字节存回历史并随
	// 请求重发——GLM 保留式思考（clear_thinking:false）要求完整回传，
	// 同时保证请求前缀逐字节一致以提高 prompt cache 命中。
	ReasoningContent string `json:"reasoning_content,omitempty"`
	// ImageTokens is the LOCAL token estimate of every image part of this
	// message, in the order the images appear (see ImageTokens). It exists so
	// the context estimate counts pictures by their dimensions instead of one
	// flat constant; json:"-" keeps it off the wire, where the vendor counts
	// the pixels itself and reports the total in prompt_tokens.
	ImageTokens []int `json:"-"`
	// roundBudget marks the replaceable round-budget reminder message
	// (session.Run's remind slot). The index alone is not enough: compact()
	// rebuilds s.messages and can leave the remembered index pointing at a
	// different message, so remind() must revalidate the marker before an
	// in-place replace — otherwise a kept tail message or the compaction note
	// is silently overwritten with the budget text (compare-figure 0.3.1
	// regression, reminder_regression_test.go). Unexported: it never reaches
	// the wire, the transcript, or a resumed session.
	roundBudget bool
}

// ToolCall mirrors the assistant-side tool_calls entry.
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// ChatResponse is the subset of the response we use, plus diagnostics
// filled in by the client (never decoded from the wire).
type ChatResponse struct {
	Choices []ChatResponseChoice `json:"choices"`
	Usage   *Usage               `json:"usage,omitempty"`

	// Elapsed is the wall-clock duration of the call.
	Elapsed time.Duration `json:"-"`
	// TTFT is the time from sending the request to the FIRST streamed delta
	// (thinking counts: the first visible output of a reasoning model). For a
	// non-streamed reply the whole body arrives at once, so TTFT equals Elapsed
	// — callers averaging latencies must look at Streamed before mixing them.
	TTFT time.Duration `json:"-"`
	// Streamed reports whether the reply arrived as an SSE stream.
	Streamed bool `json:"-"`
	// ReasoningChars counts reasoning/thinking deltas (streaming only).
	ReasoningChars int `json:"-"`
	// FinishReason is the provider finish_reason (streaming only).
	FinishReason string `json:"-"`
}

// Usage is the provider token accounting.
type Usage struct {
	PromptTokens            int `json:"prompt_tokens"`
	CompletionTokens        int `json:"completion_tokens"`
	TotalTokens             int `json:"total_tokens"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details,omitempty"`
	// PromptTokensDetails carries the provider's prefix-cache accounting
	// (Zhipu/GLM report cached_tokens here); it makes cache hits visible
	// in the debug log, which is the only way to see why a request missed.
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
}

// CachedTokens reports the provider-side prefix cache hit size (0 when the
// provider does not report it).
func (u *Usage) CachedTokens() int {
	if u == nil || u.PromptTokensDetails == nil {
		return 0
	}
	return u.PromptTokensDetails.CachedTokens
}

// String renders the usage compactly for debug logs.
func (u *Usage) String() string {
	if u == nil {
		return "usage=-"
	}
	reasoning := 0
	if u.CompletionTokensDetails != nil {
		reasoning = u.CompletionTokensDetails.ReasoningTokens
	}
	line := fmt.Sprintf("prompt=%d completion=%d total=%d reasoning=%d",
		u.PromptTokens, u.CompletionTokens, u.TotalTokens, reasoning)
	if c := u.CachedTokens(); c > 0 {
		line += fmt.Sprintf(" cached=%d(%.0f%%)", c, float64(c)*100/float64(max(u.PromptTokens, 1)))
	}
	return line
}

// ChatResponseChoice is one entry of choices.
type ChatResponseChoice struct {
	Message ChatMessage `json:"message"`
	// FinishReason 是单条的结束原因（"stop"/"length"/…）。非流式响应里它也
	// 在这一层，decode 会提到 ChatResponse.FinishReason 供调用方统一判断。
	FinishReason string `json:"finish_reason,omitempty"`
}

// ChatCompletion POSTs the request. Non-2xx responses are returned as
// errors so the retry loop can react to 429/5xx uniformly.
//
// The client owns the transport policy: it forces req.Stream to the
// configured mode, fills in the per-model max_tokens/temperature
// fallbacks, and merges the vendor top-level fields (thinking,
// reasoning_effort) after request_body so explicit config wins.
func (c *Client) ChatCompletion(req *ChatRequest) (*ChatResponse, error) {
	payload := *req
	payload.Stream = c.stream
	if payload.MaxTokens <= 0 {
		payload.MaxTokens = c.maxTokens
	}
	if payload.Temperature <= 0 {
		payload.Temperature = c.temperature
	}

	// P4：Anthropic Messages API 适配（/v1/messages）。T270 起流式与非流式
	// 都走：流式按 Anthropic 的 message_start/content_block_delta/… 事件把一条
	// 流拼回同一条 ChatMessage（思考阶段不再整段静默，P7 实时快照同样可用）；
	// 网关不认流式时退回一次 JSON 应答。
	if c.Anthropic() {
		raw, err := c.buildAnthropicBody(&payload)
		if err != nil {
			return nil, err
		}
		c.logCacheProbe(&payload, raw)
		fallback := func(cause error) (*ChatResponse, error) {
			c.logf("  [stream] anthropic 流式请求失败，改用非流式重试一次:", truncate(cause.Error(), 200))
			payload.Stream = false
			raw2, berr := c.buildAnthropicBody(&payload)
			if berr != nil {
				return nil, cause
			}
			resp2, err2 := c.postAnthropic(raw2)
			if err2 != nil {
				return nil, cause
			}
			return c.decodeAnthropicResponse(resp2, time.Now())
		}
		start := time.Now()
		resp, err := c.postAnthropic(raw)
		if err != nil {
			if payload.Stream && shouldFallbackToNonStream(err) {
				return fallback(err)
			}
			return nil, err
		}
		if payload.Stream && resp.StatusCode >= 400 && resp.StatusCode < 500 {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			httpErr := fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
			if shouldFallbackToNonStream(httpErr) {
				return fallback(httpErr)
			}
			return nil, httpErr
		}
		// 网关忽略了 stream:true、直接回一份 JSON：仍按非流式解析。
		if payload.Stream && resp.StatusCode >= 200 && resp.StatusCode < 300 &&
			!strings.Contains(resp.Header.Get("Content-Type"), "event-stream") {
			return c.decodeAnthropicResponse(resp, start)
		}
		if payload.Stream && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return c.readAnthropicStream(resp, start, req.StreamHook)
		}
		return c.decodeAnthropicResponse(resp, start)
	}

	// P4：OpenAI Responses API 适配（/v1/responses，gpt-5/o 系新协议）。
	// store:false + 全量 input 回传（无状态回放）。流式与 anthropic 不同：
	// 它按 response.* 事件增量推进，最终仍以 response.completed 收账。
	if c.api == "responses" {
		raw, err := c.buildResponsesBody(&payload)
		if err != nil {
			return nil, err
		}
		c.logCacheProbe(&payload, raw)
		fallback := func(cause error) (*ChatResponse, error) {
			c.logf("  [stream] responses 流式请求失败，改用非流式重试一次:", truncate(cause.Error(), 200))
			payload.Stream = false
			raw2, berr := c.buildResponsesBody(&payload)
			if berr != nil {
				return nil, cause
			}
			resp2, err2 := c.postResponses(raw2, false)
			if err2 != nil {
				return nil, cause
			}
			return c.decodeResponses(resp2, false, time.Now(), nil)
		}
		start := time.Now()
		resp, err := c.postResponses(raw, payload.Stream)
		if err != nil {
			if payload.Stream && shouldFallbackToNonStream(err) {
				return fallback(err)
			}
			return nil, err
		}
		if payload.Stream && resp.StatusCode >= 400 && resp.StatusCode < 500 {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			httpErr := fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
			if shouldFallbackToNonStream(httpErr) {
				return fallback(httpErr)
			}
			return nil, httpErr
		}
		return c.decodeResponses(resp, payload.Stream, start, req.StreamHook)
	}

	raw, err := c.buildBody(&payload)
	if err != nil {
		return nil, err
	}
	c.logCacheProbe(&payload, raw)
	fallback := func(cause error) (*ChatResponse, error) {
		// Gateway without SSE (or without streamed tool calls): retry
		// once as a single JSON response instead of burning the whole
		// retry budget on the same unsupported request.
		c.logf("  [stream] 流式请求失败，改用非流式重试一次:", truncate(cause.Error(), 200))
		payload.Stream = false
		raw2, berr := c.buildBody(&payload)
		if berr != nil {
			return nil, cause
		}
		resp2, err2 := c.post(raw2, false)
		if err2 != nil {
			return nil, cause
		}
		return c.decode(resp2, false, time.Now(), nil)
	}

	start := time.Now()
	resp, err := c.post(raw, payload.Stream)
	if err != nil {
		if payload.Stream && shouldFallbackToNonStream(err) {
			return fallback(err)
		}
		return nil, err
	}
	if payload.Stream && resp.StatusCode >= 400 && resp.StatusCode < 500 {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		httpErr := fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		if shouldFallbackToNonStream(httpErr) {
			return fallback(httpErr)
		}
		return nil, httpErr
	}
	return c.decode(resp, payload.Stream, start, req.StreamHook)
}

// Anthropic reports whether this client speaks the Anthropic Messages
// API (models.*.<条目>.api: anthropic) instead of OpenAI chat completions.
func (c *Client) Anthropic() bool { return c.api == "anthropic" }

// buildBody marshals the effective payload and merges the configured
// request_body plus the vendor top-level fields (thinking,
// reasoning_effort); explicit config wins over request_body.
func (c *Client) buildBody(payload *ChatRequest) ([]byte, error) {
	if payload.Stream {
		payload.StreamOptions = map[string]any{"include_usage": true}
	} else {
		payload.StreamOptions = nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	if len(c.requestBody) > 0 {
		raw, err = injectRequestBody(raw, c.requestBody)
		if err != nil {
			return nil, err
		}
	}
	extra := map[string]interface{}{}
	if c.thinking != nil {
		extra["thinking"] = c.thinking
	}
	if c.reasoningEffort != "" {
		extra["reasoning_effort"] = c.reasoningEffort
	}
	if c.toolStream {
		// GLM 工具流式输出：与 stream:true 搭配，工具参数随流增量返回。
		// 我们的 SSE 组装器按 delta.tool_calls 增量累积，线格式兼容。
		extra["tool_stream"] = true
	}
	if len(extra) > 0 {
		raw, err = injectRequestBody(raw, extra)
		if err != nil {
			return nil, err
		}
	}
	return raw, nil
}

// logCacheProbe writes a debug fingerprint of the outgoing body. Prefix
// caching (GLM `prompt_tokens_details.cached_tokens`) only pays off while
// the head of the request stays byte-identical: a changed head_sha means WE
// changed the prefix (system prompt, tool block, first messages), while an
// unchanged sha together with cached=0 points at the gateway routing the
// request to a different upstream (a provider-side cache is per upstream
// key/node, never global).
func (c *Client) logCacheProbe(payload *ChatRequest, raw []byte) {
	if c.log == nil || !c.log.DebugEnabled() {
		return
	}
	head := raw
	if len(head) > 512 {
		head = head[:512]
	}
	sum := sha256.Sum256(head)
	tools := "none"
	if payload.Tools != nil {
		tools = fmt.Sprintf("%d", len(payload.Tools))
	}
	// ToolChoice is `any`: %q on a nil (classify/other pipelines leave it
	// unset) printed the Go format artifact `%!q(<nil>)`.
	choice := "auto"
	if v, ok := payload.ToolChoice.(string); ok && v != "" {
		choice = v
	} else if payload.ToolChoice != nil {
		choice = fmt.Sprintf("%v", payload.ToolChoice)
	}
	c.log.Debug(0, fmt.Sprintf("[cache-probe] body=%dB head_sha=%x head=%.256q tools=%s tool_choice=%s messages=%d user=%q",
		len(raw), sum[:8], string(head), tools, choice, len(payload.Messages), payload.User))
}

// post performs the HTTP call with the transport matching the mode.
func (c *Client) post(raw []byte, stream bool) (*http.Response, error) {
	httpReq, err := http.NewRequest(http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	httpClient := c.http
	if stream {
		httpClient = c.streamHTTP
	}
	return httpClient.Do(httpReq)
}

// decode turns an HTTP response into a ChatResponse (streamed or not).
func (c *Client) decode(resp *http.Response, stream bool, start time.Time, hook func(phase, text string)) (*ChatResponse, error) {
	defer resp.Body.Close()
	if stream && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return c.readStream(resp, start, hook)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var out ChatResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w (body=%q)", err, truncate(string(body), 256))
	}
	// 非流式响应把 finish_reason 放在 choices[0] 里；提到顶层，调用方不必
	// 关心是不是流式就能看出"回复被 max_tokens 截断"（T306）。
	if out.FinishReason == "" && len(out.Choices) > 0 {
		out.FinishReason = out.Choices[0].FinishReason
	}
	out.Elapsed = time.Since(start)
	out.TTFT = out.Elapsed // one JSON body: nothing to measure separately
	return &out, nil
}

// logf writes a warning line when a logger is attached.
func (c *Client) logf(args ...interface{}) {
	if c.log != nil {
		c.log.LogWarning(0, args...)
	}
}

// shouldFallbackToNonStream reports whether an error suggests the
// gateway cannot serve the streaming variant of the request.
func shouldFallbackToNonStream(err error) bool {
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "stream") || strings.Contains(s, "event-stream") {
		return true
	}
	if strings.Contains(s, "unsupported") || strings.Contains(s, "not support") {
		return true
	}
	// Generic HTTP 400 is NOT a streaming hint (a malformed transcript
	// returns 400 too): only method/media/route errors trigger a fallback.
	for _, code := range []string{"http 404", "http 405", "http 415", "http 422"} {
		if strings.Contains(s, code) {
			return true
		}
	}
	return false
}

// readStream collects an SSE response into a ChatResponse, logging
// throttled progress in debug mode so a long thinking phase is visible.
func (c *Client) readStream(resp *http.Response, start time.Time, hook func(phase, text string)) (*ChatResponse, error) {
	var lastLog time.Time
	var contentChars, reasoningChars int
	var ttft time.Duration
	markFirst := func() {
		if ttft == 0 {
			ttft = time.Since(start)
		}
	}
	progress := func() {
		if c.log == nil || !c.log.TraceEnabled() {
			return
		}
		now := time.Now()
		if !lastLog.IsZero() && now.Sub(lastLog) < 10*time.Second {
			return
		}
		lastLog = now
		c.log.Trace(0, fmt.Sprintf("[stream] %s: elapsed=%s content=%d chars reasoning=%d chars",
			c.model, now.Sub(start).Round(time.Second), contentChars, reasoningChars))
	}
	// P7: progressive partial snapshots. Throttled to ~150ms and tail-capped
	// so the sidecar write stays cheap even on fast, long streams.
	var contentBuf, reasoningBuf strings.Builder
	var lastHook time.Time
	emit := func(phase string, buf *strings.Builder) {
		if hook == nil || buf.Len() == 0 {
			return
		}
		now := time.Now()
		if now.Sub(lastHook) < 150*time.Millisecond {
			return
		}
		lastHook = now
		text := buf.String()
		if len(text) > 16*1024 {
			text = text[len(text)-16*1024:]
		}
		hook(phase, text)
	}
	res, err := chatstream.Collect(resp.Body, chatstream.Options{
		IdleTimeout: c.streamIdle,
		OnContent: func(s string) {
			markFirst()
			contentChars += len(s)
			progress()
			contentBuf.WriteString(s)
			emit("content", &contentBuf)
		},
		OnReasoning: func(s string) {
			markFirst()
			reasoningChars += len(s)
			progress()
			reasoningBuf.WriteString(s)
			emit("reasoning", &reasoningBuf)
		},
	})
	if err != nil {
		return nil, err
	}
	// T306 现场：base_url 少了 /v1 时，网关把 /chat/completions 当网页路由，
	// 回 200 + HTML 首页。流式读取器在 HTML 上收不到任何 data: 行，于是静默
	// 返回"空回复"——日志里就成了 97 张图全部"回复中未找到 JSON 对象"，而
	// 没有任何 HTTP 错误。真正的退化空响应（T50）走的是 SSE，Content-Type
	// 是 text/event-stream，这里只报"根本不是 SSE"的那种。
	if contentChars == 0 && reasoningChars == 0 {
		if ctype := strings.ToLower(resp.Header.Get("Content-Type")); !strings.Contains(ctype, "event-stream") {
			return nil, fmt.Errorf("端点返回的不是 SSE 数据流（Content-Type=%q、0 个内容块）：多半是 base_url 少了 /v1 或路径不对——网关把请求当网页路由、回了 HTML", ctype)
		}
	}
	msgRaw, err := json.Marshal(res.Message)
	if err != nil {
		return nil, fmt.Errorf("assemble streamed message: %w", err)
	}
	var msg ChatMessage
	if err := json.Unmarshal(msgRaw, &msg); err != nil {
		return nil, fmt.Errorf("decode streamed message: %w", err)
	}
	out := &ChatResponse{
		Choices:        []ChatResponseChoice{{Message: msg}},
		Elapsed:        time.Since(start),
		TTFT:           ttft,
		Streamed:       true,
		ReasoningChars: res.ReasoningChars,
		FinishReason:   res.FinishReason,
	}
	if res.Usage != nil {
		usageRaw, err := json.Marshal(res.Usage)
		if err == nil {
			var u Usage
			if json.Unmarshal(usageRaw, &u) == nil {
				out.Usage = &u
			}
		}
	}
	return out, nil
}

// CallWithRetry performs the bounded exponential-backoff loop shared by
// all pipelines: rate limits (429) back off 2*2^n capped at 60s,
// connection issues 5*2^n capped at 60s, other errors (e.g. transient
// 5xx with a non-JSON body) 2*2^n capped at 30s. The same sentinel
// strings as img2text are returned so log analysers can classify
// failures uniformly.
func (c *Client) CallWithRetry(req *ChatRequest) (*ChatResponse, string, string) {
	maxAPIRetries := c.maxAPIRetries
	rateLimitLimit := c.rateLimitCap
	retry := 0
	rateRetry := 0
	waitLog := func(tag string, wait time.Duration) {
		if c.log == nil {
			return
		}
		if tag == "RateLimit" {
			// 限速等待是常规自恢复事件，不进 error 日志。
			c.log.LogInfo(0, "  ["+tag+"] 等待重试:", wait)
		} else {
			c.log.LogWarning(0, "  ["+tag+"] 等待重试:", wait)
		}
	}
	for {
		resp, err := c.ChatCompletion(req)
		if err == nil {
			return resp, "", ""
		}
		errStr := err.Error()
		lower := strings.ToLower(errStr)
		// 余额/配额类错误与 HTTP 状态无关（网关可能用 400/402/429 任意一种
		// 报），等下去永远不会好：直接收尾，不做任何重试。
		if insufficientBalance(lower) {
			if c.log != nil {
				c.log.LogError(0, "  [RateLimit] 上游账户不可用（余额/配额），停止重试:", truncate(errStr, 160))
			}
			return nil, "[SESSION_INSUFFICIENT_BALANCE]", "error"
		}
		// 4xx 里的"客户端错误"（400 请求体不合法、401/403 密钥或权限、
		// 404 模型名、422 参数）重试多少次都是同一个结果。现场一次
		// `thinking.type: disable` 让服务端 400 拒掉每个请求，却被当成
		// "transient" 重试 5 次（2/4/8/16/30s）——8 张图光退避就烧掉十几分钟。
		// 408（超时）与 429（限流）走各自的通道，所以排除掉。
		if code, ok := httpStatusCode(errStr); ok && code >= 400 && code < 500 && code != 408 && code != 429 {
			return nil, fmt.Sprintf("[SESSION_API_ERROR: HTTP %d (不可重试): %s]", code, truncate(errStr, 200)), "error"
		}
		if strings.Contains(errStr, "429") || strings.Contains(lower, "rate") {
			// 账户级错误已在上面统一拦下（2026-09-11 实测 `余额不足或无可用
			// 资源包` 让三个转换会话在冻结的请求体上空转了 3h31m/239 次）。
			if rateRetry < rateLimitLimit {
				wait := backoffWait(rateRetry, 2*time.Second, 60*time.Second)
				waitLog("RateLimit", wait)
				time.Sleep(wait)
				rateRetry++
				continue
			}
			if c.log != nil {
				c.log.LogError(0, "  [RateLimit] 重试上限用尽（rate_limit_retries=", rateLimitLimit, "），放弃本次请求")
			}
			return nil, "[SESSION_RATE_LIMIT_EXCEEDED]", "error"
		}
		if containsAny(lower, "connect", "timeout", "handshake", "timed out") {
			if retry < maxAPIRetries {
				wait := backoffWait(retry, 5*time.Second, 60*time.Second)
				waitLog("ConnRetry", wait)
				time.Sleep(wait)
				retry++
				continue
			}
			return nil, "[SESSION_CONNECTION_TIMEOUT]", "error"
		}
		if retry < maxAPIRetries {
			// Generic API error (e.g. transient 5xx with a non-JSON
			// body from the proxy): exponential backoff 2s, 4s, 8s...
			wait := backoffWait(retry, 2*time.Second, 30*time.Second)
			waitLog("APIRetry", wait)
			time.Sleep(wait)
			retry++
			continue
		}
		return nil, fmt.Sprintf("[SESSION_API_ERROR: %s]", truncate(errStr, 200)), "error"
	}
}

// httpStatusCode extracts the status code from the "HTTP 400: {...}"
// error string produced by ChatCompletion (both the streaming and the
// non-streaming path use that form).
func httpStatusCode(errStr string) (int, bool) {
	i := strings.Index(errStr, "HTTP ")
	if i < 0 {
		return 0, false
	}
	rest := errStr[i+len("HTTP "):]
	j := 0
	for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
		j++
	}
	if j == 0 {
		return 0, false
	}
	code, err := strconv.Atoi(rest[:j])
	if err != nil {
		return 0, false
	}
	return code, true
}

// backoffWait returns base*2^attempt capped at max. The shift is clamped
// BEFORE the multiplication: 1<<n * 2 * time.Second overflows int64 for
// n >= 55 and produced negative waits (-2562047h47m16.854775808s) in real
// runs, which time.Sleep treats as "no wait at all".
func backoffWait(attempt int, base, max time.Duration) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 20 {
		attempt = 20
	}
	wait := base * time.Duration(int64(1)<<uint(attempt))
	if wait <= 0 || wait > max {
		wait = max
	}
	return wait
}

// insufficientBalance reports an upstream account/quota error: retrying
// is pointless, the operator must top up. Matched on the message body a
// gateway sends with HTTP 429 (e.g. "余额不足或无可用资源包,请充值",
// code 1113) plus the usual English equivalents.
func insufficientBalance(lower string) bool {
	for _, p := range []string{
		"余额不足", "无可用资源包", "请充值", "欠费", "配额",
		"insufficient", "no available resource", "quota", "out of credit", "billing", "balance",
	} {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

// injectRequestBody merges extra config keys into a marshalled payload.
func injectRequestBody(raw []byte, extra map[string]interface{}) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode for request_body injection: %w", err)
	}
	for k, v := range extra {
		m[k] = v
	}
	return json.Marshal(m)
}

// ContentString extracts assistant text from a message, supporting
// plain strings and structured multimodal content.
func ContentString(m ChatMessage) string {
	switch c := m.Content.(type) {
	case string:
		return c
	case nil:
		return ""
	default:
		raw, err := json.Marshal(c)
		if err != nil {
			return ""
		}
		return string(raw)
	}
}

// NormalizeToolCallTypes fills empty tool-call types with "function" so
// strict gateways accept echoed assistant messages.
func NormalizeToolCallTypes(msg *ChatMessage) {
	for i := range msg.ToolCalls {
		if msg.ToolCalls[i].Type == "" {
			msg.ToolCalls[i].Type = "function"
		}
	}
}

var (
	// 完整的 XML 工具调用块（非贪婪、跨行）——整块删除。
	leakedToolXMLBlock = regexp.MustCompile(`(?s)<tool_call>.*?</tool_call>`)
	// 单独的协议标签行，含 <parameter=path> 这种"标签名即参数名"的
	// 非标准写法（Qwen 系模型常见）。
	leakedToolXMLTagLine = regexp.MustCompile(`^\s*</?(?:tool_call|function|parameter)(?:[=\s][^>\n]*)?>?\s*$`)
)

// leakedToolProseMarkers 是"模型把工具调用写成了正文、并声称工作区能力不可用"
// 这一种退化回复的特征词。
//
// 真实案例（多个章节的转换会话，同一形态反复出现）：assistant 的 content 开头
// 是 `{"paths":["skills://","skills://plugins"]}`，后面跟着 `bash -lc ls -la …`
// 这样的伪调用，再跟一段"I can convert …, but the chapter workspace tools are
// not available in this session"。这些消息**没有** tool_calls，所以工具一次都
// 没执行，模型只是在自我复述另一个工具体系的格式；随后的两轮"必须 submit"提醒
// 收到的是逐字相同的垃圾文本，会话最后"正常结束"、章节却没有产物——用户看到
// 的就是"输出乱码了，但也不报错"。
//
// 同时这类回复的厂商 prompt_tokens 只有本地估算的三分之一左右，说明请求在网关
// 那一侧被换掉了（模型没拿到我们的系统提示与工具表）。所以这里不重试同一条请求
// （重试只会再写一份同样的垃圾、白烧钱），直接判这次 Run 失败，让人看见并重跑。
var leakedToolProseMarkers = []string{
	"skills://",
	"tools are not available in this session",
	"workspace tools are not available",
}

// LooksLikeToolProseLeak 判断一条**没有 tool_calls** 的正文是不是这种退化回复。
// 只在确实给过工具（useTools && len(tools) > 0）时才有意义，调用方负责这个前提。
//
// 它只是**诊断信号**（T205）：Run 命中时记一条带厂商 prompt 与本地估算的警告，
// 不改运行行为。各家网关的异常形态千奇百怪，按正文特征判失败等于替用户做决定，
// 而这些会话人工重试一次就好——"有没有产出"用户一眼就能看出来。
func LooksLikeToolProseLeak(text string) bool {
	low := strings.ToLower(text)
	for _, m := range leakedToolProseMarkers {
		if strings.Contains(low, strings.ToLower(m)) {
			return true
		}
	}
	// `{"paths":[...]}` 开头的伪调用（模型自己的另一种工具体系）：只有同时提到
	// skills:// 才算，避免把真的在讨论 JSON 的正文误判——上面已经覆盖。
	return false
}

// StripLeakedToolXML 清掉模型随 tool_calls 一起写进 content 的原始
// XML 协议残片（T32）。真实调用已走 tool_calls 通道正常执行，正文里
// 重复的残片只会污染回放历史与转录 UI，实测形态：
//
//	<parameter=path>
//	check:parts/
//	</parameter>
//	</function>
//	</tool_call>
//
// 只在消息确实携带工具调用时动手；纯文本回复里讨论协议格式的不碰。
// 删除规则：先整块删 <tool_call>…</tool_call>，再删成行的协议标签，
// 被标签行上下夹住的短行是标签体内的值（如 check:parts/），一并清掉。
func StripLeakedToolXML(msg *ChatMessage) {
	if len(msg.ToolCalls) == 0 {
		return
	}
	s, ok := msg.Content.(string)
	if !ok || !strings.Contains(s, "<") {
		return
	}
	if !containsAny(s, "tool_call", "parameter=", "function=") {
		return
	}
	s = leakedToolXMLBlock.ReplaceAllString(s, "")
	lines := strings.Split(s, "\n")
	removed := make([]bool, len(lines))
	anyTag := false
	for i, ln := range lines {
		if leakedToolXMLTagLine.MatchString(ln) {
			removed[i] = true
			anyTag = true
		}
	}
	if anyTag {
		// nearestNonBlank 找 i 方向上最近的一行非空行（跳过空行），
		// 返回它的下标；越界返回 -1。
		nearestNonBlank := func(i, step int) int {
			for j := i + step; j >= 0 && j < len(lines); j += step {
				if strings.TrimSpace(lines[j]) != "" {
					return j
				}
			}
			return -1
		}
		for i := range lines {
			if removed[i] || strings.TrimSpace(lines[i]) == "" {
				continue
			}
			// 标签体内的值行：上面最近的是**开标签**（</…> 闭合标签不算——
			// 残片后面跟着的正常正文不能被吃掉），下面最近的是标签行或
			// 文本边界（残片可以贴在正文最后）。
			above := nearestNonBlank(i, -1)
			below := nearestNonBlank(i, 1)
			if above >= 0 && removed[above] && !strings.HasPrefix(strings.TrimSpace(lines[above]), "</") &&
				(below == -1 || removed[below]) {
				removed[i] = true
			}
		}
		var keep []string
		for i, ln := range lines {
			if !removed[i] {
				keep = append(keep, ln)
			}
		}
		s = strings.Join(keep, "\n")
	}
	msg.Content = strings.TrimSpace(s)
}

// leakedThinkingRe matches raw <thinking>…</thinking> / <think>…</think>
// blocks that leak into the content stream when the reasoning channel is off
// (T30). Non-greedy, DOTALL, both spellings (GLM vs Qwen style). RE2 has no
// backreferences, so the two spellings are two alternatives (submatch 1 or 2
// tells which one matched).
var leakedThinkingRe = regexp.MustCompile(`(?s)<thinking>(.*?)</thinking>|<think>(.*?)</think>`)

// MoveLeakedThinking moves raw <thinking> blocks that leaked into an
// assistant message's content over to ReasoningContent (T30). The UI renders
// reasoning as a collapsible thinking block, and GLM's retained-thinking
// replay expects thinking in its own channel — either way it does not belong
// in the visible reply text. Only complete blocks are moved; the remaining
// content is left untouched.
func MoveLeakedThinking(msg *ChatMessage) {
	if msg.Role != "assistant" {
		return
	}
	s, ok := msg.Content.(string)
	if !ok || !strings.Contains(s, "<think") {
		return
	}
	var moved []string
	clean := leakedThinkingRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := leakedThinkingRe.FindStringSubmatch(m)
		if len(sub) > 2 {
			body := sub[1]
			if body == "" {
				body = sub[2]
			}
			moved = append(moved, strings.TrimSpace(body))
		}
		return ""
	})
	if len(moved) == 0 {
		return
	}
	msg.Content = strings.TrimSpace(clean)
	joined := strings.Join(moved, "\n\n")
	if strings.TrimSpace(msg.ReasoningContent) != "" {
		joined = strings.TrimSpace(msg.ReasoningContent) + "\n\n" + joined
	}
	msg.ReasoningContent = joined
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
