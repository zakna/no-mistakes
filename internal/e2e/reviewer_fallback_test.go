//go:build e2e && !windows

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

// These journeys drive the real no-mistakes binary (init -> git push -> daemon
// pipeline) with a reviewer fallback chain. The provider CLIs are replaced by
// shell stubs that print the refusal text the real CLIs print, so the oracle is
// the operator-visible contract in reference/global-config.md "Reviewer
// fallback": a quota, auth or eligibility refusal moves the review to the next
// entry; any other failure fails the review.

// installRefusingCLI replaces the harness's fake-agent link for each name with
// a stub that records its argv in logPath and runs body. body may exec the real
// fake agent through "$REAL" (a link whose basename is realName, so the fake
// agent dispatches on it).
func installRefusingCLI(t *testing.T, h *Harness, names []string, realName, logPath, body string) {
	t.Helper()
	realDir := filepath.Join(t.TempDir(), "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realLink := filepath.Join(realDir, realName)
	if err := os.Symlink(h.FakeAgent, realLink); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nREAL=" + shellQuote(realLink) + "\nprintf 'CALL %s %s\\n' \"$1\" \"$2\" >> " + shellQuote(logPath) + "\n" + body + "\n"
	for _, name := range names {
		p := filepath.Join(h.BinDir, name)
		_ = os.Remove(p)
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}


// TestReviewerFallback_AgyQuotaFallsBackToClaudeOpus: the configured agy
// reviewer exits with "Individual quota reached". The review moves to Claude
// Opus medium, the run completes, the step log names the move, and the
// post-fix rereview stays on Claude (agy is tried once only).
func TestReviewerFallback_AgyQuotaFallsBackToClaudeOpus(t *testing.T) {
	extra := "agent_config:\n" +
		"  claude: {model: default-e2e}\n" +
		"review_agents:\n" +
		"  reviewer:\n" +
		"    agent: antigravity\n" +
		"    model: gemini-4-neon-high\n" +
		"    fallback:\n" +
		"      - {agent: claude, model: opus, effort: medium}\n" +
		"      - {agent: antigravity, model: gemini-4-neon-medium}\n" +
		"      - {agent: codex, model: gpt-6.2-sol, effort: medium}\n"
	h := NewHarness(t, SetupOpts{Agent: "claude", Scenario: writeReviewAgentsRoutingScenario(t), GlobalConfigExtra: extra})
	agyLog := filepath.Join(t.TempDir(), "agy.log")
	installRefusingCLI(t, h, []string{"agy", "antigravity"}, "agy", agyLog,
		"echo 'Error: Individual quota reached for gemini-4-neon-high. Try again later.' >&2\nexit 1")

	if out, err := h.Run("init"); err != nil {
		t.Fatalf("nm init: %v\n%s", err, out)
	}
	const branch = "feature/reviewer-fallback-quota"
	h.CommitChange(branch, "feature.txt", "seed for review-agents routing\n", "add feature")
	h.PushToGate(branch)

	gated := waitForStepStatus(t, h, branch, types.StepReview, types.StepStatusAwaitingApproval, 120*time.Second)
	if gated == nil {
		t.Fatal("run did not park at the review gate")
	}
	h.RespondWithFindings(gated.ID, types.StepReview, types.ActionFix, []string{"routing-check"})
	run := h.WaitForRun(branch, 180*time.Second)
	if run.Status != types.RunCompleted {
		var e string
		if run.Error != nil {
			e = *run.Error
		}
		t.Fatalf("run status = %q, want completed (error: %s)", run.Status, e)
	}

	agyCalls := readLines(t, agyLog)
	t.Logf("agy invocations: %d", len(agyCalls))
	for _, c := range agyCalls {
		t.Logf("  agy argv: %.200s", c)
	}
	if len(agyCalls) != 1 || !strings.Contains(agyCalls[0], "--model gemini-4-neon-high") {
		t.Fatalf("want exactly one agy call with --model gemini-4-neon-high, got %q", agyCalls)
	}

	invs := h.AgentInvocations()
	review := firstInvocationMatching(invs, func(p string) bool {
		return strings.Contains(p, reviewTurnMarker) && !strings.Contains(p, rereviewTurnMarker) && !strings.Contains(p, fixTurnMarker)
	})
	rereview := firstInvocationMatching(invs, func(p string) bool {
		return strings.Contains(p, reviewTurnMarker) && strings.Contains(p, rereviewTurnMarker) && !strings.Contains(p, fixTurnMarker)
	})
	if review == nil || rereview == nil {
		t.Fatalf("missing review turns: review=%v rereview=%v", review != nil, rereview != nil)
	}
	t.Logf("initial review served by %s %s; rereview served by %s %s", review.Agent, modelArg(review.Args), rereview.Agent, modelArg(rereview.Args))
	if review.Agent != "claude" || rereview.Agent != "claude" {
		t.Fatalf("review agents = %q/%q, want claude/claude", review.Agent, rereview.Agent)
	}
	assertModelArg(t, "fallback review", review.Args, "opus")
	assertModelArg(t, "fallback rereview", rereview.Args, "opus")

	reviewLog := readStepLog(t, h, run.ID, string(types.StepReview))
	for _, line := range strings.Split(reviewLog, "\n") {
		if strings.Contains(line, "falling back") {
			t.Logf("review step log: %s", line)
		}
	}
	if !strings.Contains(reviewLog, "antigravity (model gemini-4-neon-high)") || !strings.Contains(reviewLog, "falling back to claude (model opus)") {
		t.Fatalf("review step log does not name the move from agy to claude opus:\n%s", reviewLog)
	}
}

// TestReviewerFallback_FullOwnerOrder: agy high refuses on quota, Claude Opus
// refuses on authentication, and Gemini Neon medium via agy serves the review.
func TestReviewerFallback_FullOwnerOrder(t *testing.T) {
	extra := "review_agents:\n" +
		"  reviewer:\n" +
		"    agent: antigravity\n" +
		"    model: gemini-4-neon-high\n" +
		"    fallback:\n" +
		"      - {agent: claude, model: opus, effort: medium}\n" +
		"      - {agent: antigravity, model: gemini-4-neon-medium}\n" +
		"      - {agent: codex, model: gpt-6.2-sol, effort: medium}\n"
	h := NewHarness(t, SetupOpts{Agent: "codex", GlobalConfigExtra: extra})
	agyLog := filepath.Join(t.TempDir(), "agy.log")
	claudeLog := filepath.Join(t.TempDir(), "claude.log")
	installRefusingCLI(t, h, []string{"agy", "antigravity"}, "agy", agyLog,
		"case \"$*\" in *gemini-4-neon-medium*) exec \"$REAL\" \"$@\";; esac\n"+
			"echo 'Error: Individual quota reached.' >&2\nexit 1")
	installRefusingCLI(t, h, []string{"claude"}, "claude", claudeLog,
		"cat >/dev/null\necho 'Authentication required. Please run /login' >&2\nexit 1")

	if out, err := h.Run("init"); err != nil {
		t.Fatalf("nm init: %v\n%s", err, out)
	}
	const branch = "feature/reviewer-fallback-order"
	h.CommitChange(branch, "feature.txt", "owner order\n", "add feature")
	h.PushToGate(branch)
	run := h.WaitForRun(branch, 180*time.Second)
	if run.Status != types.RunCompleted {
		var e string
		if run.Error != nil {
			e = *run.Error
		}
		t.Fatalf("run status = %q, want completed (error: %s)", run.Status, e)
	}
	agyCalls := readLines(t, agyLog)
	claudeCalls := readLines(t, claudeLog)
	t.Logf("agy calls=%d claude calls=%d", len(agyCalls), len(claudeCalls))
	if len(claudeCalls) != 1 {
		t.Fatalf("claude calls = %d, want 1", len(claudeCalls))
	}
	if len(agyCalls) != 2 || !strings.Contains(agyCalls[0], "gemini-4-neon-high") || !strings.Contains(agyCalls[1], "gemini-4-neon-medium") {
		t.Fatalf("agy calls = %q, want high then medium", agyCalls)
	}
	review := firstInvocationMatching(h.AgentInvocations(), func(p string) bool { return strings.Contains(p, reviewTurnMarker) })
	if review == nil || review.Agent != "antigravity" || modelArg(review.Args) != "gemini-4-neon-medium" {
		t.Fatalf("review not served by antigravity gemini-4-neon-medium")
	}
	t.Logf("review served by %s %s", review.Agent, modelArg(review.Args))
	reviewLog := readStepLog(t, h, run.ID, string(types.StepReview))
	for _, line := range strings.Split(reviewLog, "\n") {
		if strings.Contains(line, "falling back") {
			t.Logf("review step log: %s", line)
		}
	}
	if !strings.Contains(reviewLog, "falling back to claude (model opus)") || !strings.Contains(reviewLog, "falling back to antigravity (model gemini-4-neon-medium)") {
		t.Fatalf("step log lacks both moves:\n%s", reviewLog)
	}
}

// TestReviewerFallback_NonRefusalCrashDoesNotFallBack is adversarial: agy
// crashes with an error that is not a refusal. The review must fail and the
// fallback reviewer must never run.
func TestReviewerFallback_NonRefusalCrashDoesNotFallBack(t *testing.T) {
	extra := "review_agents:\n" +
		"  reviewer:\n" +
		"    agent: antigravity\n" +
		"    fallback:\n" +
		"      - {agent: claude, model: opus, effort: medium}\n"
	h := NewHarness(t, SetupOpts{Agent: "claude", GlobalConfigExtra: extra})
	agyLog := filepath.Join(t.TempDir(), "agy.log")
	installRefusingCLI(t, h, []string{"agy", "antigravity"}, "agy", agyLog,
		"echo 'panic: runtime error: invalid memory address or nil pointer dereference' >&2\nexit 2")
	assertReviewFailsWithoutClaude(t, h, "feature/reviewer-fallback-crash", agyLog, "nil pointer dereference")
}

// TestReviewerFallback_LastEntryRefusedFails: every entry refuses, so review
// fails without approval and names the exhausted chain.
func TestReviewerFallback_LastEntryRefusedFails(t *testing.T) {
	extra := "review_agents:\n" +
		"  reviewer:\n" +
		"    agent: antigravity\n" +
		"    fallback:\n" +
		"      - {agent: antigravity, model: gemini-4-neon-medium}\n"
	h := NewHarness(t, SetupOpts{Agent: "claude", GlobalConfigExtra: extra})
	agyLog := filepath.Join(t.TempDir(), "agy.log")
	installRefusingCLI(t, h, []string{"agy", "antigravity"}, "agy", agyLog,
		"echo 'Eligibility check failed for this account' >&2\nexit 1")
	assertReviewFailsWithoutClaude(t, h, "feature/reviewer-fallback-exhausted", agyLog, "no configured reviewer is left to try")
	if n := len(readLines(t, agyLog)); n != 2 {
		t.Fatalf("agy calls = %d, want 2 (both chain entries tried)", n)
	}
}

func assertReviewFailsWithoutClaude(t *testing.T, h *Harness, branch, agyLog, wantErr string) {
	t.Helper()
	if out, err := h.Run("init"); err != nil {
		t.Fatalf("nm init: %v\n%s", err, out)
	}
	h.CommitChange(branch, "feature.txt", "x\n", "add feature")
	h.PushToGate(branch)
	run := h.WaitForRun(branch, 180*time.Second)
	var e string
	if run.Error != nil {
		e = *run.Error
	}
	t.Logf("run status=%s error=%s", run.Status, e)
	if run.Status == types.RunCompleted {
		t.Fatalf("run completed; want the review to fail")
	}
	reviewLog := readStepLog(t, h, run.ID, string(types.StepReview))
	if !strings.Contains(e+reviewLog, wantErr) {
		t.Fatalf("want %q in run error or review log; error=%s\nlog:\n%s", wantErr, e, reviewLog)
	}
	for _, line := range strings.Split(reviewLog, "\n") {
		if strings.Contains(line, "fall") || strings.Contains(line, wantErr) {
			t.Logf("review step log: %s", line)
		}
	}
	if review := firstInvocationMatching(h.AgentInvocations(), func(p string) bool { return strings.Contains(p, reviewTurnMarker) }); review != nil {
		t.Fatalf("a review turn reached %s; want no review served", review.Agent)
	}
	t.Logf("agy calls: %d", len(readLines(t, agyLog)))
}
