package ollama

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/metrics"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/observe"
)

const maxRequestBodySize = 50 * 1024 * 1024 // 50 MB

// Chat returns the handler for POST /api/chat.
func Chat(client chatClient, logger *slog.Logger, opts HandlerOptions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}

		var req ChatRequest
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			WriteError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}

		req.Model = client.ResolveModel(req.Model)
		observe.From(r.Context()).SetRequest(req.Model, req.IsStreaming(), "")
		if req.Model == "" {
			WriteError(w, http.StatusBadRequest, "model is required")
			return
		}
		if len(req.Messages) == 0 {
			WriteError(w, http.StatusBadRequest, "messages is required")
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), opts.budget())
		defer cancel()

		// Enrich logger with client identity for debugging disconnects
		reqLogger := logger.With(
			"remote_addr", r.RemoteAddr,
			"user_agent", r.UserAgent(),
		)
		reqLogger.Info("ollama chat request",
			"model", req.Model,
			"stream", req.IsStreaming(),
			"messages", len(req.Messages),
		)

		system, prompt := extractSystemMessage(req.Messages), buildPrompt(req.Messages)
		if req.IsStreaming() {
			handleChatStreaming(ctx, w, client, req.Model, system, prompt, reqLogger)
		} else {
			handleChatNonStreaming(ctx, w, client, req.Model, system, prompt, reqLogger)
		}
	}
}

func handleChatNonStreaming(ctx context.Context, w http.ResponseWriter, client chatClient, model, system, prompt string, logger *slog.Logger) {
	start := time.Now()
	res, err := complete(ctx, client, model, system, prompt, nil)
	if err != nil {
		writeFailure(ctx, w, nil, err, model, false, start, logger)
		return
	}

	duration := time.Since(start)
	metrics.RecordCompletion(model, false, "success", duration)
	resp := ChatResponse{
		Model:         model,
		CreatedAt:     NowRFC3339Milli(),
		Message:       Message{Role: "assistant", Content: res.content},
		Done:          true,
		DoneReason:    "stop",
		TotalDuration: duration.Nanoseconds(),
	}
	resp.PromptEvalCount, resp.EvalCount = evalCounts(res)
	WriteJSON(w, http.StatusOK, resp)
}

func handleChatStreaming(ctx context.Context, w http.ResponseWriter, client chatClient, model, system, prompt string, logger *slog.Logger) {
	start := time.Now()
	s := newStream(w)
	defer s.close()

	res, err := complete(ctx, client, model, system, prompt, func(delta string) {
		if err := s.write(ChatStreamChunk{
			Model:     model,
			CreatedAt: NowRFC3339Milli(),
			Message:   Message{Role: "assistant", Content: delta},
		}); err != nil {
			logger.Debug("NDJSON write error (delta)", "error", err)
		}
	})
	if err != nil {
		writeFailure(ctx, w, s, err, model, true, start, logger)
		return
	}

	duration := time.Since(start)
	metrics.RecordCompletion(model, true, "success", duration)
	last := ChatStreamChunk{
		Model:         model,
		CreatedAt:     NowRFC3339Milli(),
		Message:       Message{Role: "assistant", Content: ""},
		Done:          true,
		DoneReason:    "stop",
		TotalDuration: duration.Nanoseconds(),
	}
	last.PromptEvalCount, last.EvalCount = evalCounts(res)
	if err := s.finish(last); err != nil {
		logger.Debug("NDJSON write error (done)", "error", err)
	}
}

// evalCounts returns Ollama's prompt and output token counts; zero (omitted)
// when Copilot reported no usage.
func evalCounts(res completion) (prompt, eval int) {
	if !res.hasUsage {
		return 0, 0
	}
	return int(res.usage.InputTokens), int(res.usage.OutputTokens)
}

// buildPrompt concatenates non-system messages into a single prompt.
func buildPrompt(messages []Message) string {
	var nonSystem []Message
	for _, m := range messages {
		if m.Role != "system" {
			nonSystem = append(nonSystem, m)
		}
	}

	if len(nonSystem) == 0 {
		return ""
	}
	if len(nonSystem) == 1 {
		return nonSystem[0].Content
	}

	var sb strings.Builder
	for _, m := range nonSystem {
		sb.WriteString(fmt.Sprintf("[%s]: %s\n\n", m.Role, m.Content))
	}
	return sb.String()
}

// extractSystemMessage returns the combined system messages.
func extractSystemMessage(messages []Message) string {
	var parts []string
	for _, m := range messages {
		if m.Role == "system" {
			parts = append(parts, m.Content)
		}
	}
	return strings.Join(parts, "\n")
}
