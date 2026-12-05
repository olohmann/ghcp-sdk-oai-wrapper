package main

import (
	"log/slog"
	"net/http"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/config"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/handler"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/ollama"
)

// publicPaths are served without the API key: health, metrics and
// documentation, which expose no prompts, responses or account data.
var publicPaths = []string{"/", "/healthz", "/metrics", "/api/version"}

// trackedPaths maps the completion endpoints to the API name recorded in the
// activity log.
var trackedPaths = map[string]string{
	"/v1/chat/completions": "openai",
	"/api/chat":            "ollama",
	"/api/generate":        "ollama",
}

// routes serves every API surface on one mux. Paths don't overlap: Ollama
// owns / and /api/*, OpenAI /v1/*.
func routes(client *copilot.Client, cfg *config.Config, logger *slog.Logger) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", handler.Health())

	mux.HandleFunc("/v1/chat/completions", handler.ChatCompletions(client, logger,
		handler.Options{CompletionTimeout: cfg.CompletionTimeout, SSEKeepAlive: cfg.SSEKeepAlive}))
	mux.HandleFunc("/v1/models", handler.Models(client, logger))
	mux.HandleFunc("GET /v1/models/{id}", handler.Model(client, logger))

	ollamaOpts := ollama.HandlerOptions{CompletionTimeout: cfg.CompletionTimeout}
	// Exactly "/": unknown paths must 404, not report "Ollama is running".
	mux.HandleFunc("/{$}", ollama.Root(version))
	mux.HandleFunc("/api/chat", ollama.Chat(client, logger, ollamaOpts))
	mux.HandleFunc("/api/generate", ollama.Generate(client, logger, ollamaOpts))
	mux.HandleFunc("/api/tags", ollama.Tags(client, logger))
	mux.HandleFunc("/api/show", ollama.Show(client, logger))
	mux.HandleFunc("GET /api/ps", ollama.Ps())
	mux.HandleFunc("/api/version", ollama.Version(version))
	return mux
}
