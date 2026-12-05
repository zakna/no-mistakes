package pipeline

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// The reason an operator gives with a review approval reaches the deferred
// finding filer and is stored on the step result, on the live gate and on a
// gate recovered after a daemon restart.
func TestFileDeferredFindings_ApprovalReasonReachesTheFilerAndTheStep(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		name := map[bool]string{false: "live", true: "recovered"}[recovered]
		t.Run(name, func(t *testing.T) {
			const reason = "Coverage rows deferred to the daily docs batch,\ndecision b of 2026-10-08"
			step, steps := runReviewApprovalWithReason(t, recovered, reason)
			calls := step.filings()
			if len(calls) != 1 {
				t.Fatalf("filings = %+v, want 1", calls)
			}
			if calls[0].reason != reason {
				t.Fatalf("filer reason = %q, want %q", calls[0].reason, reason)
			}
			if calls[0].answers["1"] != DeferralApproved {
				t.Fatalf("answer = %q, want %q", calls[0].answers["1"], DeferralApproved)
			}
			if len(steps) != 1 || steps[0].ApprovalReason == nil || *steps[0].ApprovalReason != reason {
				t.Fatalf("step approval reason = %+v, want %q", steps, reason)
			}
			if steps[0].Status != types.StepStatusCompleted {
				t.Fatalf("step status = %s, want completed", steps[0].Status)
			}
		})
	}
}

// An approval with no reason files with an empty reason and leaves the
// review step's approval_reason NULL, exactly as before.
func TestFileDeferredFindings_ApprovalWithoutAReasonRecordsNone(t *testing.T) {
	step, steps := runReviewApprovalWithReason(t, false, "")
	calls := step.filings()
	if len(calls) != 1 || calls[0].reason != "" {
		t.Fatalf("filings = %+v, want one with no reason", calls)
	}
	if len(steps) != 1 || steps[0].ApprovalReason != nil {
		t.Fatalf("step approval reason = %v, want NULL", steps[0].ApprovalReason)
	}
}

func TestFileDeferredFindings_SkippedGateCarriesNoReason(t *testing.T) {
	calls := runFilingGateCase(t, filingOnConfig(), warningFindings, types.ActionSkip)
	if len(calls) != 1 || calls[0].reason != "" {
		t.Fatalf("filings = %+v, want one skipped filing with no reason", calls)
	}
}

func runReviewApprovalWithReason(t *testing.T, recovered bool, reason string) (*filingStep, []*db.StepResult) {
	t.Helper()
	step := &filingStep{mockStep: newApprovalStep(types.StepReview, warningFindings)}
	database, p, run, repo := setupTest(t)
	exec := NewExecutor(database, p, filingOnConfig(), nil, []Step{step}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	workDir := t.TempDir()
	if recovered {
		findings := warningFindings
		if err := database.UpdateRunStatus(run.ID, types.RunRunning); err != nil {
			t.Fatal(err)
		}
		sr, err := database.InsertStepResult(run.ID, types.StepReview)
		if err != nil {
			t.Fatal(err)
		}
		if err := database.StartStep(sr.ID); err != nil {
			t.Fatal(err)
		}
		if err := database.ParkStepForApproval(run.ID, sr.ID, types.StepStatusAwaitingApproval, 0, 10, &findings); err != nil {
			t.Fatal(err)
		}
		if _, err := database.InsertReviewStepRound(sr.ID, 1, "initial", &findings, nil, "0123456789abcdef0123456789abcdef01234567", 10); err != nil {
			t.Fatal(err)
		}
		run, err = database.GetRun(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidateRecoveredRun(database, run, []Step{step}); err != nil {
			steps, _ := database.GetStepsByRun(run.ID)
			record, _ := json.MarshalIndent(map[string]any{"run": run, "steps": steps}, "", "  ")
			t.Fatalf("recovery fixture rejected: %v\n%s", err, record)
		}
		go func() { done <- exec.Resume(ctx, run, repo, workDir) }()
	} else {
		go func() { done <- exec.Execute(ctx, run, repo, workDir) }()
	}
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		select {
		case err := <-done:
			t.Fatalf("executor exited before approval: %v", err)
		default:
		}
		_, err = exec.RespondWithOverrides(types.StepReview, types.ActionApprove, nil, nil, nil, nil, reason)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	steps, err := database.GetStepsByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	return step, steps
}
