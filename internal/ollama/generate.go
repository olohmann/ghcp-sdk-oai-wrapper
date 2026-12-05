package ollama

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/metrics"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/observe"
)

// Generate returns the handler for POST /api/generate.
func Generate(client chatClient, logger *slog.Logger, opts HandlerOptions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}

		var req GenerateRequest
		if !decodeRequest(w, r, &req) {
			return
		}
		req.Model = client.ResolveModel(req.Model)
		observe.From(r.Context()).SetRequest(req.Model, req.IsStreaming(), "")
		if req.Model == "" {
			WriteError(w, http.StatusBadRequest, "model is required")
			return
		}
		if req.Prompt == "" {
			WriteError(w, http.StatusBadRequest, "prompt is required")
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), opts.budget())
		defer cancel()

		reqLogger := logger.With("remote_addr", r.RemoteAddr, "user_agent", r.UserAgent())
		reqLogger.Info("ollama generate request",
			"model", req.Model,
			"stream", req.IsStreaming(),
		)

		var messages []Message
		if req.System != "" {
			messages = append(messages, Message{Role: "system", Content: req.System})
		}
		messages = append(messages, Message{Role: "user", Content: req.Prompt, Images: req.Images})
		body := requestBody(req.Model, messages, req.Options, req.Format)
		start := time.Now()

		if !req.IsStreaming() {
			res, err := complete(ctx, client, body, nil)
			if err != nil {
				writeFailure(ctx, w, nil, err, req.Model, false, start, reqLogger)
				return
			}
			duration := time.Since(start)
			metrics.RecordCompletion(req.Model, false, "success", duration)
			resp := GenerateResponse{
				Model:         req.Model,
				CreatedAt:     NowRFC3339Milli(),
				Response:      res.content,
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
			if err := s.write(GenerateStreamChunk{
				Model:     req.Model,
				CreatedAt: NowRFC3339Milli(),
				Response:  delta,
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
		last := GenerateStreamChunk{
			Model:         req.Model,
			CreatedAt:     NowRFC3339Milli(),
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
