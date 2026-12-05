package copilot

import (
	"sync"

	copilot "github.com/github/copilot-sdk/go"
)

// Usage is the token usage Copilot reported for one request, summed over its
// model calls. Counts are exactly as reported by the runtime.
type Usage struct {
	InputTokens     int64
	OutputTokens    int64
	CacheReadTokens int64
	ReasoningTokens int64
}

// UsageTracker sums the assistant.usage events of a session. It is safe for
// concurrent use.
type UsageTracker struct {
	mu       sync.Mutex
	usage    Usage
	reported bool
}

// TrackUsage subscribes to the session's usage events and returns the tracker
// and its unsubscribe function. Only events delivered after the call are
// counted, so a tracker created per HTTP request covers just that request.
func TrackUsage(session *copilot.Session) (*UsageTracker, func()) {
	t := &UsageTracker{}
	if session == nil {
		return t, func() {}
	}
	return t, session.On(func(event copilot.SessionEvent) {
		if d, ok := event.Data.(*copilot.AssistantUsageData); ok {
			t.add(d)
		}
	})
}

func (t *UsageTracker) add(d *copilot.AssistantUsageData) {
	v := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.reported = true
	t.usage.InputTokens += v(d.InputTokens)
	t.usage.OutputTokens += v(d.OutputTokens)
	t.usage.CacheReadTokens += v(d.CacheReadTokens)
	t.usage.ReasoningTokens += v(d.ReasoningTokens)
}

// Usage returns the summed usage and whether any usage event was received.
// A nil tracker reports nothing.
func (t *UsageTracker) Usage() (Usage, bool) {
	if t == nil {
		return Usage{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.usage, t.reported
}
