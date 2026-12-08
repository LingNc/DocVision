package session

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"mineru-tools/internal/config"
	"mineru-tools/internal/logger"
)

// ToolResult is what a tool hands back to the model. Text is always
// delivered as the tool response; Image (base64, no data: prefix) is
// optionally appended as a follow-up user turn so vision models can
// inspect rendered output (e.g. a rasterised TikZ preview).
type ToolResult struct {
	Text        string
	ImageBase64 string
	ImageMIME   string // default "image/png"
	// Terminal (T92)：本次回执即会话终点（submit 类工具收账成功时置位）——
	// 回执落盘后 Run 直接返回，不再等模型收尾。否则模型提交后往往回一条
	// 空消息，触发 "Continue." 空转一轮白烧 token，转录里还多两条废话。
	Terminal bool
}

// Tool is one pluggable capability of a session. Sessions own a tool
// registry so different pipelines can compose different toolsets
// (compile+preview, submit, grep, sandboxed bash, file IO...) without
// touching the conversation engine.
type Tool interface {
	// Definition returns the full OpenAI tool schema:
	// {"type":"function","function":{name, description, parameters}}.
	Definition() map[string]any
	// Execute runs the tool with the raw JSON arguments string.
	Execute(argsJSON string) (ToolResult, error)
	// Name returns the function name for dispatch and logs.
	Name() string
}

// ToolRoundsSafetyCap is kept only as a reference value for docs; the
// runtime does NOT enforce it (max_tool_rounds: 0 = truly unlimited,
// so a model that never converges CAN run forever).
const ToolRoundsSafetyCap = 200

// Session is a multi-turn AI conversation with tools, a configurable
// context window and automatic AI-driven compaction. A Session is NOT
// safe for concurrent use; each worker builds its own.
type Session struct {
	client    *Client
	modelCfg  config.ModelConfig
	tuning    config.SessionTuning
	maxImages int
	system    string
	messages  []ChatMessage
	tools     []Tool
	toolDefs  []map[string]any
	logger    *logger.Logger
	tid       int
	label     string

	// stats for logging / analysis
	APIRequests int
	ToolInvoked int
	Compactions int
	// lastCompactTokens is the estimate right after the last AI summary:
	// a tiny window plus a tail that is itself over the threshold would
	// otherwise buy a new summary every single round (see maybeCompact).
	lastCompactTokens int
	// contextNoteStep is the last growth threshold already logged (0/50/80).
	contextNoteStep int
	// budgetTrimmed records that the output budget was already shrunk to fit
	// the window, so the explanation is logged once instead of every round.
	budgetTrimmed bool
	Prunes        int

	// 本地估算与厂商实测的标定。textTokens 数不出厂商侧真实开销
	// （reasoning_content/tool_calls/图片像素编码/每轮包装），实测
	// 差到 2~4 倍：现场一次运行里估算说 66k tokens、厂商
	// prompt_tokens 却是 132k~243k，于是 compaction_at=0.85×128k 的
	// 阈值永远够不着，整个运行一次都没压缩过。现在每次响应后拿
	// prompt_tokens / 请求前估算 得到系数，阈值判断用**标定后**的规模。
	lastPromptTokens int     // 最近一次厂商实测的 prompt_tokens
	calibNum         float64 // 标定分子（实测）
	calibDen         float64 // 标定分母（当时估算）
	// toolProseWarned 只让"工具调用被写成正文"的警告每个会话出现一次（T205）：
	// 这种回复会连着来，刷屏没有意义；它只是诊断线索，不影响会话怎么跑。
	toolProseWarned bool
	// toolAccessNudged 只让"声称工具不可用"的纠正每会话出现一次。
	toolAccessNudged bool
	// estBeforeRequest 是最近一次请求发出**之前**的本地估算，用它当
	// 标定分母（响应回来后才知道厂商实测值）。
	estBeforeRequest int
	// reqTextTokens / reqImages snapshot the request that was just sent: the
	// text-only local estimate and how many images it carried. Both travel on
	// the t="usage" line, which is what lets the preview derive the MEASURED
	// per-image cost from two consecutive prompt_tokens values (vendor number
	// minus the text growth, divided by the images that were added).
	reqTextTokens int
	reqImages     int

	// progressHook, when set, is notified after every API round and
	// every tool execution with (completed rounds, executed tool
	// calls) — used by compact console modes to show a live line.
	progressHook func(rounds, tools int)
	// msgHook（P55），when set, is called right after a message lands in the
	// transcript with the transcript's current line count — the caller turns
	// that into a workspace snapshot so "从第 N 条记录继续" can roll the
	// work tree back to the state the model saw at that point.
	msgHook func(lines int)
	rounds  int
	// user is the stable per-conversation identifier sent as the OpenAI
	// `user` field. Gateways such as new-api can pin routing on it so one
	// conversation always reaches the same upstream channel; vendor prefix
	// caches live per upstream key, so affinity is what makes
	// prompt_tokens_details.cached_tokens reliable.
	user string

	// transcript, when set, receives every appended conversation
	// message as a JSONL line (images as file:// refs) for resume.
	transcript *TranscriptWriter

	// 模型并发槽（T179）由 Run 在整轮里持有。同步嵌套会话（P60 第五步：
	// dispatch_fix 在工具调用里跑子会话，父会话此刻并不发请求）需要把它临时
	// 让出来，否则 models.<名>.max_concurrency 配得小时父会话与子会话互等。
	// 语义见 PauseModelSlot。
	slotMu      sync.Mutex
	slotRelease func()
}

// SetProgressHook registers a callback notified after every API round
// and every tool execution with (completed rounds, executed tool
// calls). Only one hook is supported; pass nil to clear.
func (s *Session) SetProgressHook(fn func(rounds, tools int)) {
	s.progressHook = fn
}

// SetMessageHook registers a callback invoked after every transcript append
// with the transcript's current line count (P55). One hook at a time.
func (s *Session) SetMessageHook(fn func(lines int)) {
	s.msgHook = fn
}

// notifyProgress reports the current counters to the hook (no-op
// without one).
func (s *Session) notifyProgress() {
	if s.progressHook != nil {
		s.progressHook(s.rounds, s.ToolInvoked)
	}
}

// SetTranscript attaches a JSONL transcript writer. Every message
// appended to the conversation afterwards (user turns, assistant
// replies, tool results) is also appended to the transcript file, so
// an interrupted session can be resumed later without burning tokens
// on a fresh context. Images are stored as file://media/... refs.
// HasTranscript reports whether this session writes its messages to a live
// JSONL transcript. Callers that used to dump the whole conversation to the
// same file at the end (style session) must skip that when a transcript is
// attached: the messages are already on disk, and appending them again
// duplicated the history.
func (s *Session) HasTranscript() bool {
	return s.transcript != nil
}

func (s *Session) SetTranscript(w *TranscriptWriter) {
	s.transcript = w
	s.recordPromptMeta()
}

// AppendTranscriptNote records runner-owned lifecycle state without replaying it.
func (s *Session) AppendTranscriptNote(kind string, fields map[string]any) error {
	if s == nil || s.transcript == nil {
		return nil
	}
	return s.transcript.AppendNote(kind, fields)
}

// recordPromptMeta writes the "what was the model told" meta line: the
// system prompt of THIS run plus the tool definitions that go with it.
// Rationale: the transcript deliberately stores no system message (the
// prompt is re-rendered per run, so replaying a stored one would be wrong),
// which left the file unable to explain itself. The meta line fixes that
// without touching replay: LoadTranscript ignores every non-"msg" line.
func (s *Session) recordPromptMeta() {
	if s.transcript == nil {
		return
	}
	tools := make([]ToolSnapshot, 0, len(s.tools))
	for _, t := range s.tools {
		snap := ToolSnapshot{Name: t.Name()}
		if def, ok := t.Definition()["function"].(map[string]any); ok {
			if d, ok := def["description"].(string); ok {
				snap.Description = d
			}
			if params, ok := def["parameters"]; ok {
				if raw, err := json.Marshal(params); err == nil {
					snap.Parameters = raw
				}
			}
		}
		tools = append(tools, snap)
	}
	model := ""
	if s.client != nil {
		model = s.client.Model()
	}
	if s.logger != nil && strings.TrimSpace(s.system) == "" {
		// 历史事故：样式反馈会话曾经以空系统提示词启动，转录里看不出
		// 异常、模型也没被交代规则。这里显式告警，别再靠人去翻。
		s.logger.LogWarning(s.tid, fmt.Sprintf("[session:%s] 系统提示词为空，转录快照将不含任何指令", s.label))
	}
	if err := s.transcript.AppendMeta("system", s.label, model, s.system, tools); err != nil && s.logger != nil {
		s.logger.Debug(s.tid, fmt.Sprintf("[session:%s] 元信息写入失败: %v", s.label, err))
	}
}

// appendTranscript writes one message to the transcript if attached.
// Errors are logged (debug) but never fail the session itself.
func (s *Session) appendTranscript(msg ChatMessage) {
	if s.transcript == nil {
		return
	}
	if err := s.transcript.Append(msg); err != nil {
		if s.logger != nil {
			s.logger.Debug(s.tid, "[session:"+s.label+"] transcript 写入失败:", err)
		}
	} else if s.msgHook != nil {
		s.msgHook(s.transcript.Lines())
	}
	// P7: the full message is on disk now — the streaming snapshot is stale.
	s.transcript.ClearPartial()
}

