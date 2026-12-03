package agent

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

type fallbackAgent struct {
	agents []Agent
	// reviewer marks an operator's explicit reviewer chain. It advances only
	// on a quota, authentication or eligibility refusal, and it stays on the
	// agent it advanced to. identities names its entries in the log, because
	// two entries can share a harness and differ only by model.
	reviewer   bool
	identities []string
	position   atomic.Int64
}

// NewReviewerFallback returns an Agent that serves reviews from agents in
// order. identities[i] names agents[i] in the fallback log.
func NewReviewerFallback(agents []Agent, identities []string) Agent {
	return &fallbackAgent{
		agents:     append([]Agent(nil), agents...),
		reviewer:   true,
		identities: append([]string(nil), identities...),
	}
}

// NewFallback returns an Agent that tries each agent in order when an
// invocation fails because the current agent process is unavailable.
func NewFallback(agents []Agent) Agent {
	switch len(agents) {
	case 0:
		return nil
	case 1:
		return agents[0]
	default:
		copied := make([]Agent, len(agents))
		copy(copied, agents)
		return &fallbackAgent{agents: copied}
	}
}

func (a *fallbackAgent) Name() string {
	if len(a.agents) == 0 {
		return ""
	}
	return a.agents[a.position.Load()].Name()
}

func (a *fallbackAgent) SupportsSessionResume() bool {
	for _, current := range a.agents {
		if SupportsSessionResume(current) {
			return true
		}
	}
	return false
}

func (a *fallbackAgent) SupportsSessionProvider(provider string) bool {
	for _, current := range a.agents {
		if SupportsSessionProvider(current, provider) {
			return true
		}
	}
	return false
}

func (a *fallbackAgent) ReportsAgentAttempts() bool { return true }

// NeutralizesGateInstructions fails closed over the whole fallback set: the
// wrapper may invoke any member, so it neutralizes the target repo's project
// agent-instruction files only if EVERY member does. A single unverified member
// makes the wrapper report false so the gate is refused rather than risk that
// member running unneutralized.
func (a *fallbackAgent) NeutralizesGateInstructions() bool {
	if len(a.agents) == 0 {
		return false
	}
	for _, current := range a.agents {
		if !NeutralizesGateInstructions(current) {
			return false
		}
	}
	return true
}

func (a *fallbackAgent) Run(ctx context.Context, opts RunOpts) (*Result, error) {
	start := int(a.position.Load())
	candidates := a.agents[start:]
	if opts.Session != nil && opts.Session.ID != "" && opts.Session.Agent != "" {
		candidates = nil
		for _, current := range a.agents {
			if SupportsSessionProvider(current, opts.Session.Agent) {
				candidates = append(candidates, current)
				break
			}
		}
		if len(candidates) == 0 {
			return nil, fmt.Errorf("session provider %q is not configured", opts.Session.Agent)
		}
	}
	var lastErr error
	for i, current := range candidates {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		currentOpts := opts
		if currentOpts.Session != nil && currentOpts.Session.ID == "" && !SupportsSessionResume(current) {
			currentOpts.Session = nil
			currentOpts.SessionFallback = false
		}
		startedAt := time.Now()
		result, err := current.Run(ctx, currentOpts)
		if !ReportsAgentAttempts(current) {
			emitAgentAttempt(currentOpts, current.Name(), result, err, startedAt, time.Now())
		}
		if err == nil {
			if result != nil && result.Provider == "" {
				result.Provider = current.Name()
			}
			return result, nil
		}
		lastErr = err
		// A fallback is another attempt inside this invocation's existing
		// bounded context, not a fresh timeout policy. Once that context has
		// expired or been cancelled, the next candidate cannot start
		// meaningfully. Preserve the current adapter's report for the caller's
		// timeout diagnostic, but do not announce or instrument an attempt that
		// will inherit an already-dead context.
		if context.Cause(ctx) != nil {
			return nil, err
		}
		if !a.reviewer {
			if i == len(candidates)-1 || !isAgentUnavailableError(err) {
				return nil, err
			}
			emitAgentFallback(opts, current.Name(), candidates[i+1].Name(), err)
			continue
		}
		if opencodeReplayUnsafe(err) || !isReviewerRefusalError(err) {
			return nil, err
		}
		if i == len(candidates)-1 {
			return nil, fmt.Errorf("no configured reviewer is left to try: %w", err)
		}
		// Concurrent turns may advance the same chain; it only moves forward.
		to := int64(start + i + 1)
		for from := a.position.Load(); from < to && !a.position.CompareAndSwap(from, to); from = a.position.Load() {
		}
		emitAgentFallback(opts, a.identities[start+i], a.identities[start+i+1], err)
	}
	return nil, lastErr
}

func (a *fallbackAgent) Close() error {
	var errs []string
	for _, ag := range a.agents {
		if err := ag.Close(); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", ag.Name(), err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("close fallback agents: %s", strings.Join(errs, "; "))
	}
	return nil
}

func isAgentUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	unavailable := []string{
		" start:",
		"start server ",
		" server: start server ",
		" exited:",
		" reported exit code ",
	}
	for _, needle := range unavailable {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func fallbackReason(err error) string {
	if err == nil {
		return "unknown error"
	}
	text := strings.Join(strings.Fields(err.Error()), " ")
	const max = 160
	if len([]rune(text)) <= max {
		return text
	}
	runes := []rune(text)
	return string(runes[:max]) + "..."
}
