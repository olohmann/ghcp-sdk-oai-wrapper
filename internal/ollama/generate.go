package ollama

import (
	"context"
	"encoding/json"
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
		if req.Prompt == "" {
			WriteError(w, http.StatusBadRequest, "prompt is required")
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), opts.budget())
		defer cancel()

		// Enrich logger with client identity for debugging disconnects
		reqLogger := logger.With(
			"remote_addr", r.RemoteAddr,
			"user_agent", r.UserAgent(),
		)
		reqLogger.Info("ollama generate request",
			"model", req.Model,
			"stream", req.IsStreaming(),
		)

		if req.IsStreaming() {
			handleGenerateStreaming(ctx, w, client, &req, reqLogger)
		} else {
			handleGenerateNonStreaming(ctx, w, client, &req, reqLogger)
		}
	}
}

func handleGenerateNonStreaming(ctx context.Context, w http.ResponseWriter, client chatClient, req *GenerateRequest, logger *slog.Logger) {
	start := time.Now()
	res, err := complete(ctx, client, req.Model, req.System, req.Prompt, nil)
	if err != nil {
		writeFailure(ctx, w, nil, err, req.Model, false, start, logger)
		return
	}

	duration := time.Since(start)
	metrics.RecordCompletion(req.Model, false, "success", duration)
	resp := GenerateResponse{
		Model:         req.Model,
		CreatedAt:     NowRFC3339Milli(),
		Response:      res.content,
		Done:          true,
		DoneReason:    "stop",
		TotalDuration: duration.Nanoseconds(),
	}
	resp.PromptEvalCount, resp.EvalCount = evalCounts(res)
	WriteJSON(w, http.StatusOK, resp)
}

func handleGenerateStreaming(ctx context.Context, w http.ResponseWriter, client chatClient, req *GenerateRequest, logger *slog.Logger) {
	start := time.Now()
	s := newStream(w)
	defer s.close()

	res, err := complete(ctx, client, req.Model, req.System, req.Prompt, func(delta string) {
		if err := s.write(GenerateStreamChunk{
			Model:     req.Model,
			CreatedAt: NowRFC3339Milli(),
			Response:  delta,
		}); err != nil {
			logger.Debug("NDJSON write error (delta)", "error", err)
		}
	})
	if err != nil {
		writeFailure(ctx, w, s, err, req.Model, true, start, logger)
		return
	}

	duration := time.Since(start)
	metrics.RecordCompletion(req.Model, true, "success", duration)
	last := GenerateStreamChunk{
		Model:         req.Model,
		CreatedAt:     NowRFC3339Milli(),
		Done:          true,
		DoneReason:    "stop",
		TotalDuration: duration.Nanoseconds(),
	}
	last.PromptEvalCount, last.EvalCount = evalCounts(res)
	if err := s.finish(last); err != nil {
		logger.Debug("NDJSON write error (done)", "error", err)
	}
}