// recordUsage appends one t="usage" line for the request that just finished,
// so the transcript alone is enough to compute token counts, prefix-cache hit
// rate, latency, time-to-first-token and output speed for a session.
func (s *Session) recordUsage(resp *ChatResponse, round int, kind string) {
	if resp == nil {
		return
	}
	// 标定必须在 transcript 判空**之前**：没有转录的会话（没挂转录文件的
	// 一次性会话）同样要按真实 prompt 规模判断压缩阈值。
	if u := resp.Usage; u != nil {
		s.observePromptSize(s.estBeforeRequest, u.PromptTokens)
	}
	if s.transcript == nil {
		return
	}
	rec := UsageRecord{
		Model:    s.client.Model(),
		Stream:   resp.Streamed,
		Round:    round,
		Kind:     kind,
		Duration: resp.Elapsed,
		TTFT:     resp.TTFT,
		Finish:   resp.FinishReason,
		// The local half of the request (text estimate + image count) is what
		// makes the vendor's prompt_tokens delta readable as a per-image cost.
		TextTokens: s.reqTextTokens,
		Images:     s.reqImages,
	}
	if u := resp.Usage; u != nil {
		rec.PromptTokens = u.PromptTokens
		rec.CachedTokens = u.CachedTokens()
		rec.Completion = u.CompletionTokens
		if u.CompletionTokensDetails != nil {
			rec.Reasoning = u.CompletionTokensDetails.ReasoningTokens
		}
	}
	if err := s.transcript.AppendUsage(rec); err != nil && s.logger != nil {
		s.logger.Debug(s.tid, "[session:"+s.label+"] usage 写入失败:", err)
	}
}

// NewSession creates a session. system is the system prompt; tools may
// be nil. The conversation keeps the system prompt out of the
// compaction scope so it is never rewritten.
func NewSession(
	client *Client,
	modelCfg config.ModelConfig,
	tuning config.SessionTuning,
	system string,
	tools []Tool,
	log *logger.Logger,
	tid int,
	label string,
) *Session {
	defs := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		defs = append(defs, t.Definition())
	}
	tuning = modelCfg.ApplyModelLimits(tuning)
	s := &Session{
		client:    client,
		modelCfg:  modelCfg,
		tuning:    tuning,
		maxImages: modelCfg.MaxImages,
		system:    system,
		tools:     tools,
		toolDefs:  defs,
		logger:    log,
		tid:       tid,
		label:     label,
	}
	if system != "" {
		s.messages = append(s.messages, ChatMessage{Role: "system", Content: system})
	}
	s.user = affinityUser(label, tid)
	warnBudgetOnce(log, tid, modelCfg.Model, modelCfg, tuning.MaxTokens)
	return s
}

// affinityUser builds the per-conversation identifier sent as `user`.
// One session keeps the same value on every request (that is what makes the
// gateway route it to a stable upstream channel), while different sessions
// get different values so the gateway can still spread them out.
func affinityUser(label string, tid int) string {
	if label == "" {
		return ""
	}
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '-'
		}
	}, label)
	if len(clean) > 60 {
		clean = clean[:60]
	}
	return fmt.Sprintf("docvision-%s-T%d", clean, tid)
}

// Label returns the session label used in log lines.
func (s *Session) Label() string { return s.label }

// SetLabel updates the session label.
func (s *Session) SetLabel(l string) { s.label = l }

// ToolAccessNudged reports whether this session already received the
// "your tools ARE available" correction (the model claimed it had no tools
// although they are always sent). P58 扩展：这种收尾是退化的强信号，runner
// 用它决定复盘时要告诉复盘者"纠正已经用过了、它仍然没提交"。
func (s *Session) ToolAccessNudged() bool { return s.toolAccessNudged }

// Messages returns a copy of the conversation so callers can persist
// or inspect it.
func (s *Session) Messages() []ChatMessage {
	out := make([]ChatMessage, len(s.messages))
	copy(out, s.messages)
	return out
}

// SetMessages replaces the conversation history with a previously
// persisted context (Messages / saveSessionContext). The system prompt
// is expected to be part of msgs; the tool registry stays as built.
// SetMessages replaces the conversation, e.g. with a transcript loaded
// from disk when a previous run was interrupted. The session's own
// system prompt is authoritative: transcripts do not carry it, so it is
// re-inserted at the head (and an old copy inside msgs is replaced) —
// otherwise a resumed session would run without any system prompt.
func (s *Session) SetMessages(msgs []ChatMessage) {
	rest := msgs
	if len(rest) > 0 && rest[0].Role == "system" {
		rest = rest[1:]
	}
	out := make([]ChatMessage, 0, len(rest)+1)
	if s.system != "" {
		out = append(out, ChatMessage{Role: "system", Content: s.system})
	}
	out = append(out, rest...)
	s.messages = out
}

// SeedCounters preloads the progress counters from a resumed transcript
// (T28): the console live row (轮次/工具调用) then continues the session's
// own history instead of restarting at 0 for every interrupted run.
func (s *Session) SeedCounters(rounds, tools int) {
	s.rounds = rounds
	s.ToolInvoked = tools
}

// RunOptions describes one logical user turn.
type RunOptions struct {
	// UserText is the user message body.
	UserText string
	// Images is a list of base64-encoded images (no data: prefix)
	// attached to the user turn.
	Images []string
	// ForceNoTools disables the tool registry for this turn (single
	// shot completion).
	ForceNoTools bool
}

// visionTurn is one tool-produced image waiting to be handed back to the model.
// The call id and the tool name ride along so the handle text can say **which
// call** the image belongs to: tool-role content is text-only in the OpenAI
// schema, so an image can only travel on a user message, and a user message has
// nowhere to put a tool_call_id. Ownership therefore lives in the text handle,
// never in a wire field (DSH does the same: its internal model keeps the image
// as an attachment of the tool-result block and only flattens it into
// text + image_url at request time, with an image handle text in front).
type visionTurn struct {
	mime   string
	b64    string
	callID string
	name   string
}

// toolImageTextPrefix opens every tool-image handle. It is load-bearing: the
// viewer recognises tool image turns in **old** transcripts by this prefix, so
// it must never change.
const toolImageTextPrefix = "Tool image output"

// toolImageHandleText renders the text handle that precedes a tool image on its
// user turn, e.g.
//
//	Tool image output from view_pdf (call call_abc123) (for your visual review):
//
// The attribution part is omitted when the call is unknown, which keeps the
// handle readable and the prefix stable.
func toolImageHandleText(v visionTurn) string {
	if v.callID == "" && v.name == "" {
		return toolImageTextPrefix + " (for your visual review):"
	}
	handle := toolImageTextPrefix
	if v.name != "" {
		handle += " from " + v.name
	}
	if v.callID != "" {
		handle += " (call " + v.callID + ")"
	}
	return handle + " (for your visual review):"
}

// toolImageContent is the user message that carries one tool image back to the
// model: a text part (the handle, which names the owning call) plus the image
// as a data URI. It is deliberately a plain user message — no extra fields.
func toolImageContent(v visionTurn) []map[string]interface{} {
	return []map[string]interface{}{
		{"type": "text", "text": toolImageHandleText(v)},
		{"type": "image_url", "image_url": map[string]interface{}{
			"url": "data:" + v.mime + ";base64," + v.b64,
		}},
	}
}

// appendToolImage appends that user turn to the live request as well as to the
// transcript, so a reader of the transcript sees the same thing the model saw.
// The image's local token estimate travels on the message (never on the wire),
// so the compaction threshold counts the picture and not just its text handle.
func (s *Session) appendToolImage(v visionTurn) {
	content := toolImageContent(v)
	tokens := []int{ImageTokensOfBase64ForModel(s.modelName(), v.b64)}
	s.messages = append(s.messages, ChatMessage{Role: "user", Content: content, ImageTokens: tokens})
	s.appendTranscript(ChatMessage{Role: "user", Content: toolImageContent(v)})
}

// Run processes one logical user turn: sends the message, executes any
// tool calls, feeds results back, and repeats until the model produces
// a final text answer or the tool budget is exhausted (at which point
// it forces a no-tools final reply). Returns the final assistant text.
// Run runs one agentic bout and records its outcome into the transcript
// (t=meta kind=run_end): 会话为什么停——正常收尾、终态提交、还是 API 错误——
// 从此写在转录里（用户实测：终审中途停了但转录没有任何报错原因）。
func (s *Session) Run(opts RunOptions) (out string, err error) {
	// 模型级并发闸门（T179）：同一厂商模型同时在途的会话不超过
	// models.<名>.max_concurrency（没写就不限）。阶段并发决定"开几个 worker"，
	// 这里决定"几个能同时跟同一个模型说话"——转换与核对配成两个池子之后，只有
	// 这一层能真正把同一个模型上的请求数压回厂商限额。
	if release := acquireModelSlot(s.modelCfg.Model); release != nil {
		s.holdModelSlot(release)
		defer s.releaseModelSlot()
	}
	s.noteFrozenPrice()
	defer func() {
		if s.transcript == nil {
			return
		}
		fields := map[string]any{"ok": err == nil}
		if err != nil {
			fields["error"] = err.Error()
		}
		_ = s.transcript.AppendNote("run_end", fields)
	}()
	return s.run(opts)
}

// holdModelSlot 记下本轮持有的模型并发槽释放函数。
func (s *Session) holdModelSlot(release func()) {
	s.slotMu.Lock()
	s.slotRelease = release
	s.slotMu.Unlock()
}

// releaseModelSlot 释放本轮持有的模型并发槽（没持有则什么也不做）。
func (s *Session) releaseModelSlot() {
	s.slotMu.Lock()
	release := s.slotRelease
	s.slotRelease = nil
	s.slotMu.Unlock()
	if release != nil {
		release()
	}
}

