package copilot

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDo_RetriesWithFreshTokenAfter401(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		if r.Header.Get("Copilot-Integration-Id") != integrationID || r.Header.Get("X-GitHub-Api-Version") != apiVersion {
			t.Errorf("missing Copilot headers: %v", r.Header)
		}
		if r.Header.Get("Authorization") == "Bearer old" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	tokens := []string{"old", "new"}
	c := NewClient(Options{
		APIURL: srv.URL, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		tokenCommand: func(context.Context) (string, error) {
			tok := tokens[0]
			tokens = tokens[1:]
			return tok, nil
		},
	})
	resp, err := c.do(context.Background(), http.MethodGet, "/models", nil, "application/json", "")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(seen) != 2 || seen[1] != "Bearer new" {
		t.Fatalf("status %d, attempts %v", resp.StatusCode, seen)
	}
}

func TestDo_ConfiguredTokenIsNotRetried(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	c := NewClient(Options{GitHubToken: "static", APIURL: srv.URL})
	resp, err := c.do(context.Background(), http.MethodGet, "/models", nil, "application/json", "")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || calls != 1 {
		t.Fatalf("status %d after %d calls", resp.StatusCode, calls)
	}
}

func TestModels_FailedRefreshKeepsCachedCatalog(t *testing.T) {
	fail := false
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if fail {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Write([]byte(`{"data":[{"id":"m","model_picker_enabled":true,"supported_endpoints":["/responses"],"capabilities":{"type":"chat"}}]}`))
	}))
	defer srv.Close()
	c := NewClient(Options{GitHubToken: "t", APIURL: srv.URL, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if _, err := c.ListModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	fail = true
	c.catalogAt = time.Now().Add(-2 * catalogTTL)
	for range 3 {
		m, listed, err := c.lookupModel(context.Background(), "m")
		if err != nil || !listed || !m.Supports("/responses") {
			t.Fatalf("stale catalog not used: %+v %t %v", m, listed, err)
		}
	}
	if calls != 2 {
		t.Fatalf("expected one failed refresh, then backoff; got %d catalog calls", calls)
	}
}
