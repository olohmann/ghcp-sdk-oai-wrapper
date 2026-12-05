package copilot_test

import (
	"context"
	"testing"
	"time"

	copilot "github.com/github/copilot-sdk/go"

	wrapper "github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot/copilottest"
)

func TestTrackUsage_SumsModelCalls(t *testing.T) {
	session := copilottest.Session(t,
		&copilot.AssistantUsageData{InputTokens: copilottest.Int64(100), OutputTokens: copilottest.Int64(7), CacheReadTokens: copilottest.Int64(40)},
		&copilot.AssistantUsageData{InputTokens: copilottest.Int64(120), OutputTokens: copilottest.Int64(5), ReasoningTokens: copilottest.Int64(3)},
		&copilot.SessionIdleData{},
	)
	tracker, stop := wrapper.TrackUsage(session)
	defer stop()
	if _, ok := tracker.Usage(); ok {
		t.Fatal("usage reported before any event")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := session.SendAndWait(ctx, copilot.MessageOptions{Prompt: "hi"}); err != nil {
		t.Fatal(err)
	}
	got, ok := tracker.Usage()
	want := wrapper.Usage{InputTokens: 220, OutputTokens: 12, CacheReadTokens: 40, ReasoningTokens: 3}
	if !ok || got != want {
		t.Fatalf("usage = %+v (reported %t), want %+v", got, ok, want)
	}
}