/*
 * PauseModelSlot 在工具执行期间临时让出本会话的模型并发槽，返回"取回"函数。
 *
 * 为什么需要：Run 在整轮里的开头取槽、结束时才释放，而 dispatch_fix 是在
 * 工具调用里**同步**跑子修复会话的。父会话这一刻并不发请求、却还占着名额；
 * 子会话与父会话落到同一个模型上时，`models.<名>.max_concurrency` 配成 1
 * （或名额被几个同样停在工具里的父会话占满）就会互等成死锁。让出之后名额按
 * 真实在途请求计数，取回时再排队（父会话之后自己还要说话）。
 *
 * 没有持槽（模型没配上限）或本轮已让出时是空操作。调用方必须在同一条路径上
 * 调用返回的函数——不让出就取回会让名额泄漏。
 */
func (s *Session) PauseModelSlot() func() {
	s.slotMu.Lock()
	release := s.slotRelease
	s.slotRelease = nil
	model := s.modelCfg.Model
	s.slotMu.Unlock()
	if release == nil {
		return func() {}
	}
	release()
	return func() {
		if again := acquireModelSlot(model); again != nil {
			s.holdModelSlot(again)
		}
	}
}

// noteFrozenPrice 把"这个会话用什么模型、当时的费率"冻进转录
// （t=meta kind=price）：费用按转录里冻的价算，不依赖跑报表那一刻的
// 配置——用户会多次改配置，历史会话的价格不该跟着变（T101 第二版）。
// 中途终止换模型续跑 = 新会话对象再冻一条，聚合按模型分桶各自计价。
func (s *Session) noteFrozenPrice() {
	if s.transcript == nil || s.client == nil {
		return
	}
	p := s.client.Price()
	if !p.Configured() {
		return
	}
	_ = s.transcript.AppendNote("price", map[string]any{
		"model":    s.client.Model(),
		"input":    p.Input,
		"cached":   p.CachedRate(), // 冻有效值（未配 cached 时 = input）
		"output":   p.Output,
		"currency": p.Currency,
	})
}

