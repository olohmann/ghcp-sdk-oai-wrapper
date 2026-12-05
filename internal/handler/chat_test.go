package handler

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot/copilottest"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/oai"
)

func silentLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func serve(t *testing.T, srv *copilottest.Server, opts Options, payload string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(payload)))
	ChatCompletions(srv.Client(t), silentLogger(), opts).ServeHTTP(rec, req)
	return rec
}

// sseData returns the data payloads of an SSE body.
func sseData(body string) []string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			out = append(out, data)
		}
	}
	return out
}

var toolAnswer = []string{
	`{"choices":[{"index":0,"delta":{"content":"Let me check."}}]}`,
	`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"lookup","arguments":"{\"q\""}}]}}]}`,
	`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":":1}"}},{"index":1,"id":"call_b","type":"function","function":{"name":"other","arguments":"{}"}}]}}]}`,
	`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":12,"completion_tokens":5}}`,
	"[DONE]",
}

func TestChatCompletions_BufferedAssemblesStream(t *testing.T) {
	srv := copilottest.NewServer(t, []copilottest.Model{copilottest.ChatModel("m")}, func(w http.ResponseWriter, r *http.Request) {
		copilottest.SSE(w, toolAnswer...)
	})
	rec := serve(t, srv, Options{}, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	var resp oai.ChatCompletionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	msg := resp.Choices[0].Message
	if msg.Content.Text != "Let me check." || *resp.Choices[0].FinishReason != "tool_calls" || len(msg.ToolCalls) != 2 ||
		msg.ToolCalls[0] != (oai.ToolCall{ID: "call_a", Type: "function", Function: oai.FunctionCall{Name: "lookup", Arguments: `{"q":1}`}}) ||
		msg.ToolCalls[1].ID != "call_b" || resp.Usage == nil || resp.Usage.TotalTokens != 17 {
		t.Fatalf("response = %s", rec.Body.String())
	}
}

func TestChatCompletions_StreamingUsageChunk(t *testing.T) {
	for _, include := range []bool{false, true} {
		srv := copilottest.NewServer(t, []copilottest.Model{copilottest.ChatModel("m")}, func(w http.ResponseWriter, r *http.Request) {
			copilottest.SSE(w, copilottest.ChatText("Hi", 9, 2)...)
		})
		payload := `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		if include {
			payload = `{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`
		}
		events := sseData(serve(t, srv, Options{}, payload).Body.String())
		finish := len(events) - 2 // the usage chunk, when requested, follows the finish chunk
		if include {
			finish--
		}
		if events[len(events)-1] != "[DONE]" || !strings.Contains(events[finish], `"finish_reason":"stop"`) {
			t.Fatalf("include=%t events: %v", include, events)
		}
		hasUsage := strings.Contains(strings.Join(events, ""), `"usage"`)
		if hasUsage != include || include && !strings.Contains(events[len(events)-2], `"choices":[],"usage":{"prompt_tokens":9`) {
			t.Fatalf("include=%t events: %v", include, events)
		}
	}
}

func TestChatCompletions_Failures(t *testing.T) {
	tests := []struct {
		name       string
		stream     bool
		respond    http.HandlerFunc
		status     int
		wantInBody string
	}{
		{
			name: "rejection before streaming keeps status", stream: true,
			respond: func(w http.ResponseWriter, r *http.Request) {
				copilottest.Error(w, http.StatusBadRequest, "invalid_reasoning_effort", "bad effort")
			},
			status: http.StatusBadRequest, wantInBody: `"code":"invalid_reasoning_effort"`,
		},
		{
			name: "failure after streaming started", stream: true,
			respond: func(w http.ResponseWriter, r *http.Request) {
				copilottest.SSE(w, `{"choices":[{"index":0,"delta":{"content":"par"}}]}`, `{"error":{"message":"upstream broke"}}`)
			},
			status: http.StatusOK, wantInBody: `"message":"upstream broke"`,
		},
		{
			name: "truncated buffered response",
			respond: func(w http.ResponseWriter, r *http.Request) {
				copilottest.SSE(w, `{"choices":[{"index":0,"delta":{"content":"par"}}]}`)
			},
			status: http.StatusBadGateway, wantInBody: "ended before",
		},
		{
			name: "timeout", stream: true,
			respond: func(w http.ResponseWriter, r *http.Request) {
				copilottest.SSE(w, `{"choices":[{"index":0,"delta":{"content":"slow"}}]}`)
				<-r.Context().Done()
			},
			status: http.StatusOK, wantInBody: `"code":"completion_timeout"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := copilottest.NewServer(t, []copilottest.Model{copilottest.ChatModel("m")}, tt.respond)
			payload := `{"model":"m","stream":` + map[bool]string{true: "true", false: "false"}[tt.stream] + `,"messages":[{"role":"user","content":"hi"}]}`
			rec := serve(t, srv, Options{CompletionTimeout: 200 * time.Millisecond}, payload)
			body := rec.Body.String()
			if rec.Code != tt.status || !strings.Contains(body, tt.wantInBody) || strings.Contains(body, `"finish_reason":"stop"`) {
				t.Fatalf("status %d body %s", rec.Code, body)
			}
			if tt.status == http.StatusOK && !strings.HasSuffix(body, "data: [DONE]\n\n") {
				t.Fatalf("stream not terminated: %s", body)
			}
		})
	}
}

func TestChatCompletions_RejectsBareToolResults(t *testing.T) {
	srv := copilottest.NewServer(t, []copilottest.Model{copilottest.ChatModel("m")}, func(w http.ResponseWriter, r *http.Request) {
		t.Error("request reached Copilot")
	})
	rec := serve(t, srv, Options{}, `{"model":"m","messages":[{"role":"tool","tool_call_id":"call_x","content":"42"}]}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "full conversation history") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
}

func TestModels_MapsCatalog(t *testing.T) {
	srv := copilottest.NewServer(t, []copilottest.Model{
		{ID: "vision-reasoner", Endpoints: []string{"/chat/completions"}, Efforts: []string{"low", "high"}, Vision: true},
		copilottest.ChatModel("plain"),
	}, nil)
	rec := httptest.NewRecorder()
	Models(srv.Client(t), silentLogger()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var resp oai.ModelListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Data) != 2 {
		t.Fatalf("%d: %s", rec.Code, rec.Body.String())
	}
	m := resp.Data[0]
	if m.ID != "vision-reasoner" || !m.SupportsVision || !m.SupportsReasoningEffort || len(m.SupportedReasoningEfforts) != 2 ||
		*m.ContextWindow != 1000 || resp.Data[1].SupportsReasoningEffort {
		t.Fatalf("models = %+v", resp.Data)
	}
}
