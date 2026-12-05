# Copilot Instructions

## Build & Test

```bash
make build          # Build binary to bin/
make test           # Unit tests (go test ./...)
make test-e2e       # E2E tests (live Copilot; requires GITHUB_TOKEN or `gh auth login`)
make lint           # Runs go vet
make run            # Build and run the server

# Run a single test
go test -run TestAuth_ValidKey ./internal/middleware/

# Run a single e2e test
go test -tags e2e -v -run TestChatCompletions_Streaming -timeout 10m ./test/e2e/
```

## CLI Flags

```bash
./server --mode openai --port 8080   # OpenAI-compatible mode (default)
./server --mode ollama --port 11434  # Ollama-compatible mode
./server --version                   # Print version and exit
./server --healthcheck               # Probe the local health endpoint (exit 0 = healthy); used by the Docker HEALTHCHECK
./server --default-model gpt-6-luna  # Model used when a request omits one (default claude-haiku-5.5)
```

CLI flags override their corresponding environment variables (`HOST`, `MODE`, `PORT`, `DEFAULT_MODEL`).

## Architecture

This is an HTTP server that translates either the OpenAI or Ollama chat API into calls to Copilot's model API over HTTPS (this branch; `main` uses the Copilot SDK). A `--mode` switch selects the API surface. Both modes share the same backend — only the HTTP protocol layer differs.

**Request flow:** HTTP request → auth middleware → handler → `copilot.Client.ChatCompletion` (one streaming upstream request; OpenAI Chat Completions body) → handler relays chunks, or assembles them for buffered responses → mode-specific response.

- **OpenAI mode** (default): Endpoints at `/v1/chat/completions`, `/v1/models`, `/healthz`. Streaming via SSE.
- **Ollama mode**: Endpoints at `/api/chat`, `/api/generate`, `/api/tags`, `/api/show`, `/api/version`, `/`. Streaming via NDJSON.

The server is stateless: clients send the full conversation, including tool calls and results, on every request.

### Key packages

- `internal/copilot` — Copilot HTTP client: token (`GITHUB_TOKEN`, else `gh auth token`), account/endpoint lookup, model catalog, and `ChatCompletion()`, which forwards natively to `/chat/completions` or translates to `/responses` (Responses-only models, files) or `/v1/messages` (Claude with files). Auth mirrors the Copilot CLI's identity (`Copilot-Integration-Id: copilot-developer-cli`); never impersonate other clients. `copilottest` is the fake upstream for tests.
- `internal/handler` — OpenAI HTTP handlers. `chat.go` handles `/v1/chat/completions` with streaming (SSE) and non-streaming paths.
- `internal/oai` — OpenAI-compatible request/response types and SSE writing utilities.
- `internal/ollama` — **Self-contained** Ollama-compatible module: types, NDJSON streaming writer, and all handlers. Has zero imports from `internal/oai` or `internal/handler`.
- `internal/middleware` — Bearer token auth with configurable exempt paths. API-format-agnostic (no dependency on `oai` or `ollama`).
- `internal/config` — Configuration via environment variables, with CLI flag overrides via `ApplyFlags()`.
- `internal/metrics` — Prometheus HTTP and Copilot metrics. Normalizes paths for both OpenAI and Ollama endpoints.
- `internal/observe` — API-agnostic, in-memory activity recorder (metadata only — never prompts, responses or tool arguments), per-request `Tracker` in the request context, and non-blocking event bus. Used by both `handler` and `ollama`.
- `internal/admin` — Loopback-only, token-protected admin API (`/admin/v1/*`) for the macOS app; enabled only when `ADMIN_ADDR` and `ADMIN_TOKEN` are both set. See `docs/admin-api.md`.
- `macos/` — Copilot Model Bridge.app: SwiftUI menu bar app (`GHCP/`), testable logic in the `GHCPCore` Swift package (admin client, SSE parser, Raycast `providers.yaml` editing), XcodeGen `project.yml`, and build/sign/notarize/release scripts. Sparkle 2 auto-updates (feed: latest release `appcast.xml`). The Raycast integration is opt-in and must never touch Raycast files while disabled. Releases: tag → release.yml → local `macos/scripts/release.sh X.Y.Z` (see `docs/macos-release.md`).
- `site/` — landing page for copilot-model-bridge.lohmann.io, deployed by `.github/workflows/pages.yml`; validate with `bash scripts/build-site.sh <empty-dir>`.

## Conventions

- **Zero external dependencies** beyond stdlib and Prometheus. No routers, no frameworks.
- **Handlers are factory functions** returning `http.HandlerFunc` (e.g., `handler.ChatCompletions(client, logger)`), not methods on a struct.
- **Structured logging** uses `log/slog` with JSON output. Pass `*slog.Logger` as a dependency, don't use global loggers.
- **Error responses** use the mode-appropriate format: OpenAI handlers use `oai.WriteError()`, Ollama handlers use `ollama.WriteError()`.
- **Package isolation**: `internal/ollama` must not import `internal/oai` or `internal/handler` and vice versa. Shared logic lives in `internal/copilot` (e.g., `ChatCompletion`).
- **E2E tests are build-tag gated** with `//go:build e2e`. They spin up the real server binary and call live Copilot.
- **Unit tests** use stdlib `testing` + `httptest` only. No test frameworks.
- **Configuration** is environment-variable-based (HOST, PORT, API_KEY, GITHUB_TOKEN, GH_PATH, LOG_LEVEL, MODE, DEFAULT_MODEL, COMPLETION_TIMEOUT, SSE_KEEPALIVE_INTERVAL, ADMIN_ADDR, ADMIN_TOKEN). CLI flags (`--host`, `--port`, `--mode`, `--default-model`) override env vars.
- **Commit identity**: commit with the locally configured git identity. Never set or override `user.name`/`user.email` (no `git config user.*`, `git -c user.email=…`, `--author`, or `GIT_AUTHOR_*`/`GIT_COMMITTER_*`). Never invent emails like `<login>@users.noreply.github.com` or `@example.com` — GitHub attributes legacy noreply addresses to whoever owns that login. CI rejects such commits.