func (s *Session) run(opts RunOptions) (string, error) {
	// The context guard lives INSIDE the request loop (see below): one
	// Run() is an entire agentic session here, so checking only here
	// meant checking once, at the smallest the conversation ever is.

	// T29：UserText 与 Images 全空 = 纯续行——不插入任何新内容，把现有
	// 历史（通常以 tool 回执收尾）原样发给模型，让它接着干。续跑的会话
	// 不该被塞进一段新的 user 轮（更不该重附原图）。
	skipUserTurn := strings.TrimSpace(opts.UserText) == "" && len(opts.Images) == 0

	userMsg := ChatMessage{Role: "user"}
	if skipUserTurn {
		// nothing to append
	} else if len(opts.Images) > 0 {
		parts := []map[string]interface{}{}
		if strings.TrimSpace(opts.UserText) != "" {
			parts = append(parts, map[string]interface{}{"type": "text", "text": opts.UserText})
		}
		for _, img := range opts.Images {
			parts = append(parts, map[string]interface{}{
				"type":      "image_url",
				"image_url": map[string]string{"url": "data:image/jpeg;base64," + img},
			})
			userMsg.ImageTokens = append(userMsg.ImageTokens, ImageTokensOfBase64ForModel(s.modelName(), img))
		}
		userMsg.Content = parts
	} else {
		userMsg.Content = opts.UserText
	}
	if !skipUserTurn {
		s.messages = append(s.messages, userMsg)
		s.appendTranscript(userMsg)
	}

	// Debug tracing: full prompts and every tool exchange land in the
	// log file (never the console) when debug mode is on.
	if s.logger.DebugEnabled() {
		s.logger.Debug(s.tid, "[session:"+s.label+"] === 新会话轮 ===")
		s.logger.Debug(s.tid, "[session:"+s.label+"] system prompt:", s.system)
		if opts.UserText != "" {
			s.logger.Debug(s.tid, "[session:"+s.label+"] user prompt:", opts.UserText)
		}
		if len(opts.Images) > 0 {
			s.logger.Debug(s.tid, "[session:"+s.label+"] attached images:", len(opts.Images))
		}
	}

	toolRounds := 0
	emptyRetry := 0
	// Some providers ignore tool_choice: none and keep returning tool calls
	// after the round budget is spent. Those calls are executed once so the
	// transcript stays wire-valid, but the model must not be able to spin
	// forever: after this many post-budget rounds the session fails.
	postBudgetRounds := 0
	const postBudgetToolRounds = 2
	// maxRounds <= 0 means unlimited (user opted out of any cap).
	maxRounds := s.tuning.MaxToolRounds
	// Soft round budget: from warnFrom the session starts reporting how
	// many tool rounds are left, and the cap itself only ends the tool
	// phase after `grace` extra rounds — a hard cut-off in the middle of
	// real work loses more than it saves.
	warnFrom := 0
	hardStop := 0
	if maxRounds > 0 {
		ratio := s.tuning.ToolRoundsWarnRatio
		if ratio <= 0 || ratio > 1 {
			ratio = 0.7
		}
		warnFrom = int(math.Ceil(float64(maxRounds) * ratio))
		if warnFrom < 1 {
			warnFrom = 1
		}
		hardStop = maxRounds + s.tuning.ToolRoundsGraceRounds()
	}
	reminderIdx := -1 // index of the replaceable round-budget reminder
	remind := func(text string) {
		// Replace the previous reminder in place: the history stays short
		// and the prefix before it is untouched, so prompt caching keeps
		// working while the countdown stays accurate.
		msg := ChatMessage{Role: "user", Content: text, roundBudget: true}
		// The index is NOT enough on its own: compact() rebuilds s.messages
		// (system + task + note + kept tail), so a remembered index can stay
		// in bounds while pointing at a DIFFERENT message — the in-place
		// replace would then silently overwrite a retained tail message or
		// the compaction note with the budget text. Only replace a message
		// that is verifiably the old reminder; otherwise append a fresh one.
		// (compare-figure 0.3.1 fix; regression: round_budget_reminder_test.go)
		if reminderIdx >= 0 && reminderIdx < len(s.messages) && s.messages[reminderIdx].roundBudget {
			s.messages[reminderIdx] = msg
			return
		}
		reminderIdx = len(s.messages)
		s.messages = append(s.messages, msg)
		s.appendTranscript(msg)
	}

	for {
		// Provider image limits are model-level, not session tuning. Older
		// image-bearing messages are replaced by text before every request.
		if n := s.pruneModelImages(); n > 0 {
			s.logf("[images] model max_images=%d; pruned %d image(s) before request", s.maxImages, n)
		}
		// Context guard INSIDE the loop, i.e. before EVERY model request.
		//
		// It used to be called once per Run(), and for these sessions one
		// Run() IS the whole agentic session (the latex sessions hand the
		// initial task to Run and stay inside this loop for hundreds of
		// rounds) — so the guard only ever looked at a conversation of
		// system prompt + first message and never fired again. Real
		// consequence: a run reached prompt=323,966 tokens with
		// context_limit 128K and compaction_at 0.85 and nothing happened,
		// no "COMPRESSED SESSION CONTEXT" line ever appeared in the
		// transcript, and the bill ended in an exhausted account.
		if err := s.maybeCompact(); err != nil {
			return "", fmt.Errorf("compaction failed: %w", err)
		}
		s.snapshotRequest("")
		req := &ChatRequest{
			Model:       s.client.Model(),
			Messages:    s.messages,
			MaxTokens:   s.outputBudget(),
			Temperature: s.tuning.Temperature,
			User:        s.user,
		}
		if maxRounds > 0 && toolRounds >= warnFrom {
			switch {
			case toolRounds < maxRounds:
				remind(fmt.Sprintf("ROUND BUDGET: %d of %d tool rounds used, %d left. Use them sparingly, finish the work and call submit with your best result.",
					toolRounds, maxRounds, maxRounds-toolRounds))
			case toolRounds < hardStop:
				remind(fmt.Sprintf("ROUND BUDGET EXCEEDED: the soft limit of %d tool rounds is used up. You have %d extra rounds left; after that no more tool calls are possible, so wrap up now and submit your best result.",
					maxRounds, hardStop-toolRounds))
			}
		}
		useTools := len(s.tools) > 0 && !opts.ForceNoTools && (maxRounds <= 0 || toolRounds < hardStop)
		if len(s.tools) > 0 && !opts.ForceNoTools {
			// ALWAYS send the tool definitions. Providers build their prompt
			// prefix from (system, tools, messages): dropping the tool block
			// on the final round shifts everything after it and throws away
			// the whole prefix cache (measured: prompt 37114 -> 35362, i.e.
			// the entire 1752-token tool schema). Whether tools may actually
			// be called is decided by tool_choice alone.
			req.Tools = s.toolDefs
		}
		if useTools {
			req.ToolChoice = "auto"
		} else if len(s.tools) > 0 && !opts.ForceNoTools {
			// Budget exhausted: force a text-only final answer.
			req.ToolChoice = "none"
		}

		if s.logger.DebugEnabled() {
			s.logger.Debug(s.tid, fmt.Sprintf("[session:%s] round %d: api request (%s messages=%d est_tokens=%d tools=%v)",
				s.label, toolRounds+1, s.client.RequestSummary(req), len(s.messages), s.EstimatedTokens(), useTools))
		}
		// P7: progressive snapshots land in <transcript>.partial while this
		// request streams; every transcript append clears it again.
		if s.transcript != nil {
			req.StreamHook = func(phase, text string) {
				_ = s.transcript.WritePartial(PartialRecord{Phase: phase, Text: text, Ts: time.Now().UnixMilli()})
			}
		}
		resp, sentinel, status := s.client.CallWithRetry(req)
		s.APIRequests++
		s.rounds++
		s.notifyProgress()
		if status != "" {
			return "", fmt.Errorf("api error: %s", sentinel)
		}
		if len(resp.Choices) == 0 {
			return "", fmt.Errorf("empty response (no choices)")
		}
		choice := resp.Choices[0]
		MoveLeakedThinking(&choice.Message)
		// T50 退化空响应重试：厂商在高压/异常时可能回一条 finish=length、
		// 0 completion token、无内容/无思考/无工具调用的空消息（真实案例：
		// mermaid-fix 升级会话两轮全空直接 "empty final answer" 失败）。
		// 这种响应不携带任何可用信息，走 nudge 只会再收一次同样的退化
		// 响应；原样重发一次（每次 Run 上限 1 次），仍退化才落 nudge/报错。
		if emptyRetry == 0 && degenerateEmptyResponse(resp, &choice) {
			emptyRetry++
			if s.logger.DebugEnabled() {
				s.logger.Debug(s.tid, fmt.Sprintf("[session:%s] round %d: degenerate empty response (finish=%s, completion=0), retrying once",
					s.label, toolRounds+1, dash(resp.FinishReason)))
			}
			continue
		}
		if s.logger.DebugEnabled() {
			s.logger.Debug(s.tid, fmt.Sprintf("[session:%s] round %d: api response (%.1fs, stream=%v finish=%s content=%d chars reasoning=%d chars tools=%d %s)",
				s.label, toolRounds+1, resp.Elapsed.Seconds(), resp.Streamed, dash(resp.FinishReason),
				len(ContentString(choice.Message)), resp.ReasoningChars, len(choice.Message.ToolCalls), resp.Usage.String()))
			if text := strings.TrimSpace(ContentString(choice.Message)); text != "" {
				s.logger.Debug(s.tid, "[session:"+s.label+"] round "+fmt.Sprint(toolRounds+1)+" content:", truncateForLog(text, 4000))
			}
		}

		s.recordUsage(resp, toolRounds+1, "")

		// T205：模型把工具调用写成了正文（content 形如 {"paths":["skills://",…]}
		// 加伪 bash 调用），并声称"工作区工具在这个会话里不可用"。这种回复没有
		// tool_calls，工具一次都不会执行。这里**只记一条警告、不改行为**：各家
		// 网关的异常形态千奇百怪，按正文特征判失败（T201 曾这么做）会把"模型正
		// 好在说明什么"的正常回复也一起打死，而这类会话人工重试一次就好。警告里
		// 带上厂商报的 prompt 与本地估算，一眼能看出请求是不是被网关改小了。
		if useTools && len(s.tools) > 0 && len(choice.Message.ToolCalls) == 0 && !s.toolProseWarned {
			if text := ContentString(choice.Message); LooksLikeToolProseLeak(text) {
				s.toolProseWarned = true
				reported := 0
				if resp.Usage != nil {
					reported = resp.Usage.PromptTokens
				}
				if s.logger != nil {
					s.logger.LogWarning(s.tid, fmt.Sprintf(
						"[session:%s] 这条回复像「工具调用被写成了正文」（没有 tool_calls、工具一次都没执行；厂商报 prompt %d tokens，本地估算 %d）。若这一轮没有产出，直接重试这一章即可：%s",
						s.label, reported, s.EstimatedTokens(), truncateForLog(strings.TrimSpace(text), 200)))
				}
			}
		}

		// 用户口径（2026-10-22）：模型说"工作区没有工具 / 我访问不了文件"是
		// **幻觉**——工具一直在请求里（tool_choice=auto）。以前只记告警（T205），
		// 结果这种会话静默结束、整章被记成失败。这里纠正一次：把真实工具清单
		// 直接告诉它，并要求它现在就调；仍然拒绝就交给提醒/复盘链路（不在这一
		// 层判死，T205 的规矩不变）。
		if useTools && len(s.tools) > 0 && len(choice.Message.ToolCalls) == 0 && !s.toolAccessNudged {
			if text := ContentString(choice.Message); claimsNoToolAccess(text) {
				s.toolAccessNudged = true
				s.messages = append(s.messages, choice.Message)
				s.appendTranscript(choice.Message)
				names := s.toolNameList(12)
				if s.logger != nil {
					s.logger.LogWarning(s.tid, fmt.Sprintf(
						"[session:%s] 模型声称「工具不可用」，但工具一直在（%s）；已纠正一次并要求现在就调用：%s",
						s.label, names, truncateForLog(strings.TrimSpace(text), 160)))
				}
				nudge := "Your tools ARE available in this session: " + names + ". " +
					"The previous reply claimed they were not — that is incorrect; nothing ran because you did not call them. " +
					"Call the tools now (for a conversion session start with read_file on work:manual.md, then read the chapter markdown)."
				s.messages = append(s.messages, ChatMessage{Role: "user", Content: nudge})
				s.appendTranscript(ChatMessage{Role: "user", Content: nudge})
				continue
			}
		}

		if len(choice.Message.ToolCalls) > 0 && useTools {
			NormalizeToolCallTypes(&choice.Message)
			StripLeakedToolXML(&choice.Message)
			s.messages = append(s.messages, choice.Message)
			s.appendTranscript(choice.Message)

			// Tool-produced images are delivered AFTER every tool message:
			// the OpenAI schema requires the messages directly following an
			// assistant tool_calls turn to be the matching tool responses,
			// so an interleaved user turn makes the next request fail with
			// "insufficient tool messages following tool_calls message".
			var vision []visionTurn
			terminalText := ""

			for _, tc := range choice.Message.ToolCalls {
				if s.logger.DebugEnabled() {
					s.logger.Debug(s.tid, "[session:"+s.label+"] tool call:", tc.Function.Name, tc.Function.Arguments)
				}
				result := s.executeTool(tc)
				if result.Terminal {
					terminalText = result.Text
				}
				if s.logger.DebugEnabled() {
					out := result.Text
					if len(out) > 2000 {
						out = out[:2000] + fmt.Sprintf("...(truncated, %d bytes total)", len(result.Text))
					}
					if result.ImageBase64 != "" {
						out += fmt.Sprintf(" [image: %s, %d bytes b64]", result.ImageMIME, len(result.ImageBase64))
					}
					s.logger.Debug(s.tid, "[session:"+s.label+"] tool result:", tc.Function.Name, out)
				}

				s.messages = append(s.messages, ChatMessage{
					Role:       "tool",
					ToolCallID: tc.ID,
					Content:    result.Text,
				})
				s.appendTranscript(ChatMessage{
					Role:       "tool",
					ToolCallID: tc.ID,
					Content:    result.Text,
				})
				if result.ImageBase64 != "" {
					mime := result.ImageMIME
					if mime == "" {
						mime = "image/png"
					}
					vision = append(vision, visionTurn{
						mime: mime, b64: result.ImageBase64,
						callID: tc.ID, name: tc.Function.Name,
					})
				}
			}
			// Vision feedback: tool images ride a user turn (tool role
			// content is text-only in the OpenAI schema), appended once all
			// tool responses are in place.
			for _, v := range vision {
				s.appendToolImage(v)
			}
			toolRounds++
			// T92：终态回执（submit 收账）——直接结束会话，不再空转一轮。
			if terminalText != "" {
				return terminalText, nil
			}
			continue
		}

		// Tool calls with the tool budget exhausted (some models ignore
		// tool_choice: none): execute them anyway so the transcript stays
		// valid, then force a text-only answer next round.
		if len(choice.Message.ToolCalls) > 0 && len(s.tools) > 0 && !opts.ForceNoTools {
			postBudgetRounds++
			if postBudgetRounds > postBudgetToolRounds {
				return "", fmt.Errorf("model kept calling tools after the tool-round budget was exhausted (%d extra rounds)", postBudgetToolRounds)
			}
			if s.logger.DebugEnabled() {
				s.logger.Debug(s.tid, fmt.Sprintf("[session:%s] round %d: %d tool call(s) after the tool budget — executing them to keep the transcript valid",
					s.label, toolRounds+1, len(choice.Message.ToolCalls)))
			}
			NormalizeToolCallTypes(&choice.Message)
			StripLeakedToolXML(&choice.Message)
			s.messages = append(s.messages, choice.Message)
			s.appendTranscript(choice.Message)
			for _, tc := range choice.Message.ToolCalls {
				result := s.executeTool(tc)
				s.messages = append(s.messages, ChatMessage{
					Role:       "tool",
					ToolCallID: tc.ID,
					Content:    result.Text,
				})
				s.appendTranscript(ChatMessage{
					Role:       "tool",
					ToolCallID: tc.ID,
					Content:    result.Text,
				})
				if result.ImageBase64 != "" {
					mime := result.ImageMIME
					if mime == "" {
						mime = "image/png"
					}
					s.appendToolImage(visionTurn{
						mime: mime, b64: result.ImageBase64,
						callID: tc.ID, name: tc.Function.Name,
					})
				}
			}
			toolRounds++
			continue
		}

		// Final text reply for this turn.
		s.messages = append(s.messages, choice.Message)
		s.appendTranscript(choice.Message)
		content := ContentString(choice.Message)
		if strings.TrimSpace(content) == "" {
			// One nudge before giving up (mirrors img2text behaviour).
			// T35：推动文案只说 "Continue."——长的"请给出最终答案"既改变
			// 模型行为（催促它收尾而不是继续），在转录里也显得突兀。
			s.messages = append(s.messages, ChatMessage{
				Role:    "user",
				Content: "Continue.",
			})
			s.appendTranscript(ChatMessage{
				Role:    "user",
				Content: "Continue.",
			})
			req2 := *req
			req2.Messages = s.messages
			// T159：上一次回复被 max_tokens 截断（finish=length）且正文为空，
			// 说明整个输出预算都被思考吃掉了——同样的预算再问一次只会再撞
			// 一次上限（现场连续两次 8192/8192 全空 → "empty final answer"）。
			// 窗口有余量就把重试预算放大一倍。
			// 现场不是"答案写到一半被截断"，而是**思考把预算吃光、正文一个字
			// 都没吐**：checker 配 8192 时连续两轮 8192/8192 全空，会话判
			// "empty final answer" 直接失败。配置偏小是根因，代码这边只做
			// 兜底（翻倍、受窗口约束），并把"该调哪个键"写进告警。
			if resp.FinishReason == "length" {
				if boosted := s.budgetCeiling(req2.MaxTokens * 2); boosted > req2.MaxTokens {
					if s.logger != nil {
						s.logger.LogWarning(s.tid, fmt.Sprintf(
							"[session:%s] 回复被 max_tokens 截断且无正文（预算是 %d，思考可能把它全吃了）；本次重试提到 %d。长期请调大该会话的 max_tokens",
							s.label, req2.MaxTokens, boosted))
					}
					req2.MaxTokens = boosted
				}
			}
			// Keep the tool definitions (the provider builds its prompt
			// prefix from tools + messages, so dropping them would throw
			// away the whole prefix cache); tool_choice=none is enough to
			// force a text answer.
			req2.ToolChoice = "none"
			if s.logger.DebugEnabled() {
				s.logger.Debug(s.tid, fmt.Sprintf("[session:%s] round %d: nudge request (empty reply, tools disabled)",
					s.label, toolRounds+1))
			}
			resp2, sentinel, status := s.client.CallWithRetry(&req2)
			s.APIRequests++
			if status != "" {
				return "", fmt.Errorf("api error: %s", sentinel)
			}
			if len(resp2.Choices) == 0 {
				return "", fmt.Errorf("empty response after nudge")
			}
			MoveLeakedThinking(&resp2.Choices[0].Message)
			if s.logger.DebugEnabled() {
				s.logger.Debug(s.tid, fmt.Sprintf("[session:%s] nudge response (%.1fs, stream=%v finish=%s content=%d chars %s)",
					s.label, resp2.Elapsed.Seconds(), resp2.Streamed, dash(resp2.FinishReason),
					len(ContentString(resp2.Choices[0].Message)), resp2.Usage.String()))
			}
			s.recordUsage(resp2, toolRounds+1, "nudge")
			s.messages = append(s.messages, resp2.Choices[0].Message)
			s.appendTranscript(resp2.Choices[0].Message)
			content = ContentString(resp2.Choices[0].Message)
			if strings.TrimSpace(content) == "" {
				return "", fmt.Errorf("empty final answer")
			}
		}
		return content, nil
	}
}

