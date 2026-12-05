package ollama

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	copilot "github.com/github/copilot-sdk/go"

	wrapper "github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/metrics"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/observe"
)

// defaultCompletionTimeout is the total budget of one request when none is
// configured.
const defaultCompletionTimeout = 5 * time.Minute

// HandlerOptions tunes the Ollama chat and generate handlers. The zero value uses
// defaults.
type HandlerOptions struct {
	// CompletionTimeout is the total budget of one request, including session
	// setup; values <= 0 use five minutes.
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
	NewChatSession(ctx context.Context, model, systemMessage string, streaming bool) (*copilot.Session, error)
	ReleaseSession(*copilot.Session)
}

// completion is the result of one prompt.
type completion struct {
	content  string
	usage    wrapper.Usage
	hasUsage bool
}

// sessionError is a failure reported by the Copilot session.
type sessionError struct{ data *copilot.SessionErrorData }

func (e *sessionError) Error() string {
	if e.data.Message != "" {
		return "Copilot session failed: " + e.data.Message
	}
	return "Copilot session failed (" + e.data.ErrorType + ")"
}

// operationError hides an internal error behind a fixed client message.
type operationError struct {
	message string
	err     error
}

func (e *operationError) Error() string { return e.message + ": " + e.err.Error() }
func (e *operationError) Unwrap() error { return e.err }

// complete runs prompt on a fresh session bounded by ctx. onDelta, when
// non-nil, selects a streaming session and receives text as it arrives.
func complete(ctx context.Context, client chatClient, model, system, prompt string, onDelta func(string)) (completion, error) {
	session, err := client.NewChatSession(ctx, model, system, onDelta != nil)
	if err != nil {
		return completion{}, &operationError{"failed to create session", err}
	}
	defer client.ReleaseSession(session)
	defer observe.WatchSession(observe.From(ctx), session)()
	usage, stopUsage := wrapper.TrackUsage(session)
	defer stopUsage()

	var (
		mu       sync.Mutex
		content  string
		gotDelta bool
		failure  *copilot.SessionErrorData
		once     sync.Once
		done     = make(chan struct{})
	)
	finish := func() { once.Do(func() { close(done) }) }
	failed := func() *copilot.SessionErrorData {
		mu.Lock()
		defer mu.Unlock()
		return failure
	}
	unsubscribe := session.On(func(event copilot.SessionEvent) {
		switch d := event.Data.(type) {
		case *copilot.SessionErrorData:
			if event.AgentID != nil && *event.AgentID != "" {
				return
			}
			mu.Lock()
			if failure == nil {
				failure = d
			}
			mu.Unlock()
			finish()
		case *copilot.AssistantMessageDeltaData:
			if d.DeltaContent == "" {
				return
			}
			mu.Lock()
			skip := failure != nil
			gotDelta = true
			mu.Unlock()
			if !skip && onDelta != nil {
				onDelta(d.DeltaContent)
			}
		case *copilot.AssistantMessageData:
			if d.Content == "" {
				return
			}
			mu.Lock()
			content = d.Content
			fallback := !gotDelta && failure == nil
			mu.Unlock()
			// Without deltas, the full message is the only streamed text.
			if fallback && onDelta != nil {
				onDelta(d.Content)
			}
		case *copilot.SessionIdleData:
			finish()
		}
	})
	defer unsubscribe()

	if _, err := session.Send(ctx, copilot.MessageOptions{Prompt: prompt}); err != nil {
		if f := failed(); f != nil {
			return completion{}, &sessionError{f}
		}
		return completion{}, &operationError{"failed to get completion", err}
	}
	select {
	case <-done:
	case <-ctx.Done():
		return completion{}, ctx.Err()
	}
	if f := failed(); f != nil {
		return completion{}, &sessionError{f}
	}
	mu.Lock()
	result := completion{content: content}
	mu.Unlock()
	result.usage, result.hasUsage = usage.Usage()
	return result, nil
}

// classify maps a completion error to an HTTP status, client message and
// error type for activity tracking.
func classify(ctx context.Context, err error) (status int, message, errType string) {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return http.StatusGatewayTimeout, "chat completion timed out", "completion_timeout"
	}
	var se *sessionError
	if errors.As(err, &se) {
		status = http.StatusInternalServerError
		if c := se.data.StatusCode; c != nil && *c >= 400 && *c <= 599 {
			status = int(*c)
		}
		errType = se.data.ErrorType
		if se.data.ErrorCode != nil && *se.data.ErrorCode != "" {
			errType = *se.data.ErrorCode
		}
		return status, se.Error(), errType
	}
	var oe *operationError
	if errors.As(err, &oe) {
		return http.StatusInternalServerError, oe.message, "server_error"
	}
	return http.StatusInternalServerError, "failed to get completion", "server_error"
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

// close stops all writes; SDK callbacks may still fire after a handler returns.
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
		logger.Warn("request cancelled during completion", "elapsed", time.Since(start).String())
		return
	}
	status, message, errType := classify(ctx, err)
	logger.Error("completion failed", "status", status, "error_type", errType, "error", err)
	if s != nil && s.fail(map[string]string{"error": message}) {
		observe.From(ctx).Error(errType, message)
		return
	}
	WriteError(w, status, message)
}
