package db

import (
	"path/filepath"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

// SetApprovalReason records a reason on any parked step, survives the
// step's completion, and refuses a step that is not parked.
func TestSetApprovalReasonOnAParkedReviewStep(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	repo, err := d.InsertRepo("/synthetic", "origin", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.InsertRun(repo.ID, "feature", "head", "base")
	if err != nil {
		t.Fatal(err)
	}
	step, err := d.InsertStepResult(run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetApprovalReason(step.ID, "too early"); err == nil {
		t.Fatal("a step that is not parked accepted an approval reason")
	}
	findings := `{"findings":[{"id":"1","severity":"warning","description":"defect"}]}`
	if err := d.ParkStepForApproval(run.ID, step.ID, types.StepStatusAwaitingApproval, 0, 10, &findings); err != nil {
		t.Fatal(err)
	}
	const reason = "deferred to the docs batch"
	if err := d.SetApprovalReason(step.ID, reason); err != nil {
		t.Fatal(err)
	}
	if err := d.CompleteStep(step.ID, 0, 10, "review.log"); err != nil {
		t.Fatal(err)
	}
	got, err := d.GetStepResult(step.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ApprovalReason == nil || *got.ApprovalReason != reason {
		t.Fatalf("approval reason = %v, want %q", got.ApprovalReason, reason)
	}
	if got.TestOverrideReason() != "" {
		t.Fatalf("a review reason qualified as a Test exception: %q", got.TestOverrideReason())
	}
}
