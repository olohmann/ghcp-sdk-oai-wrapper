package copilot

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
)

// tokenSource provides the GitHub token sent to Copilot: a configured token,
// or the GitHub CLI's token, which is re-read after Copilot rejects it.
type tokenSource struct {
	static string
	run    func(context.Context) (string, error)

	mu     sync.Mutex
	cached string
}

func newTokenSource(static string, run func(context.Context) (string, error)) *tokenSource {
	if run == nil {
		run = ghAuthToken
	}
	return &tokenSource{static: strings.TrimSpace(static), run: run}
}

func (s *tokenSource) source() string {
	if s.static != "" {
		return "GITHUB_TOKEN"
	}
	return "gh auth token"
}

func (s *tokenSource) token(ctx context.Context) (string, error) {
	if s.static != "" {
		return s.static, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cached != "" {
		return s.cached, nil
	}
	token, err := s.run(ctx)
	if err != nil {
		return "", fmt.Errorf("no GitHub token: set GITHUB_TOKEN or sign in with `gh auth login`: %w", err)
	}
	s.cached = token
	return token, nil
}

// invalidate drops a rejected token and reports whether a retry could use a
// different one.
func (s *tokenSource) invalidate(rejected string) bool {
	if s.static != "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cached != rejected {
		return true // already replaced by a concurrent request
	}
	s.cached = ""
	return true
}

func ghAuthToken(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "gh", "auth", "token").Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("gh auth token: %s", strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", fmt.Errorf("gh auth token: %w", err)
	}
	token := strings.TrimSpace(string(out))
	if token == "" {
		return "", errors.New("gh auth token returned no token")
	}
	return token, nil
}
