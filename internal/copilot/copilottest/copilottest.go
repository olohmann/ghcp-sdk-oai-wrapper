// Package copilottest provides a minimal in-process fake of the Copilot
// runtime for tests that need a real *copilot.Session without a model.
package copilottest

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	copilot "github.com/github/copilot-sdk/go"
)

// Session returns a live session backed by a fake runtime. Every session.send
// is acknowledged and followed by the given events, in order. With no events
// the turn never completes, which simulates a stalled model.
func Session(t testing.TB, events ...copilot.SessionEventData) *copilot.Session {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		serve(t, conn, events)
	}()
	client := copilot.NewClient(&copilot.ClientOptions{
		Connection: copilot.URIConnection{URL: listener.Addr().String()},
	})
	t.Cleanup(func() {
		client.ForceStop()
		listener.Close()
		<-done
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := client.CreateSession(ctx, &copilot.SessionConfig{
		SessionID:           "test-session",
		Model:               "test-model",
		OnPermissionRequest: copilot.PermissionHandler.ApproveAll,
	})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
}

func serve(t testing.TB, conn net.Conn, events []copilot.SessionEventData) {
	reader := bufio.NewReader(conn)
	write := func(v any) bool {
		data, err := json.Marshal(v)
		if err != nil {
			t.Error(err)
			return false
		}
		_, err = fmt.Fprintf(conn, "Content-Length: %d\r\n\r\n%s", len(data), data)
		return err == nil
	}
	for {
		size := 0
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break
			}
			if value, ok := strings.CutPrefix(line, "Content-Length:"); ok {
				if size, err = strconv.Atoi(strings.TrimSpace(value)); err != nil {
					t.Error(err)
					return
				}
			}
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(reader, body); err != nil {
			return
		}
		var req rpcRequest
		if err := json.Unmarshal(body, &req); err != nil {
			t.Error(err)
			return
		}
		if len(req.ID) == 0 {
			continue
		}
		emit := func() (string, bool) {
			terminal := ""
			for i, data := range events {
				event := copilot.SessionEvent{ID: fmt.Sprintf("event-%d", i), Timestamp: time.Now(), Data: data}
				switch data.(type) {
				case *copilot.SessionIdleData, *copilot.SessionErrorData:
					terminal = event.ID
				}
				if !write(map[string]any{
					"jsonrpc": "2.0", "method": "session.event",
					"params": map[string]any{"sessionId": "test-session", "event": event},
				}) {
					return "", false
				}
			}
			return terminal, true
		}
		result := any(map[string]any{})
		switch req.Method {
		case "connect":
			result = map[string]any{"ok": true, "protocolVersion": 3, "version": "test"}
		case "session.create":
			result = map[string]any{"sessionId": "test-session"}
		case "session.send":
			result = map[string]any{"messageId": "test-message"}
		case "session.sendAndWait":
			// The completion RPC answers only once its terminal event exists.
			terminal, ok := emit()
			if !ok {
				return
			}
			if terminal == "" {
				continue // stalled turn: never answer
			}
			result = map[string]any{"completionEventId": terminal}
		}
		if !write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}) {
			return
		}
		if req.Method == "session.send" {
			if _, ok := emit(); !ok {
				return
			}
		}
	}
}

// Int64 returns a pointer to v.
func Int64(v int64) *int64 { return &v }
