package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// reviewerStub answers every call with err, or with a result naming itself.
type reviewerStub struct {
	name  string
	err   error
	calls int
}

func (s *reviewerStub) Name() string { return s.name }
func (s *reviewerStub) Close() error { return nil }
func (s *reviewerStub) Run(context.Context, RunOpts) (*Result, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return &Result{Text: s.name}, nil
}

// Antigravity messages are the ones recorded in real review step logs.
func reviewerRefusals() map[string]error {
	return map[string]error{
		"agy quota":          errors.New("antigravity exited: exit status 3: error: Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 73h55m1s."),
		"agy auth":           errors.New("antigravity exited: exit status 1: Authentication required. Please visit the URL to log in:"),
		"agy eligibility":    errors.New(`antigravity exited: exit status 1: error: Eligibility check failed: Get "https://www.googleapis.com/oauth2/v2/userinfo": Bad Gateway`),
		"agy reported quota": errors.New("antigravity reported error: Individual quota reached."),
		"agy reported auth":  errors.New("antigravity reported error: Authentication required."),
		"codex quota":        errors.New("codex exited: exit status 1: You've hit your usage limit."),
		"codex auth":         errors.New("codex exited: exit status 1: unexpected status 401 Unauthorized"),
		"claude usage limit": fmt.Errorf("claude exited: exit status 1: %w", &claudeAPIError{Status: 429, Message: "rejected", UsageLimitReached: true}),
		"claude auth":        fmt.Errorf("claude exited: exit status 1: %w", &claudeAPIError{Status: 401, Message: "rejected"}),
		"claude login":       errors.New("claude exited: exit status 1: Invalid API key · Please run /login"),
	}
}

func TestReviewerFallbackAdvancesOnEachRefusal(t *testing.T) {
	for name, refusal := range reviewerRefusals() {
		t.Run(name, func(t *testing.T) {
			first := &reviewerStub{name: "first", err: refusal}
			second := &reviewerStub{name: "second"}
			third := &reviewerStub{name: "third"}
			ag := NewReviewerFallback([]Agent{first, second, third}, []string{"first", "second", "third"})
			result, err := ag.Run(context.Background(), RunOpts{Purpose: "review"})
			if err != nil || result.Text != "second" {
				t.Fatalf("result = %+v, error = %v, want the second reviewer", result, err)
			}
			if first.calls != 1 || second.calls != 1 || third.calls != 0 {
				t.Fatalf("calls = %d/%d/%d, want 1/1/0", first.calls, second.calls, third.calls)
			}
		})
	}
}

func TestReviewerFallbackFollowsOrderAndStaysAdvanced(t *testing.T) {
	refusals := reviewerRefusals()
	primary := &reviewerStub{name: "antigravity", err: refusals["agy quota"]}
	opus := &reviewerStub{name: "claude", err: refusals["claude auth"]}
	neon := &reviewerStub{name: "antigravity", err: refusals["agy eligibility"]}
	sol := &reviewerStub{name: "codex"}
	ag := NewReviewerFallback([]Agent{primary, opus, neon, sol},
		[]string{"antigravity (model high)", "claude (model opus)", "antigravity (model medium)", "codex (model sol)"})
	var log []string
	for range 2 {
		result, err := ag.Run(context.Background(), RunOpts{OnLifecycle: func(e LifecycleEvent) {
			if e.Phase == LifecyclePhaseFallback {
				log = append(log, e.Message)
			}
		}})
		if err != nil || result.Text != "codex" {
			t.Fatalf("result = %+v, error = %v", result, err)
		}
	}
	if primary.calls != 1 || opus.calls != 1 || neon.calls != 1 || sol.calls != 2 {
		t.Fatalf("calls = %d/%d/%d/%d, want 1/1/1/2", primary.calls, opus.calls, neon.calls, sol.calls)
	}
	if len(log) != 3 || !strings.Contains(log[2], "antigravity (model medium)") || !strings.Contains(log[2], "falling back to codex (model sol)") {
		t.Fatalf("fallback log = %q", log)
	}
}

func TestReviewerFallbackFailsWhenEveryReviewerRefuses(t *testing.T) {
	refusal := reviewerRefusals()["agy auth"]
	first := &reviewerStub{name: "first", err: refusal}
	second := &reviewerStub{name: "second", err: refusal}
	_, err := NewReviewerFallback([]Agent{first, second}, []string{"first", "second"}).Run(context.Background(), RunOpts{})
	if !errors.Is(err, refusal) || !strings.Contains(err.Error(), "no configured reviewer is left") {
		t.Fatalf("error = %v", err)
	}
}

func TestReviewerFallbackKeepsOtherFailures(t *testing.T) {
	for name, failure := range map[string]error{
		"crash":              errors.New("antigravity exited: exit status 2: panic"),
		"missing binary":     errors.New("antigravity start: executable not found"),
		"reported other":     errors.New("antigravity reported error: invalid tool call"),
		"quoted by a parser": errors.New("antigravity output parse: Authentication required"),
		"schema":             rejectStructuredOutput(errors.New("antigravity exited: quota exceeded")),
		"timeout":            context.DeadlineExceeded,
		"cancelled":          context.Canceled,
	} {
		t.Run(name, func(t *testing.T) {
			first := &reviewerStub{name: "first", err: failure}
			second := &reviewerStub{name: "second"}
			_, err := NewReviewerFallback([]Agent{first, second}, []string{"first", "second"}).Run(context.Background(), RunOpts{})
			if !errors.Is(err, failure) || second.calls != 0 {
				t.Fatalf("error = %v, next reviewer calls = %d", err, second.calls)
			}
		})
	}
}
