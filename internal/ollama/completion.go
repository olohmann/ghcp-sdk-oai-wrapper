package ollama

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	wrapper "github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/metrics"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/observe"
)

const maxRequestBodySize = 50 * 1024 * 1024 // 50 MB

// defaultCompletionTimeout is the total budget of one request when none is
// configured.
const defaultCompletionTimeout = 5 * time.Minute

// HandlerOptions tunes the Ollama chat and generate handlers. The zero value
// uses defaults.
type HandlerOptions struct {
	// CompletionTimeout is the total budget of one request; values <= 0 use
	// five minutes.
	CompletionTimeout time.Duration
}

func (o HandlerOptions) budget() time.Duration {
	if o.CompletionTimeout > 0 {
		return o.CompletionTimeout
	}
	return defaultCompletionTimeout
}

// chatClient is the part of the Copilot client the handlers use.
type chatClient interface {
	ResolveModel(string) string
	ChatCompletion(context.Context, map[string]json.RawMessage) (*wrapper.Stream, error)
}

// completion is the result of one request.
type completion struct {
	content string
	finish  string
	usage   *wrapper.Usage
}

// doneReason maps the finish reason to Ollama's done_reason.
func (c completion) doneReason() string {
	if c.finish == "length" {
		return "length"
	}
	return "stop"
}

// evalCounts returns Ollama's prompt and output token counts; zero (omitted)
// when Copilot reported no usage.
func (c completion) evalCounts() (prompt, eval int) {
	if c.usage == nil {
		return 0, 0
	}
	return int(c.usage.InputTokens), int(c.usage.OutputTokens)
}

// requestBody builds the Copilot chat completion request for an Ollama
// request: messages map one-to-one; options map to their OpenAI equivalents.
func requestBody(model string, messages []Message, opts *Options, format string) map[string]any {
	msgs := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		msgs = append(msgs, map[string]any{"role": m.Role, "content": messageContent(m)})
	}
	body := map[string]any{"model": model, "messages": msgs}
	if opts != nil {
		if opts.Temperature != nil {
			body["temperature"] = *opts.Temperature
		}
		if opts.TopP != nil {
			body["top_p"] = *opts.TopP
		}
		if opts.NumPredict != nil && *opts.NumPredict > 0 {
			body["max_tokens"] = *opts.NumPredict
		}
		if len(opts.Stop) > 0 {
			body["stop"] = opts.Stop
		}
	}
	if format == "json" {
		body["response_format"] = map[string]string{"type": "json_object"}
	}
	return body
}

// messageContent returns the text, or content parts when the message carries
// base64 images.
func messageContent(m Message) any {
	if len(m.Images) == 0 {
		return m.Content
	}
	parts := []map[string]any{}
	if m.Content != "" {
		parts = append(parts, map[string]any{"type": "text", "text": m.Content})
	}
	for _, img := range m.Images {
		mime := "image/png"
		if data, err := base64.StdEncoding.DecodeString(img); err == nil {
			mime = http.DetectContentType(data)
		}
		parts = append(parts, map[string]any{
			"type": "image_url", "image_url": map[string]string{"url": "data:" + mime + ";base64," + img},
		})
	}
	return parts
}

// errDownstream marks a failure to deliver output to the client.
var errDownstream = errors.New("failed to deliver the response to the client")

// complete runs a chat completion. onDelta, when non-nil, receives text as it
// arrives; an error from it aborts the completion.
func complete(ctx context.Context, client chatClient, body map[string]any, onDelta func(string) error) (completion, error) {
	raw := make(map[string]json.RawMessage, len(body))
	for k, v := range body {
		data, err := json.Marshal(v)
		if err != nil {
			return completion{}, err
		}
		raw[k] = data
	}
	model, _ := body["model"].(string)
	stream, err := client.ChatCompletion(ctx, raw)
	if err != nil {
		return completion{}, err
	}
	defer stream.Close()

	tracker := observe.From(ctx)
	var result completion
	// Usage is a running total; meter the last report, also on failure.
	defer func() { wrapper.RecordUsage(ctx, model, result.usage) }()
	var content strings.Builder
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return completion{}, err
		}
		// Keep usage before delivering text, so a failed write still meters it.
		if chunk.Usage != nil {
			result.usage = chunk.Usage
		}
		if text := chunk.Content + chunk.Refusal; text != "" {
			tracker.FirstToken()
			content.WriteString(text)
			if onDelta != nil {
				if err := onDelta(text); err != nil {
					return completion{}, errors.Join(errDownstream, err)
				}
			}
		}
		if chunk.FinishReason != "" {
			result.finish = chunk.FinishReason
		}
	}
	result.content = content.String()
	return result, nil
}

