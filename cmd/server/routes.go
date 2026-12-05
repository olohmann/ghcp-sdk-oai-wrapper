package main

import (
	"log/slog"
	"net/http"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/config"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/discovery"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/handler"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/native"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/ollama"
)

// publicPaths are served without the API key: health, metrics and
// documentation, which expose no prompts, responses or account data.
var publicPaths = []string{"/", "/healthz", "/metrics", "/api/version", "/models", "/openapi.json"}

// trackedPaths maps the completion endpoints to the API name recorded in the
// activity log.
var trackedPaths = map[string]string{
	"/v1/chat/completions": "openai",
	"/v1/responses":        "responses",
	"/v1/messages":         "anthropic",
	"/api/chat":            "ollama",
	"/api/generate":        "ollama",
}

// route is a ServeMux pattern and its handler.
type route struct {
	pattern string
	handler http.Handler
}

// routeTable lists every API surface. Paths don't overlap: Ollama owns / and
// /api/*; OpenAI and Anthropic share /v1/*, with /v1/models serving both.
// Every route is described in the OpenAPI spec.
func routeTable(client *copilot.Client, cfg *config.Config, logger *slog.Logger) []route {
	ollamaOpts := ollama.HandlerOptions{CompletionTimeout: cfg.CompletionTimeout}
	nativeOpts := native.Options{Timeout: cfg.AgentCompletionTimeout, KeepAlive: cfg.SSEKeepAlive}
	return []route{
		{"/metrics", promhttp.Handler()},
		{"/healthz", handler.Health()},
		{"GET /models", discovery.ModelsPage(client, version, logger)},
		{"GET /openapi.json", discovery.OpenAPI(version)},

		{"/v1/chat/completions", handler.ChatCompletions(client, logger,
			handler.Options{CompletionTimeout: cfg.CompletionTimeout, SSEKeepAlive: cfg.SSEKeepAlive})},
		{"/v1/models", handler.Models(client, logger)},
		{"GET /v1/models/{id}", handler.Model(client, logger)},

		// Native relays for agents: Codex (Responses) and Claude Code (Messages).
		{"POST /v1/responses", native.Responses(client, logger, nativeOpts)},
		{"POST /v1/messages", native.Messages(client, logger, nativeOpts)},
		{"POST /v1/messages/count_tokens", native.CountTokens(client, logger)},

		// Exactly "/": unknown paths must 404, not report "Ollama is running".
		{"/{$}", ollama.Root(version)},
		{"/api/chat", ollama.Chat(client, logger, ollamaOpts)},
		{"/api/generate", ollama.Generate(client, logger, ollamaOpts)},
		{"/api/tags", ollama.Tags(client, logger)},
		{"/api/show", ollama.Show(client, logger)},
		{"GET /api/ps", ollama.Ps()},
		{"/api/version", ollama.Version(version)},
	}
}

// routes serves every API surface on one mux.
func routes(client *copilot.Client, cfg *config.Config, logger *slog.Logger) *http.ServeMux {
	mux := http.NewServeMux()
	for _, r := range routeTable(client, cfg, logger) {
		mux.Handle(r.pattern, r.handler)
	}
	return mux
}