// degenerateEmptyResponse reports a provider response that carries no
// usable signal at all: no content, no reasoning, no tool calls, and the
// usage block shows zero completion tokens (the vendor returned nothing).
// Distinct from a legitimately empty text reply (finish=stop with real
// output tokens), which the nudge path handles.
func degenerateEmptyResponse(resp *ChatResponse, choice *ChatResponseChoice) bool {
	if len(choice.Message.ToolCalls) > 0 {
		return false
	}
	if strings.TrimSpace(ContentString(choice.Message)) != "" {
		return false
	}
	if strings.TrimSpace(choice.Message.ReasoningContent) != "" {
		return false
	}
	// 截断（finish=length）由 T159 的"预算翻倍重试"处理，这里不抢它。
	if resp.FinishReason == "length" {
		return false
	}
	// 不再要求 completion tokens == 0：真实案例是 finish=stop、completion
	// 1819 tokens，正文/思考/工具调用三者全空——思考被网关吞掉，会话就此
	// 静默停住（恢复后模型再冒出一个"我没有工具"的幻觉）。这种响应对会话
	// 没有任何推进，原样重发比走 nudge 更对。
	return resp.Usage != nil
}

// executeTool dispatches one tool call, logging and error-wrapping.
func (s *Session) executeTool(tc ToolCall) ToolResult {
	s.ToolInvoked++
	s.notifyProgress()
	tool := s.resolveTool(tc.Function.Name)
	if tool == nil {
		s.logf("[tool:%s] unknown tool（本会话有 %d 个工具）", tc.Function.Name, len(s.tools))
		return ToolResult{Text: s.unknownToolText(tc.Function.Name)}
	}
	if tool.Name() != tc.Function.Name {
		s.logf("[tool:%s] 按别名/大小写归一化到 %s", tc.Function.Name, tool.Name())
	}
	res, err := tool.Execute(tc.Function.Arguments)
	if err != nil {
		// A tool error is handed back to the model (which usually
		// recovers), so it is not a session failure: say so in the log.
		s.logf("[tool:%s] error (已返回模型，会话继续): %v", tool.Name(), err)
		return ToolResult{Text: "TOOL ERROR: " + err.Error()}
	}
	s.logf("[tool:%s] ok (%d chars result)", tool.Name(), len(res.Text))
	return res
}