// classify maps a completion error to an HTTP status, client message and
// error type for activity tracking.
func classify(ctx context.Context, err error) (status int, message, errType string) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout, "chat completion timed out", "completion_timeout"
	}
	if e, ok := wrapper.AsError(err); ok {
		status = e.Status
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		errType = e.Code
		if errType == "" {
			errType = e.Type
		}
		if errType == "" {
			errType = "server_error"
			if status < 500 {
				errType = "invalid_request_error"
			}
		}
		return status, e.Message, errType
	}
	return http.StatusBadGateway, "Copilot request failed", "server_error"
}

// stream writes NDJSON lines. Response headers are sent with the first line,
// so a failure before any output can still use a real HTTP error status.
type stream struct {
	mu     sync.Mutex
	w      http.ResponseWriter
	nd     *NDJSONWriter
	closed bool
}

func newStream(w http.ResponseWriter) *stream { return &stream{w: w} }

var errStreamClosed = errors.New("NDJSON stream closed")

func (s *stream) write(v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeLocked(v)
}

// finish writes v as the final line; later writes are dropped.
func (s *stream) finish(v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.writeLocked(v)
	s.closed = true
	return err
}

func (s *stream) writeLocked(v any) error {
	if s.closed {
		return errStreamClosed
	}
	if s.nd == nil {
		nd, err := NewNDJSONWriter(s.w)
		if err != nil {
			s.closed = true
			WriteError(s.w, http.StatusInternalServerError, "streaming not supported")
			return err
		}
		s.nd = nd
	}
	return s.nd.WriteLine(v)
}

// fail ends a started stream with v as its final line and reports true. An
// unstarted stream is closed instead, so the caller can send an HTTP error.
func (s *stream) fail(v any) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nd == nil {
		s.closed = true
		return false
	}
	if !s.closed {
		_ = s.nd.WriteLine(v)
	}
	s.closed = true
	return true
}

// close stops all writes.
func (s *stream) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.nd != nil {
		s.nd.Close()
	}
}

// writeFailure reports a failed completion: an HTTP error before any output,
// otherwise a final {"error": ...} line on the open stream.
func writeFailure(ctx context.Context, w http.ResponseWriter, s *stream, err error, model string, streaming bool, start time.Time, logger *slog.Logger) {
	metrics.RecordCompletion(model, streaming, "error", time.Since(start))
	if errors.Is(ctx.Err(), context.Canceled) {
		logger.Warn("client disconnected during completion", "elapsed", time.Since(start).String())
		return
	}
	// A timeout also fails writes; report it as the timeout.
	if errors.Is(err, errDownstream) && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		logger.Warn("response not delivered to the client", "error", err, "elapsed", time.Since(start).String())
		observe.From(ctx).Error("client_write_failed", errDownstream.Error())
		if s != nil {
			s.close()
		}
		return
	}
	status, message, errType := classify(ctx, err)
	logger.Error("completion failed", "status", status, "error_type", errType, "error", err)
	observe.From(ctx).Error(errType, message)
	if s != nil && s.fail(map[string]string{"error": message}) {
		return
	}
	WriteError(w, status, message)
}

// recordAttachments meters the images attached to a request.
func recordAttachments(ctx context.Context, n int) {
	metrics.RecordImageAttachments(n)
	observe.From(ctx).SetAttachments(n)
}

// decodeRequest reads a JSON request body into v.
func decodeRequest(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return false
	}
	return true
}
