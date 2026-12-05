package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/config"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot/copilottest"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/middleware"
)

func TestRoutes_AllSurfacesOnOnePort(t *testing.T) {
	srv := copilottest.NewServer(t, []copilottest.Model{copilottest.ChatModel("m")}, func(w http.ResponseWriter, r *http.Request) {
		copilottest.SSE(w, copilottest.ChatText("ok", 1, 1)...)
	})
	cfg := &config.Config{}
	h := middleware.Auth("key", publicPaths...)(routes(srv.Client(t), cfg, slog.New(slog.NewTextHandler(io.Discard, nil))))
	for _, c := range []struct {
		method, path, body string
		auth               bool
		status             int
		contains           string
	}{
		{"GET", "/", "", false, 200, "Ollama is running"},
		{"GET", "/healthz", "", false, 200, "ok"},
		{"GET", "/api/version", "", false, 200, "version"},
		{"GET", "/nope", "", true, 404, ""},
		{"GET", "/v1/models", "", false, 401, ""},
		{"GET", "/v1/models", "", true, 200, `"id":"m"`},
		{"GET", "/api/tags", "", true, 200, `"name":"m"`},
		{"POST", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, true, 200, `"content":"ok"`},
		{"POST", "/api/chat", `{"model":"m","stream":false,"messages":[{"role":"user","content":"hi"}]}`, true, 200, `"content":"ok"`},
	} {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		if c.auth {
			req.Header.Set("Authorization", "Bearer key")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.contains) {
			t.Errorf("%s %s: %d %s", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
}