// normalizedToolName folds a tool name for case- and separator-insensitive
// matching (T273): "Read_File"/"read-file"/"READ FILE" all become "readfile".
// 网关/中转站有时把另一套 agent 的工具面递给模型（实测有 Claude Code 的
// Read/Bash/Grep，也有别家 harness 的 read_session/session_stats），模型照着
// 那套名字调用本会话根本没声明的工具；大小写与分隔符的差别不该让会话卡在
// "unknown tool" 上反复空转。
func normalizedToolName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch r {
		case '_', '-', ' ', '\t', '.':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// toolNameCandidates 列出一次调用可能的规范名：原样，以及去掉命名空间前缀
// （`mcp__docvision__read_file`、`tools/read_file`）后的最后一段。
func toolNameCandidates(name string) []string {
	name = strings.TrimSpace(name)
	out := []string{name}
	for _, sep := range []string{"__", "/", "."} {
		if i := strings.LastIndex(name, sep); i >= 0 && i+len(sep) < len(name) {
			seg := strings.TrimSpace(name[i+len(sep):])
			if seg != "" && seg != name {
				out = append(out, seg)
			}
		}
	}
	return out
}

// resolveTool 决定一次调用该落在哪个工具上（T273）：精确名 → 配置的
// tool_aliases（两边都按归一化比较）→ 归一化后唯一匹配。找不到返回 nil。
//
// 只做名字解析，不翻译参数：别名指到的工具若参数形状不同，工具自己会把缺失
// 的字段报回来（模型据此改参数），这比"unknown tool"有信息量得多。
func (s *Session) resolveTool(name string) Tool {
	candidates := toolNameCandidates(name)
	for _, cand := range candidates {
		for _, t := range s.tools {
			if t.Name() == cand {
				return t
			}
		}
	}
	for _, cand := range candidates {
		nc := normalizedToolName(cand)
		if nc == "" {
			continue
		}
		for alias, target := range s.modelCfg.ToolAliases {
			if normalizedToolName(alias) != nc {
				continue
			}
			if t := s.toolByAnyName(target); t != nil {
				return t
			}
		}
	}
	for _, cand := range candidates {
		if t := s.toolByAnyName(cand); t != nil {
			return t
		}
	}
	return nil
}

// toolByAnyName 按原样或归一化后的唯一匹配找工具；归一化后撞上两个就不猜。
func (s *Session) toolByAnyName(name string) Tool {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	for _, t := range s.tools {
		if t.Name() == name {
			return t
		}
	}
	want := normalizedToolName(name)
	if want == "" {
		return nil
	}
	var hit Tool
	for _, t := range s.tools {
		if normalizedToolName(t.Name()) != want {
			continue
		}
		if hit != nil {
			return nil
		}
		hit = t
	}
	return hit
}

// unknownToolText 是"没这个工具"的回执（T273）：把本会话真正可用的工具名列
// 出来，再给一个相似名字的建议。模型只要能看到清单，通常下一轮就换对了——
// 以前只有一句 "unknown tool Grep"，它只能再猜一次。
func (s *Session) unknownToolText(name string) string {
	names := make([]string, 0, len(s.tools))
	for _, t := range s.tools {
		names = append(names, t.Name())
	}
	sort.Strings(names)
	msg := "TOOL ERROR: unknown tool " + name
	if best := suggestToolName(name, names); best != "" {
		msg += "（想找的可能是 " + best + "）"
	}
	msg += "；本会话可用的工具：" + strings.Join(names, ", ")
	return msg
}

// suggestToolName 在可用工具名里找一个最像的（T273）：归一化后的前缀包含
// （Read → read_file）或编辑距离 ≤2（grep → grep）。找不到就返回空。
func suggestToolName(name string, names []string) string {
	want := normalizedToolName(name)
	if want == "" {
		return ""
	}
	best, bestDist := "", 1<<30
	for _, cand := range names {
		c := normalizedToolName(cand)
		if c == "" || c == want {
			continue
		}
		d := editDistance(want, c)
		close := strings.HasPrefix(c, want) || strings.HasPrefix(want, c) || d <= 2
		if !close || d >= bestDist {
			continue
		}
		best, bestDist = cand, d
	}
	return best
}

// editDistance 是 Levenshtein 距离（只用于建议，不追求性能）。
func editDistance(a, b string) int {
	ar, br := []rune(a), []rune(b)
	prev := make([]int, len(br)+1)
	cur := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		cur[0] = i
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			cur[j] = min3(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(br)]
}

func min3(a, b, c int) int {
	if b < a {
		a = b
	}
	if c < a {
		a = c
	}
	return a
}

func (s *Session) logf(format string, args ...interface{}) {
	if s.logger == nil {
		return
	}
	s.logger.Log(s.tid, "["+s.label+"] "+fmt.Sprintf(format, args...))
}

// EstimatedTokens reports the current request size estimate. The system
// prompt and the tool definitions are part of every request and they are
// NOT small (a full LaTeX tool set costs ~1.8k tokens), so leaving them out
// underestimated the real prompt by tens of thousands of tokens.
func (s *Session) EstimatedTokens() int {
	total := s.promptTextTokens()
	for _, m := range s.messages {
		total += messageImageTokens(s.modelName(), m)
	}
	return total
}

// promptTextTokens is the text-only half of EstimatedTokens: system prompt,
// tool definitions and every message without its images. The usage line stores
// it so the preview can subtract the text growth from a prompt_tokens delta and
// get the measured per-image cost.
func (s *Session) promptTextTokens() int {
	total := textTokens(s.system)
	if len(s.toolDefs) > 0 {
		if raw, err := json.Marshal(s.toolDefs); err == nil {
			total += textTokens(string(raw))
		}
	}
	for _, m := range s.messages {
		total += messageTextTokens(m)
	}
	return total
}

// modelName is the wire model id this session talks to; it selects the
// per-model image estimate. Empty when the session has no client (hand-built
// sessions in tests) and then falls back to the global estimate.
func (s *Session) modelName() string {
	if s.client == nil {
		return ""
	}
	return s.client.Model()
}

// snapshotRequest records what the request about to be sent contains: the local
// size estimate (for the compaction threshold) plus the text-only estimate and
// the image count that the usage line carries. extraText is request-only
// content that is not in s.messages (the compaction instruction).
func (s *Session) snapshotRequest(extraText string) {
	extra := textTokens(extraText)
	s.estBeforeRequest = s.EstimatedTokens() + extra
	s.reqTextTokens = s.promptTextTokens() + extra
	s.reqImages = 0
	for _, m := range s.messages {
		s.reqImages += messageImageCount(m)
	}
}

// observePromptSize 用厂商返回的真实 prompt_tokens 校准本地估算。
// estBefore 是发请求前的 EstimatedTokens()。厂商侧还有估算看不见的
// 开销（图片按像素编码、每轮包装、reasoning 回传），实测普遍是估算的
// 2~4 倍；不校准就会像现场那样"估算 66k、实际 132k"，压缩阈值永远
// 够不着。系数夹在 [1, 10] 之间，避免单次异常值把阈值推到天上。
func (s *Session) observePromptSize(estBefore, actual int) {
	if actual <= 0 {
		return
	}
	s.lastPromptTokens = actual
	if estBefore <= 0 {
		return
	}
	ratio := float64(actual) / float64(estBefore)
	if ratio < 1 {
		ratio = 1
	}
	if ratio > 10 {
		ratio = 10
	}
	s.calibNum, s.calibDen = ratio, 1
}

// CurrentTokens 是压缩阈值判断使用的规模，取三者最大：
// ① 本地估算；② 标定后的估算（估算 × 实测/估算比）；③ 最近一次厂商实测的
// prompt_tokens。③ 是"下一次请求至少这么大"的硬下限——本地估算漏算的
// 开销（图片按像素编码、每轮包装）再多，厂商的数字不会骗人。裁剪或压缩
// 之后历史真的变小了，这两个值都会被清掉/重算，所以不会把旧的大值钉住。
// outputBudget 把本轮的 max_tokens 压到窗口装得下的程度。
//
// 厂商的窗口是 prompt + max_tokens 之和，而 max_tokens 是固定配置：真实
// 事故（2026-10-17 某项目整组核验）窗口 262144、max_tokens=131072，会话
// 聊了十几分钟把 prompt 推到 13 万以上，于是每一轮都被 400 打回——
// "This model's maximum context length is 262144 tokens. However, you
// requested 131072 output tokens and your prompt contains at least 131073
// input tokens"。压缩阈值只管输入规模，管不到"输入 + 输出"这条硬上限，
// 所以必须在这里让路：输入越大，输出预算越小。
func (s *Session) outputBudget() int {
	out := sessionOutputBudget(s.tuning.MaxTokens, s.tuning.ContextLimit, s.CurrentTokens())
	if out < s.tuning.MaxTokens && !s.budgetTrimmed {
		s.budgetTrimmed = true
		s.logf("[context] 输出预算 %d → %d：窗口 %d、当前上下文 %d（厂商按 prompt+max_tokens 计窗口）",
			s.tuning.MaxTokens, out, s.tuning.ContextLimit, s.CurrentTokens())
	}
	return out
}

// budgetCeiling clamps a desired output budget to what the model window can
// still hold. Used when a reply was truncated by max_tokens and the retry
// needs more room than the configured budget (T159). Returns want unchanged
// when no window is configured; returns <= current when there is no room.
func (s *Session) budgetCeiling(want int) int {
	if want <= 0 {
		return 0
	}
	limit := s.tuning.ContextLimit
	if limit <= 0 {
		return want
	}
	margin := limit / 50
	if margin < 1024 {
		margin = 1024
	}
	room := limit - s.CurrentTokens() - margin
	if room <= 0 {
		return 0
	}
	if want > room {
		return room
	}
	return want
}

// sessionOutputBudget is the pure rule behind outputBudget: leave the
// configured budget alone when it already fits, otherwise give the input the
// room it needs. maxOut <= 0 or limit <= 0 means "no cap configured".
func sessionOutputBudget(maxOut, limit, prompt int) int {
	if maxOut <= 0 || limit <= 0 {
		return maxOut
	}
	// 留 2%（至少 1024）给估算误差：本地估算比厂商实测小是常态。
	margin := limit / 50
	if margin < 1024 {
		margin = 1024
	}
	avail := limit - prompt - margin
	if avail < 512 {
		avail = 512
	}
	if avail >= maxOut {
		return maxOut
	}
	return avail
}

func (s *Session) CurrentTokens() int {
	est := s.EstimatedTokens()
	best := est
	if s.calibDen > 0 && s.calibNum > 0 {
		if c := int(float64(est) * s.calibNum / s.calibDen); c > best {
			best = c
		}
	}
	if s.lastPromptTokens > best {
		best = s.lastPromptTokens
	}
	return best
}

// forgetMeasuredPromptSize 在历史真的被缩小（本地裁剪 / AI 摘要）之后清掉
// 实测值：那一轮请求的规模已经不代表现在的上下文，留着会让阈值判断虚高。
func (s *Session) forgetMeasuredPromptSize() {
	s.lastPromptTokens = 0
	s.calibNum, s.calibDen = 0, 0
}

// noteContextGrowth logs once at half and once at 80% of the configured
// window, so "the session is getting huge" is visible without --debug.
func (s *Session) noteContextGrowth(est, limit int) {
	if limit <= 0 || est <= 0 {
		return
	}
	pct := est * 100 / limit
	measured := ""
	if s.lastPromptTokens > 0 {
		measured = fmt.Sprintf("（上次请求厂商实测 prompt=%d）", s.lastPromptTokens)
	}
	if s.contextNoteStep < 50 && pct >= 50 {
		s.contextNoteStep = 50
		s.logf("[context] 估算 %d tokens%s = 窗口(%d) 的 %d%%", est, measured, limit, pct)
		return
	}
	if s.contextNoteStep < 80 && pct >= 80 {
		s.contextNoteStep = 80
		s.logf("[context] 估算 %d tokens%s = 窗口(%d) 的 %d%%，接近压缩阈值", est, measured, limit, pct)
	}
}

// pruneHistory shortens the conversation WITHOUT calling the model: long
// tool results are cut to head+tail and older images are replaced by a text
// placeholder (the record of what was inspected survives, the pixels do
// not). It returns how many messages it changed. This is the first of two
// compaction stages — an AI summary is only paid for when local pruning is
// not enough.
func (s *Session) pruneHistory() int {
	maxChars := s.tuning.PruneToolCharsLimit()
	keepImages := s.tuning.KeepImagesCount()
	if maxChars <= 0 && keepImages < 0 {
		return 0
	}
	// Which image-bearing messages are recent enough to keep?
	// (Long tool results are cut to half-head + quarter-tail of the
	// configured budget, so a just-over-threshold result still loses a
	// quarter of its length and a 64 KB read_file loses ~95%.)
	// (Long tool results are cut to half-head + quarter-tail of the
	// configured budget below, so a just-over-threshold result still loses
	// a quarter of its length and a 64 KB read_file loses ~95%.)
	keepFrom := 0
	if keepImages >= 0 {
		seen := 0
		for i := len(s.messages) - 1; i >= 0; i-- {
			if !hasImage(s.messages[i]) {
				continue
			}
			seen++
			if seen > keepImages {
				keepFrom = i + 1
				break
			}
		}
	}
	changed := 0
	for i := range s.messages {
		m := &s.messages[i]
		if maxChars > 0 {
			if text, ok := m.Content.(string); ok && m.Role == "tool" && len(text) > maxChars {
				head := maxChars / 2
				tail := maxChars / 4
				m.Content = fmt.Sprintf("%s\n[... %d characters pruned by docvision (local, no model call) ...]\n%s",
					text[:head], len(text)-head-tail, text[len(text)-tail:])
				changed++
			}
		}
		if keepImages >= 0 && i < keepFrom && hasImage(*m) {
			parts, ok := m.Content.([]map[string]interface{})
			if !ok {
				continue
			}
			var b strings.Builder
			imgs := 0
			for _, part := range parts {
				if t, ok := part["text"].(string); ok && t != "" {
					b.WriteString(t)
					b.WriteString("\n")
					continue
				}
				if _, ok := part["image_url"].(map[string]string); ok {
					imgs++
				}
			}
			note := fmt.Sprintf("[%d image(s) attached here are no longer carried in the context; call view_image/view_pdf again if you need to look at them.]", imgs)
			m.Content = strings.TrimSpace(b.String() + "\n" + note)
			changed++
		}
	}
	return changed
}

// pruneModelImages enforces the provider limit configured on the model. It is
// intentionally separate from SessionTuning.KeepImages: the latter is a local
// history-retention preference, while this is a hard per-request provider cap.
func (s *Session) pruneModelImages() int {
	if s.maxImages <= 0 {
		return 0
	}
	total := 0
	for _, m := range s.messages {
		total += messageImageCount(m)
	}
	if total <= s.maxImages {
		return 0
	}
	removed := 0
	for i := range s.messages {
		if total <= s.maxImages {
			break
		}
		n := stripMessageImages(&s.messages[i])
		if n > 0 {
			total -= n
			removed += n
		}
	}
	return removed
}

func stripMessageImages(m *ChatMessage) int {
	parts, ok := m.Content.([]map[string]interface{})
	if !ok {
		return 0
	}
	var b strings.Builder
	imgs := 0
	for _, part := range parts {
		if t, ok := part["text"].(string); ok && t != "" {
			b.WriteString(t)
			b.WriteString("\n")
			continue
		}
		if isImagePart(part) {
			imgs++
		}
	}
	if imgs == 0 {
		return 0
	}
	m.Content = strings.TrimSpace(b.String() + fmt.Sprintf("\n[%d image(s) omitted by the model's max_images request limit; call view_image/view_pdf again if needed.]", imgs))
	return imgs
}

func isImagePart(part map[string]interface{}) bool {
	if _, ok := part["image_url"].(map[string]string); ok {
		return true
	}
	_, ok := part["image_url"].(map[string]interface{})
	return ok
}

// hasImage reports whether a message carries an attached image.
func hasImage(m ChatMessage) bool {
	parts, ok := m.Content.([]map[string]interface{})
	if !ok {
		return false
	}
	for _, part := range parts {
		if isImagePart(part) {
			return true
		}
	}
	return false
}

// ReplayWeight summarizes how heavy a replayed history is in memory: how many
// images it carries and how many bytes their data URLs occupy. Resuming a book
// restores a dozen transcripts at once, each re-reading its images from media/
// as base64 data URLs — that is the memory spike behind "已杀死" (SIGKILL) on
// startup (T162), so the resume log names the cost per session instead of
// leaving it invisible.
//
// Base64 is ~4/3 of the file size; the byte count here is the data-URL length,
// which is exactly what the process holds.
func ReplayWeight(msgs []ChatMessage) (images int, bytes int64) {
	for _, m := range msgs {
		parts, ok := m.Content.([]map[string]interface{})
		if !ok {
			continue
		}
		for _, part := range parts {
			if !isImagePart(part) {
				continue
			}
			images++
			bytes += int64(imagePartURLLen(part))
		}
	}
	return images, bytes
}

// imagePartURLLen returns the length of an image part's URL string whether it
// was stored as map[string]string or map[string]interface{}.
func imagePartURLLen(part map[string]interface{}) int {
	switch v := part["image_url"].(type) {
	case map[string]string:
		return len(v["url"])
	case map[string]interface{}:
		if s, ok := v["url"].(string); ok {
			return len(s)
		}
	}
	return 0
}

// maybeCompact triggers AI-driven compaction when the conversation
// approaches the configured context window. The system prompt is kept;
// the rest of the transcript is replaced by one summary message.
func (s *Session) maybeCompact() error {
	limit := s.tuning.ContextLimit
	if limit <= 0 {
		return nil
	}
	at := s.tuning.CompactionAt
	if at <= 0 || at > 1 {
		at = 0.85
	}
	now := s.CurrentTokens()
	// Surface context growth in the PLAIN log (no --debug needed). The bug
	// this whole guard had was invisible precisely because every number
	// about the request size lived in debug output: the run reached 324k
	// tokens with a 128K window and the log said nothing at all.
	s.noteContextGrowth(now, limit)
	if now < int(float64(limit)*at) {
		return nil
	}
	// 一张小窗口 + 一条本身就超阈值的尾巴（系统提示词/原始任务/最近 8 条）
	// 会让"压完还是超阈值"成为常态。此时若每轮都再花钱摘要一次，就是持续
	// 重复付费且几乎压不动——只有在上次压缩之后又涨了 20% 才值得再压。
	if s.lastCompactTokens > 0 && now < s.lastCompactTokens*6/5 {
		return nil
	}
	// Stage 1: local pruning (free).
	before := now
	if n := s.pruneHistory(); n > 0 {
		now := s.CurrentTokens()
		s.logf("[compact] 本地裁剪：%d 条消息，估算 %d → %d tokens（未调用模型）", n, before, now)
		if now < int(float64(limit)*at) {
			s.Prunes++
			// 注意：这里**不**清掉厂商实测值。裁剪只动本地历史，而实测
			// 值是"上一次请求厂商真的发了多少"——清掉它就会退回"只看
			// 估算"，又变成估算说够小、实则超窗。下一次响应的实测值会
			// 自动刷新成裁剪后的真实规模。
			return nil
		}
	}
	if len(s.messages) <= 2 {
		return nil // nothing to compact beyond the system prompt
	}
	// Stage 2: the conversation is still too large — pay for an AI summary.
	did, err := s.compact()
	if err != nil {
		return err
	}
	if !did {
		// 没有可摘要的中段（任务与保留的最近 N 条之间是空的）：这次不是
		// 一次压缩，不能记账、也不能把 lastCompactTokens 当成压缩后规模。
		s.logf("[compact] 无需摘要（任务与最近 %d 条之间没有内容）；上下文仍偏大", compactKeepTail)
		return nil
	}
	s.Compactions++
	s.forgetMeasuredPromptSize()
	s.lastCompactTokens = s.CurrentTokens()
	s.logf("[compact] history compacted; now ~%d tokens", s.lastCompactTokens)
	return nil
}

// compactedMarker prefixes the replacement note written by compact; it is
// also used to collapse a transcript on resume (see LoadTranscript) — keep
// it as the note's FIRST line so both new and old notes stay detectable.
const compactedMarker = "=== COMPRESSED SESSION CONTEXT"

// checkpointNote renders the compaction replacement note (T21): DSH 式检查点
// ——说明文字 + XML 标签包裹，给继续工作的模型明确语义（这是背景、不要复述、
// 直接接着干），不再只是裸摘要。首行 marker 供 LoadTranscript 的 HasPrefix 折叠。
func checkpointNote(summary string) string {
	return compactedMarker + " ===\n<compacted-summary>\n" +
		"This is an automatically generated checkpoint condensing an earlier span of the conversation to free up context. " +
		"Treat the captured context as established background and build on it without restating it. " +
		"Continue the task directly from the messages that follow, without acknowledging this checkpoint.\n\n" +
		"<summary>\n" + summary + "\n</summary>\n</compacted-summary>"
}

// compactKeepTail is how many of the most recent messages stay verbatim
// across a compaction; everything between the original task and this tail
// is summarised. Keeping real recent turns (instead of a summary only) is
// what makes a resumed session actually continue working.
const compactKeepTail = 8

// compact rewrites the transcript at a turn boundary: the system prompt and
// the original task stay verbatim, the most recent turns stay verbatim, and
// everything in between is replaced by one AI-written continuation note.
//
// The summary request is append-only — it reuses the current conversation
// as-is and adds one instruction — so the provider's prefix cache stays
// warm. The previous implementation embedded the whole transcript into a
// single fresh user message, which paid full price for a new (often
// 100k+ token) prefix and re-sent every base64 image.
// compact 用一次 AI 摘要替换"任务与最近若干条之间"的中段历史。返回值
// 表示**真的压了**（false = 会话还短、没有可摘要的中段，调用方不得按
// 已压缩记账）。
func (s *Session) compact() (bool, error) {
	head := 0
	if len(s.messages) > 0 && s.messages[0].Role == "system" {
		head = 1
	}
	// Keep the original task turn verbatim right after the system prompt.
	headEnd := head
	if headEnd < len(s.messages) && s.messages[headEnd].Role == "user" {
		headEnd++
	}
	tailStart := len(s.messages) - compactKeepTail
	if tailStart < headEnd {
		tailStart = headEnd
	}
	// Never start the kept tail on a tool result: its assistant tool_calls
	// turn must come with it, otherwise the replayed history is invalid.
	for tailStart > headEnd && s.messages[tailStart].Role == "tool" {
		tailStart--
	}
	if tailStart-headEnd <= 0 {
		// 会话还短（任务与"保留的最近 N 条"之间没有内容）：不做摘要。
		// 返回 false 而不是 nil——调用方曾无条件 Compactions++，于是
		// "压缩次数"统计里混进了根本没发生的压缩。
		return false, nil
	}
	tail := make([]ChatMessage, len(s.messages)-tailStart)
	copy(tail, s.messages[tailStart:])

	instruction := strings.Join([]string{
		"=== CONTEXT COMPACTION REQUEST ===",
		"Summarise the work done so far in this session as a COMPACT but COMPLETE continuation note",
		fmt.Sprintf("covering everything up to (but NOT including) the last %d messages.", len(tail)),
		"Rules:",
		"- Keep: the task definition, all confirmed decisions, final artefacts (the exact code, commands, file paths, ids, numbers already produced), current progress and the remaining steps.",
		"- Drop: intermediate tool dumps, failed drafts, verbose reasoning, duplicate content.",
		"- Keep exact strings (code, identifiers, paths) that are still referenced later.",
		"- Do NOT summarise or repeat the last messages: they stay in the conversation as-is.",
		"Respond with the note only, no preamble.",
	}, "\n")

	s.snapshotRequest(instruction)
	req := &ChatRequest{
		Model:     s.client.Model(),
		Messages:  append(append([]ChatMessage{}, s.messages...), ChatMessage{Role: "user", Content: instruction}),
		MaxTokens: 8192,
		// 温度不硬编码（曾写死 0.1 想要"确定的摘要"）：只允许 temperature=1
		// 的模型（kimi-k2.8 等）会直接 400、压缩失败拖死会话（真实缺陷，
		// 终审 SESSION_API_ERROR）。留 0 = 用该模型条目配置的温度。
	}
	if s.logger.DebugEnabled() {
		s.logger.Debug(s.tid, fmt.Sprintf("[session:%s] [compact] summary request (append-only, %s messages=%d keep_tail=%d)",
			s.label, s.client.RequestSummary(req), len(req.Messages), len(tail)))
	}
	resp, sentinel, status := s.client.CallWithRetry(req)
	if status != "" {
		return false, fmt.Errorf("summary request failed: %s", sentinel)
	}
	if len(resp.Choices) == 0 {
		return false, fmt.Errorf("empty summary response")
	}
	summary := ContentString(resp.Choices[0].Message)
	if strings.TrimSpace(summary) == "" {
		return false, fmt.Errorf("empty summary content")
	}
	if s.logger.DebugEnabled() {
		s.logger.Debug(s.tid, fmt.Sprintf("[session:%s] [compact] summary response (%.1fs, %d chars %s)",
			s.label, resp.Elapsed.Seconds(), len(summary), resp.Usage.String()))
	}

	s.recordUsage(resp, s.rounds, "compact")
	note := checkpointNote(summary)
	rebuilt := make([]ChatMessage, 0, headEnd+1+len(tail))
	rebuilt = append(rebuilt, s.messages[:headEnd]...)
	rebuilt = append(rebuilt, ChatMessage{Role: "user", Content: note})
	rebuilt = append(rebuilt, tail...)
	s.messages = rebuilt
	s.appendTranscript(ChatMessage{Role: "user", Content: note})
	// On disk the tail arrived BEFORE this note (messages are appended live
	// as they happen), and LoadTranscript drops everything older than the
	// newest note — so a resumed session lost exactly the two things
	// compaction promised to keep: the original task and the recent turns.
	// Re-append both AFTER the note so the replayed history equals the
	// in-memory one (the system prompt is excluded: SetMessages re-inserts
	// it at the front, and a system line mid-conversation would break it).
	for _, m := range s.messages[:headEnd] {
		if m.Role == "system" {
			continue
		}
		s.appendTranscript(m)
	}
	for _, m := range tail {
		s.appendTranscript(m)
	}
	return true, nil
}

// messageTokens estimates what one message costs under the rule that applies to
// `model`: its text plus one estimate per attached image. The image half needs
// the model because vision endpoints bill images differently (fixed per image
// vs. scaling with the pixel grid), so the rule is per model.
//
// messageTokens 必须覆盖请求体里真正发出去的一切：除了 Content，
// 历史里回传的 reasoning_content（GLM 保留式思考）与 tool_calls 的
// 函数名/参数 JSON 同样占 token——它们曾经完全不计入，是估算偏低
// 数倍的主因之一。
func messageTokens(m ChatMessage, model string) int {
	return messageTextTokens(m) + messageImageTokens(model, m)
}

// messageTextTokens is the text half of one message.
func messageTextTokens(m ChatMessage) int {
	total := 0
	switch c := m.Content.(type) {
	case string:
		total += textTokens(c)
	case []map[string]interface{}:
		for _, part := range c {
			if t, ok := part["type"].(string); ok && t == "image_url" {
				continue // images are counted by messageImageTokens
			}
			if t, ok := part["text"].(string); ok {
				total += textTokens(t)
			}
		}
	default:
		if raw, err := json.Marshal(m.Content); err == nil {
			total += textTokens(string(raw))
		}
	}
	total += textTokens(m.ReasoningContent)
	for _, tc := range m.ToolCalls {
		total += textTokens(tc.Function.Name) + textTokens(tc.Function.Arguments)
	}
	return total
}

// messageImageCount is how many images one message carries.
func messageImageCount(m ChatMessage) int {
	n := 0
	if parts, ok := m.Content.([]map[string]interface{}); ok {
		for _, part := range parts {
			if t, ok := part["type"].(string); ok && t == "image_url" {
				n++
			}
		}
	}
	return n
}

// messageImageTokens is the local estimate of every image of one message under
// the rule that applies to `model`: the per-image value computed when the image
// was attached (from its dimensions), or the rule's constant when the message
// carries none (hand-built messages, transcripts from before the field existed).
func messageImageTokens(model string, m ChatMessage) int {
	est := EstimateForModel(model)
	total := 0
	idx := 0
	if parts, ok := m.Content.([]map[string]interface{}); ok {
		for _, part := range parts {
			if t, ok := part["type"].(string); ok && t == "image_url" {
				if idx < len(m.ImageTokens) && m.ImageTokens[idx] > 0 {
					total += m.ImageTokens[idx]
				} else {
					total += est.PerImage(0, 0)
				}
				idx++
			}
		}
	}
	return total
}

func textTokens(s string) int {
	cjk := 0
	other := 0
	for _, r := range s {
		if r > 0x2E00 {
			cjk++
		} else {
			other++
		}
	}
	return cjk + other/4 + 8
}

// EffectiveToolRounds returns the concrete tool-round budget for a
// tuning block. Values <= 0 mean UNLIMITED (the user explicitly opted
// out of a cap; there is no hidden safety limit).
func EffectiveToolRounds(t config.SessionTuning) int {
	return t.MaxToolRounds
}

// dash renders an empty string as "-" for log lines.
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// truncateForLog bounds a string for debug log lines.
func truncateForLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("...(truncated, %d bytes total)", len(s))
}

