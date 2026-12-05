package ollama

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/metrics"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/observe"
)

// Chat returns the handler for POST /api/chat.
func Chat(client chatClient, logger *slog.Logger, opts HandlerOptions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}

		var req ChatRequest
		if !decodeRequest(w, r, &req) {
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

		reqLogger := logger.With("remote_addr", r.RemoteAddr, "user_agent", r.UserAgent())
		reqLogger.Info("ollama chat request",
			"model", req.Model,
			"stream", req.IsStreaming(),
			"messages", len(req.Messages),
		)

		body := requestBody(req.Model, req.Messages, req.Options, req.Format)
		start := time.Now()
		if !req.IsStreaming() {
			res, err := complete(ctx, client, body, nil)
			if err != nil {
				writeFailure(ctx, w, nil, err, req.Model, false, start, reqLogger)
				return
			}
			duration := time.Since(start)
			metrics.RecordCompletion(req.Model, false, "success", duration)
			resp := ChatResponse{
				Model:         req.Model,
				CreatedAt:     NowRFC3339Milli(),
				Message:       Message{Role: "assistant", Content: res.content},
				Done:          true,
				DoneReason:    res.doneReason(),
				TotalDuration: duration.Nanoseconds(),
			}
			resp.PromptEvalCount, resp.EvalCount = res.evalCounts()
			WriteJSON(w, http.StatusOK, resp)
			return
		}

		s := newStream(w)
		defer s.close()
		res, err := complete(ctx, client, body, func(delta string) {
			if err := s.write(ChatStreamChunk{
				Model:     req.Model,
				CreatedAt: NowRFC3339Milli(),
				Message:   Message{Role: "assistant", Content: delta},
			}); err != nil {
				reqLogger.Debug("NDJSON write error (delta)", "error", err)
			}
		})
		if err != nil {
			writeFailure(ctx, w, s, err, req.Model, true, start, reqLogger)
			return
		}
		duration := time.Since(start)
		metrics.RecordCompletion(req.Model, true, "success", duration)
		last := ChatStreamChunk{
			Model:         req.Model,
			CreatedAt:     NowRFC3339Milli(),
			Message:       Message{Role: "assistant", Content: ""},
			Done:          true,
			DoneReason:    res.doneReason(),
			TotalDuration: duration.Nanoseconds(),
		}
		last.PromptEvalCount, last.EvalCount = res.evalCounts()
		if err := s.finish(last); err != nil {
			reqLogger.Debug("NDJSON write error (done)", "error", err)
		}
	}
}
