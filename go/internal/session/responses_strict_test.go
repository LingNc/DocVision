package session

// 回迁 compare-figure 0.3.1 的两处会话层修复（shared task-1）：
// ① Responses 协议工具出线显式携带 strict（缺省 false，显式 true 才透传
//    true）——Responses 的 function 工具 strict 缺省倾向 true，不发这个
//    字段网关一侧可能把全部参数强制成 required（上游 go/session/client.go
//    的"Keep optional parameters optional"处理）。
// ② 轮次预算提醒私有标记：compact() 重建消息表后旧下标可能仍落在界内但
//    指向别的消息，原地替换会静默覆盖保留尾消息/压缩笔记（上游
//    reminder_regression_test.go 的"stale reminder index"场景等价复刻）。

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"mineru-tools/internal/config"
)

// --- ① strict 出线回归 ---

func runResponsesStrict(t *testing.T, definition map[string]any) map[string]any {
	t.Helper()
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := map[string]any{}
		_ = json.Unmarshal(raw, &body)
		captured = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_1","object":"response","status":"completed","model":"gpt-test",
			"output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed",
				"content":[{"type":"output_text","text":"ok"}]}],
			"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}
		}`))
	}))
	defer srv.Close()
	c := NewClient(config.ModelConfig{
		BaseURL: srv.URL + "/v1", APIKey: "k", Model: "m", API: "responses",
	})
	req := &ChatRequest{
		Model:    "m",
		Messages: []ChatMessage{{Role: "user", Content: "go"}},
		Tools:    []map[string]any{{"type": "function", "function": definition}},
	}
	if _, err := c.ChatCompletion(req); err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	return captured
}

func wireTools(t *testing.T, body map[string]any) []any {
	t.Helper()
	tools, ok := body["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("wire tools missing: %#v", body["tools"])
	}
	return tools
}

// 三态断言：缺省 → 显式 false；显式 false → false；显式 true → true。
// 无论哪种，strict 键都必须出现在 Responses 出线上（不可缺省沉默）。
func TestResponsesToolsAlwaysCarryExplicitStrict(t *testing.T) {
	cases := []struct {
		name       string
		definition map[string]any
		want       bool
	}{
		{
			name: "absent defaults to false",
			definition: map[string]any{
				"name": "t1", "description": "d", "parameters": map[string]any{"type": "object"},
			},
			want: false,
		},
		{
			name: "explicit false stays false",
			definition: map[string]any{
				"name": "t2", "description": "d", "strict": false,
				"parameters": map[string]any{"type": "object"},
			},
			want: false,
		},
		{
			name: "explicit true passes through",
			definition: map[string]any{
				"name": "t3", "description": "d", "strict": true,
				"parameters": map[string]any{"type": "object"},
			},
			want: true,
		},
		{
			name: "non-bool value defaults to false",
			definition: map[string]any{
				"name": "t4", "description": "d", "strict": "yes",
				"parameters": map[string]any{"type": "object"},
			},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tools := wireTools(t, runResponsesStrict(t, tc.definition))
			tool, _ := tools[0].(map[string]any)
			strict, present := tool["strict"]
			if !present {
				t.Fatalf("wire tool has no strict key: %#v", tool)
			}
			if strict != tc.want {
				t.Errorf("wire strict = %#v, want %v", strict, tc.want)
			}
		})
	}
}