/* ---------- 模型级并发闸门（T179） ---------- */

var (
	modelSlotMu    sync.Mutex
	modelSlotLimit = map[string]int{}
	modelSlots     = map[string]chan struct{}{}
)

/*
 * SetModelConcurrency 安装「按厂商模型名」的在途会话上限（0 或缺失 = 不限）。
 * 由进程启动时按配置调一次；传空 map 表示全部放开。同名模型只有一个池子，
 * 所以转换 / 核对 / 样式修复这些不同阶段只要落到同一个模型上，就共用这个数。
 */
func SetModelConcurrency(limits map[string]int) {
	modelSlotMu.Lock()
	defer modelSlotMu.Unlock()
	next := make(map[string]int, len(limits))
	for name, n := range limits {
		if name != "" && n > 0 {
			next[name] = n
		}
	}
	modelSlotLimit = next
	modelSlots = map[string]chan struct{}{}
}

// acquireModelSlot 取一个该模型的会话槽位；返回 nil 表示这个模型不限。
func acquireModelSlot(model string) func() {
	if model == "" {
		return nil
	}
	modelSlotMu.Lock()
	limit, ok := modelSlotLimit[model]
	if !ok {
		modelSlotMu.Unlock()
		return nil
	}
	ch, ok := modelSlots[model]
	if !ok {
		ch = make(chan struct{}, limit)
		modelSlots[model] = ch
	}
	modelSlotMu.Unlock()
	ch <- struct{}{}
	return func() { <-ch }
}

