package ollama

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	copilot "github.com/github/copilot-sdk/go"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot/copilottest"
)

func silentLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type fakeClient struct {
	session   *copilot.Session
	streaming bool
}

func (f *fakeClient) ResolveModel(model string) string { return model }
func (f *fakeClient) NewChatSession(_ context.Context, _, _ string, streaming bool) (*copilot.Session, error) {
	f.streaming = streaming
	return f.session, nil
}
func (f *fakeClient) ReleaseSession(*copilot.Session) {}

func usage(in, out int64) *copilot.AssistantUsageData {
	return &copilot.AssistantUsageData{Model: "m", InputTokens: copilottest.Int64(in), OutputTokens: copilottest.Int64(out)}
}

func sessionFailure(status int32) *copilot.SessionErrorData {
	return &copilot.SessionErrorData{ErrorType: "query", Message: "synthetic failure", StatusCode: &status}
}

func ndjsonLines(t *testing.T, body string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		var v map[string]any
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", line, err)
		}
		lines = append(lines, v)
	}
	return lines
}

func serveChat(t *testing.T, client *fakeClient, body string, opts HandlerOptions) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body))
	done := make(chan struct{})
	go func() {
		defer close(done)
		Chat(client, silentLogger(), opts).ServeHTTP(rec, req)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return")
	}
	return rec
}

const chatBody = `{"model":"m","messages":[{"role":"user","content":"hi"}]}`

func TestChat_StreamingReportsUsage(t *testing.T) {
	client := &fakeClient{session: copilottest.Session(t,
		&copilot.AssistantMessageDeltaData{MessageID: "x", DeltaContent: "Hel"},
		&copilot.AssistantMessageDeltaData{MessageID: "x", DeltaContent: "lo"},
		&copilot.AssistantMessageData{MessageID: "x", Content: "Hello"},
		usage(12, 3),
		&copilot.SessionIdleData{},
	)}
	rec := serveChat(t, client, chatBody, HandlerOptions{})
	lines := ndjsonLines(t, rec.Body.String())
	if rec.Code != http.StatusOK || len(lines) != 3 || !client.streaming {
		t.Fatalf("status=%d streaming=%t body=%s", rec.Code, client.streaming, rec.Body.String())
	}
	last := lines[2]
	if last["done"] != true || last["prompt_eval_count"] != float64(12) || last["eval_count"] != float64(3) {
		t.Fatalf("final line = %v", last)
	}
}

func TestChat_NonStreamingReportsUsage(t *testing.T) {
	client := &fakeClient{session: copilottest.Session(t,
		&copilot.AssistantMessageData{MessageID: "x", Content: "Hello"},
		usage(7, 2),
		&copilot.SessionIdleData{},
	)}
	rec := serveChat(t, client, `{"model":"m","stream":false,"messages":[{"role":"user","content":"hi"}]}`, HandlerOptions{})
	var resp ChatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || resp.Message.Content != "Hello" || resp.PromptEvalCount != 7 || resp.EvalCount != 2 {
		t.Fatalf("status=%d resp=%+v", rec.Code, resp)
	}
}

func TestChat_SessionErrorBeforeOutputUsesHTTPStatus(t *testing.T) {
	client := &fakeClient{session: copilottest.Session(t, sessionFailure(http.StatusTooManyRequests))}
	rec := serveChat(t, client, chatBody, HandlerOptions{})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "synthetic failure") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestChat_SessionErrorAfterOutputEndsStream(t *testing.T) {
	client := &fakeClient{session: copilottest.Session(t,
		&copilot.AssistantMessageDeltaData{MessageID: "x", DeltaContent: "partial"},
		sessionFailure(http.StatusInternalServerError),
		&copilot.SessionIdleData{},
	)}
	rec := serveChat(t, client, chatBody, HandlerOptions{})
	lines := ndjsonLines(t, rec.Body.String())
	last := lines[len(lines)-1]
	if rec.Code != http.StatusOK || !strings.Contains(last["error"].(string), "synthetic failure") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"done":true`) {
		t.Fatalf("failed stream reported success: %s", rec.Body.String())
	}
}

func TestGenerate_TimeoutIsExplicit(t *testing.T) {
	for _, stream := range []string{"true", "false"} {
		t.Run("stream="+stream, func(t *testing.T) {
			client := &fakeClient{session: copilottest.Session(t)} // never completes
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/generate", strings.NewReader(`{"model":"m","prompt":"hi","stream":`+stream+`}`))
			Generate(client, silentLogger(), HandlerOptions{CompletionTimeout: 100 * time.Millisecond}).ServeHTTP(rec, req)
			if rec.Code != http.StatusGatewayTimeout || !strings.Contains(rec.Body.String(), "timed out") {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}
