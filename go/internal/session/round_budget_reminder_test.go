package session

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"mineru-tools/internal/config"
)

// 轮次预算提醒 × 压缩覆盖回归（compare-figure 0.3.1 修复回迁）。
//
// Run() 的提醒槽位按切片下标原地替换；compact() 会把 s.messages 重建为
// 「系统 + 原始任务 + 压缩笔记 + 保留尾 8 条」。旧下标在重建后的列表里
// 可能仍在界内、却指向别的消息——修复前的 remind() 会把那条消息（这里
// 构造成一个保留的 tool 结果）静默覆盖成预算文案；修复后提醒消息带
// roundBudget 私有标记，替换前校验标记，失败则追加新提醒。
//
// 时序（max_tool_rounds=40、warn_ratio=0.1 → warnFrom=4）：
//
//	第 1–4 轮：每轮 1 次工具调用（小结果）。第 4 轮结束、循环顶 5 时
//	  提醒首次落位：reminderIdx=10，len(messages)=11。
//	第 5 轮：服务器回**一条带 3 个 tool_calls** 的 assistant，3 个回执各
//	  带独立标记（RESULT-A/B/C）。len=15，reminderIdx 仍是 10。
//	循环顶 6：压缩触发（第 5 次响应报实测 prompt_tokens=90000）。
//	  tailStart=15-8=7 落在 tool 结果上 → 回退到 6（assistant），
//	  保留尾 = 原始下标 6..14；重建列表 = 2(系统+任务)+1(笔记)+9 = 12 条。
//	  旧下标 10 落在重建列表的 RESULT-B 那条 tool 结果上——这正是
//	  「界内但指向别的消息」的危险位置。
//	循环顶 6 继续触发 remind：修复前 → RESULT-B 被预算文案顶掉；
//	  修复后 → 标记校验失败、追加新提醒，三份结果与压缩笔记原样存活。
func TestRoundBudgetReminderDoesNotOverwriteRetainedToolResult(t *testing.T) {
	streamOff := false
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		n := atomic.AddInt32(&requests, 1)
		body := string(raw)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body, "=== CONTEXT COMPACTION REQUEST ===") {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"COMPACT SUMMARY"}}],"usage":{"prompt_tokens":300,"completion_tokens":50}}`)
			return
		}
		usage := ""
		if n == 5 {
			// 实测值远超窗口：保证下一轮循环顶必然触发压缩（不依赖估算器）。
			usage = `,"usage":{"prompt_tokens":90000,"completion_tokens":10}`
		}
		if n < 5 {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c`+fmt.Sprint(n)+`","type":"function","function":{"name":"budget_echo","arguments":"{}"}}]}}]`+usage+`}`)
			return
		}
		if n == 5 {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[`+
				`{"id":"c5a","type":"function","function":{"name":"budget_echo","arguments":"{}"}},`+
				`{"id":"c5b","type":"function","function":{"name":"budget_echo","arguments":"{}"}},`+
				`{"id":"c5c","type":"function","function":{"name":"budget_echo","arguments":"{}"}}]}}]`+usage+`}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
	}))
	defer srv.Close()

	client := NewClient(config.ModelConfig{BaseURL: srv.URL, APIKey: "k", Model: "m", Stream: &streamOff})
	tuning := config.SessionTuning{
		ContextLimit:        4000,
		CompactionAt:        0.85,
		PruneToolChars:      0, // 关本地裁剪，逼出 AI 摘要路径
		KeepImages:          -1,
		MaxToolRounds:       40,
		ToolRoundsWarnRatio: 0.1,
	}
	s := NewSession(client, config.ModelConfig{Model: "m"}, tuning, "SYS",
		[]Tool{&budgetEchoTool{}}, testLogger(t), 1, "budget-reminder")
	if _, err := s.Run(RunOptions{UserText: "keep calling budget_echo"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if s.Compactions == 0 {
		t.Fatalf("fixture did not reproduce: compaction never ran")
	}

	hay := messagesText(s.messages)
	// 三份工具回执必须原样存活；修复前 RESULT-B 会被预算文案顶掉。
	for _, needle := range []string{"RESULT-A", "RESULT-B", "RESULT-C"} {
		if !strings.Contains(hay, needle) {
			t.Fatalf("retained tool result marker %q was overwritten by a stale round-budget reminder", needle)
		}
	}
	// 压缩笔记也是可能的被覆盖目标，必须原样存活且只有一份。
	if strings.Count(hay, "=== COMPRESSED SESSION CONTEXT") != 1 {
		t.Fatalf("compaction note missing or duplicated:\n%.2000s", hay)
	}
}

// budgetEchoTool 前 4 次回短文本；一轮 3 次调用时依次回三份带独立标记的
// 长文本——单轮多工具结果正是把"预算提醒"挤出压缩保留尾对齐位置的构造。
type budgetEchoTool struct{ calls int32 }

func (t *budgetEchoTool) Name() string { return "budget_echo" }
func (t *budgetEchoTool) Definition() map[string]any {
	return map[string]any{"type": "function", "function": map[string]any{
		"name": "budget_echo", "description": "echo", "parameters": map[string]any{"type": "object"},
	}}
}
func (t *budgetEchoTool) Execute(_ string) (ToolResult, error) {
	n := atomic.AddInt32(&t.calls, 1)
	if n <= 4 {
		return ToolResult{Text: "small"}, nil
	}
	marker := []string{"RESULT-A", "RESULT-B", "RESULT-C"}[int(n-5)%3]
	return ToolResult{Text: marker + "\n" + strings.Repeat(marker[len(marker)-1:], 8000)}, nil
}

// messagesText 渲染消息表里模型可见的文本内容（不含图片部件）。
func messagesText(messages []ChatMessage) string {
	var b strings.Builder
	for _, m := range messages {
		if s, ok := m.Content.(string); ok {
			b.WriteString(s)
			b.WriteString("\n")
			continue
		}
		if parts, ok := m.Content.([]map[string]interface{}); ok {
			for _, p := range parts {
				if text, ok := p["text"].(string); ok {
					b.WriteString(text)
					b.WriteString("\n")
				}
			}
		}
	}
	return b.String()
}