// ModelConcurrencyLimits 返回当前安装的上限（报表/日志用）。
func ModelConcurrencyLimits() map[string]int {
	modelSlotMu.Lock()
	defer modelSlotMu.Unlock()
	out := make(map[string]int, len(modelSlotLimit))
	for k, v := range modelSlotLimit {
		out[k] = v
	}
	return out
}

// claimsNoToolAccess 判断这条正文是不是在声称"工具/工作区不可用"。
// 真实案例（P58 上线后）：子章节会话被厂商空回复打断，恢复后只回一句
// "the chapter workspace tools are not available in this session" 就收尾，
// 而工具一直在请求里。这是幻觉，要纠正，不是"会话做不到"。
func claimsNoToolAccess(text string) bool {
	t := strings.ToLower(strings.Join(strings.Fields(text), " "))
	if t == "" {
		return false
	}
	toolish := strings.Contains(t, "tool") || strings.Contains(t, "workspace") ||
		strings.Contains(t, "file system") || strings.Contains(t, "filesystem") ||
		strings.Contains(t, "工具") || strings.Contains(t, "工作区")
	if !toolish {
		return false
	}
	for _, pat := range []string{
		"not available", "unavailable", "not accessible", "cannot access", "can't access",
		"don't have access", "do not have access", "no access", "not enabled",
		"没有可用的工具", "工具不可用", "无法访问工具", "无法访问工作区", "没有工具",
	} {
		if strings.Contains(t, pat) {
			return true
		}
	}
	return false
}

// toolNameList 给纠正文案用的工具名清单（最多 n 个）。
func (s *Session) toolNameList(n int) string {
	names := make([]string, 0, len(s.tools))
	for _, t := range s.tools {
		names = append(names, t.Name())
		if n > 0 && len(names) >= n {
			break
		}
	}
	if len(names) == 0 {
		return "（无）"
	}
	return strings.Join(names, ", ")
}
