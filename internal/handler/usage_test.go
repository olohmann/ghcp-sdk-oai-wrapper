package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	copilot "github.com/github/copilot-sdk/go"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot/copilottest"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/oai"
)

func usageTestSession(t *testing.T) *copilot.Session {
	return copilottest.Session(t,
		&copilot.AssistantMessageDeltaData{MessageID: "m1", DeltaContent: "Hi"},
		&copilot.AssistantMessageData{MessageID: "m1", Content: "Hi"},
		&copilot.AssistantUsageData{Model: "test-model", InputTokens: copilottest.Int64(30), OutputTokens: copilottest.Int64(4), CacheReadTokens: copilottest.Int64(10), ReasoningTokens: copilottest.Int64(2)},
		&copilot.AssistantUsageData{Model: "test-model", InputTokens: copilottest.Int64(5), OutputTokens: copilottest.Int64(1)},
		&copilot.SessionIdleData{},
	)
}

func wantUsage(t *testing.T, got *oai.Usage) {
	t.Helper()
	if got == nil || got.PromptTokens != 35 || got.CompletionTokens != 5 || got.TotalTokens != 40 ||
		got.PromptTokensDetails == nil || got.PromptTokensDetails.CachedTokens != 10 ||
		got.CompletionTokensDetails == nil || got.CompletionTokensDetails.ReasoningTokens != 2 {
		t.Fatalf("usage = %+v", got)
	}
}

func TestChatCompletions_UsageNonStreaming(t *testing.T) {
	rec := httptest.NewRecorder()
	payload := map[string]any{"model": "test-model", "messages": []map[string]string{{"role": "user", "content": "hello"}}}
	ChatCompletions(&completionEventClient{session: usageTestSession(t)}, nil, silentLogger(), Options{}).
		ServeHTTP(rec, reasoningTestRequest(t, payload))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp oai.ChatCompletionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, resp.Usage)
}

func TestChatCompletions_UsageStreaming(t *testing.T) {
	for _, include := range []bool{false, true} {
		t.Run(map[bool]string{false: "not requested", true: "include_usage"}[include], func(t *testing.T) {
			rec := httptest.NewRecorder()
			payload := map[string]any{
				"model": "test-model", "stream": true,
				"messages": []map[string]string{{"role": "user", "content": "hello"}},
			}
			if include {
				payload["stream_options"] = map[string]any{"include_usage": true}
			}
			ChatCompletions(&completionEventClient{session: usageTestSession(t)}, nil, silentLogger(), Options{}).
				ServeHTTP(rec, reasoningTestRequest(t, payload))

			var events []string
			for _, line := range strings.Split(rec.Body.String(), "\n") {
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					events = append(events, data)
				}
			}
			if len(events) < 3 || events[len(events)-1] != "[DONE]" {
				t.Fatalf("unterminated stream: %s", rec.Body.String())
			}
			var last oai.ChatCompletionChunk
			if err := json.Unmarshal([]byte(events[len(events)-2]), &last); err != nil {
				t.Fatal(err)
			}
			if !include {
				if strings.Contains(rec.Body.String(), `"usage"`) {
					t.Fatalf("usage sent without include_usage: %s", rec.Body.String())
				}
				return
			}
			if last.Choices == nil || len(last.Choices) != 0 || !strings.Contains(events[len(events)-2], `"choices":[]`) {
				t.Fatalf("usage chunk must carry empty choices: %s", events[len(events)-2])
			}
			wantUsage(t, last.Usage)
			var stop oai.ChatCompletionChunk
			if err := json.Unmarshal([]byte(events[len(events)-3]), &stop); err != nil {
				t.Fatal(err)
			}
			if len(stop.Choices) != 1 || stop.Choices[0].FinishReason == nil || *stop.Choices[0].FinishReason != "stop" {
				t.Fatalf("finish chunk must precede usage: %s", events[len(events)-3])
			}
		})
	}
}
