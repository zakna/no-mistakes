package branchsync

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/db"
	gatepkg "github.com/kunchenguid/no-mistakes/internal/gate"
	gitpkg "github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

const staleGateBranch = "feature/recover"

// rebasedTerminalOptions shape the fixture's deliberate deviations.
type rebasedTerminalOptions struct {
	// withoutReviewAuthority leaves review_approved_head_sha NULL, as a run
	// that never completed a review would.
	withoutReviewAuthority bool
}

// newRebasedTerminalFixture is the custody shape behind a fresh-run mirror
// refusal. The default branch advanced after submission, so the pipeline
// rebased the submitted commit in a detached worktree of the gate and resolved
// its replayed lines differently. Review approved that rebase, Test committed
// a fix, and the run then failed with its terminal head verified. The gate
// branch still holds the exact pre-rebase submitted head, which the recovered
// head does not descend from and whose content no live commit copies cleanly.
// The operator's clean checkout sits at the recovered head.
func newRebasedTerminalFixture(t *testing.T, opts rebasedTerminalOptions) (*recoverFixture, string) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	remote := filepath.Join(root, "upstream.git")
	mustRun(t, root, "init", "--bare", remote)

	local := filepath.Join(root, "operator")
	mustRun(t, root, "init", "-b", "main", local)
	configureIdentity(t, local)
	mustWrite(t, filepath.Join(local, "file.txt"), "base\n")
	mustRun(t, local, "add", "file.txt")
	mustRun(t, local, "commit", "-m", "base")
	base := mustRun(t, local, "rev-parse", "HEAD")
	mustRun(t, local, "checkout", "-b", staleGateBranch)
	mustWrite(t, filepath.Join(local, "feature.txt"), "feature\n")
	mustRun(t, local, "add", "feature.txt")
	mustRun(t, local, "commit", "-m", "feature")
	submitted := mustRun(t, local, "rev-parse", "HEAD")

	gate := filepath.Join(root, "gate.git")
	mustRun(t, root, "init", "--bare", gate)
	mustRun(t, local, "push", gate, "refs/heads/main:refs/heads/main", "refs/heads/"+staleGateBranch+":refs/heads/"+staleGateBranch)

	mustRun(t, local, "checkout", "main")
	mustWrite(t, filepath.Join(local, "upstream.txt"), "upstream advance\n")
	mustRun(t, local, "add", "upstream.txt")
	mustRun(t, local, "commit", "-m", "upstream advance")
	advanced := mustRun(t, local, "rev-parse", "HEAD")
	mustRun(t, local, "push", gate, "refs/heads/main:refs/heads/main")
	mustRun(t, local, "checkout", staleGateBranch)

	runWorktree := filepath.Join(root, "run-worktree")
	mustRun(t, gate, "worktree", "add", "--detach", runWorktree, advanced)
	configureIdentity(t, runWorktree)
	mustRun(t, runWorktree, "cherry-pick", submitted)
	mustWrite(t, filepath.Join(runWorktree, "feature.txt"), "feature, resolved during the rebase\n")
	mustRun(t, runWorktree, "commit", "-a", "--amend", "--no-edit")
	mustWrite(t, filepath.Join(runWorktree, "review-fix.txt"), "review fix\n")
	mustRun(t, runWorktree, "add", "review-fix.txt")
	mustRun(t, runWorktree, "commit", "-m", "no-mistakes(review): fix")
	reviewed := mustRun(t, runWorktree, "rev-parse", "HEAD")
	mustWrite(t, filepath.Join(runWorktree, "test-fix.txt"), "test fix\n")
	mustRun(t, runWorktree, "add", "test-fix.txt")
	mustRun(t, runWorktree, "commit", "-m", "no-mistakes(test): fix")
	recovered := mustRun(t, runWorktree, "rev-parse", "HEAD")
	mustRun(t, gate, "worktree", "remove", runWorktree)

	database, err := db.Open(filepath.Join(root, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	repo, err := database.InsertRepo(local, remote, "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := database.InsertRun(repo.ID, staleGateBranch, submitted, base)
	if err != nil {
		t.Fatal(err)
	}
	if !opts.withoutReviewAuthority {
		if err := database.UpdateRunReviewApprovedHeadSHA(run.ID, reviewed); err != nil {
			t.Fatal(err)
		}
	}
	if err := database.UpdateRunStatusWithVerifiedHead(run.ID, types.RunFailed, recovered); err != nil {
		t.Fatal(err)
	}
	run, _ = database.GetRun(run.ID)

	// The operator checked the recovered head out through a temporary ref,
	// because the object is otherwise unreferenced in the gate.
	mustRun(t, gate, "update-ref", "refs/no-mistakes/test-recovered", recovered)
	mustRun(t, local, "fetch", "--no-tags", gate, "refs/no-mistakes/test-recovered")
	mustRun(t, gate, "update-ref", "-d", "refs/no-mistakes/test-recovered")
	mustRun(t, local, "reset", "--hard", recovered)

	f := &recoverFixture{
		t: t, ctx: ctx, db: database, repo: repo, run: run,
		service: &Service{DB: database, Repo: repo, WorkDir: local, GateDir: gate},
		local:   local, gate: gate, remote: remote,
		base: base, submitted: submitted, preserved: recovered,
	}
	if got := mustRun(t, gate, "rev-parse", "refs/heads/"+staleGateBranch); got != submitted {
		t.Fatalf("fixture gate branch = %s, want the submitted head %s", got, submitted)
	}
	if isAncestor(ctx, gate, submitted, recovered) {
		t.Fatal("fixture recovered head still descends from the submitted head")
	}
	// Without the recovery fix, a fresh submission of the recovered head is
	// refused: the pre-rebase head is divergent and unproven.
	if _, err := gatepkg.PlanStaleBranchReconciliation(ctx, gate, local, staleGateBranch, recovered, ""); err == nil {
		t.Fatal("fixture does not reproduce the fresh-run mirror refusal")
	}
	return f, reviewed
}

func staleGateArchiveTag(head string) string {
	return "refs/tags/no-mistakes-abandoned/" + staleGateBranch + "/" + head
}

// commitOutsideRecoveredHistory adds one gate commit on top of the submitted
// head that the recovered head does not contain, and returns it.
func commitOutsideRecoveredHistory(t *testing.T, f *recoverFixture) string {
	t.Helper()
	side := filepath.Join(filepath.Dir(f.local), "side-worktree")
	mustRun(t, f.gate, "worktree", "add", "--detach", side, f.submitted)
	configureIdentity(t, side)
	mustWrite(t, filepath.Join(side, "side.txt"), "outside the recovered history\n")
	mustRun(t, side, "add", "side.txt")
	mustRun(t, side, "commit", "-m", "outside the recovered history")
	sha := mustRun(t, side, "rev-parse", "HEAD")
	mustRun(t, f.gate, "update-ref", "refs/no-mistakes/test-side", sha)
	mustRun(t, f.gate, "worktree", "remove", side)
	return sha
}

// commitLocalFollowUp adds the operator's next commit after custody returns.
func commitLocalFollowUp(t *testing.T, f *recoverFixture) string {
	t.Helper()
	mustWrite(t, filepath.Join(f.local, "follow-up.txt"), "follow-up\n")
	mustRun(t, f.local, "add", "follow-up.txt")
	mustRun(t, f.local, "commit", "-m", "follow-up")
	return mustRun(t, f.local, "rev-parse", "HEAD")
}

// TestRecoverArchivesThePreRebaseGateHeadSoAFreshRunIsNotRefused pins the
// recovery half of the fresh-run mirror refusal: returning custody at a
// reviewed rebase archives the run's exact pre-rebase submitted head and only
// then deletes the stale gate branch, so the operator's next `axi run` from a
// descendant of the recovered head reconciles nothing and is not refused.
func TestRecoverArchivesThePreRebaseGateHeadSoAFreshRunIsNotRefused(t *testing.T) {
	t.Parallel()

	f, _ := newRebasedTerminalFixture(t, rebasedTerminalOptions{})

	state := f.service.Recover(f.ctx, false)
	if !state.Recovered || state.State != StateCustodyReturned || state.Safety != "custody_returned" {
		t.Fatalf("recovery = %#v", state)
	}
	if got := mustRun(t, f.gate, "rev-parse", staleGateArchiveTag(f.submitted)); got != f.submitted {
		t.Fatalf("archive tag = %s, want the pre-rebase head %s", got, f.submitted)
	}
	if !gatepkg.ArchivedHeadRecorded(f.ctx, f.gate, staleGateBranch, f.submitted) {
		t.Fatal("the gate does not record the archived pre-rebase head")
	}
	if _, exists, err := gitpkg.DirectRefTarget(f.ctx, f.gate, "refs/heads/"+staleGateBranch); err != nil || exists {
		t.Fatalf("stale gate branch still exists after recovery (err %v)", err)
	}
	if got := mustRun(t, f.gate, "rev-parse", f.anchorRef()); got != f.preserved {
		t.Fatalf("gate recovery anchor = %s, want %s", got, f.preserved)
	}

	local := commitLocalFollowUp(t, f)
	again, _, _ := f.service.inspect(f.ctx)
	if again.Safety != "custody_returned" || again.NextAction == nil || again.NextAction.Code != "run_pipeline" {
		t.Fatalf("post-recovery status = %s / %#v", again.Safety, again.NextAction)
	}
	// The exact call a fresh `axi run` makes before its gate push.
	result, err := gatepkg.ReconcileStaleBranch(f.ctx, f.gate, f.local, staleGateBranch, local, "")
	if err != nil {
		t.Fatalf("fresh-run mirror preparation refused after recovery: %v", err)
	}
	if result.Reconciled {
		t.Fatalf("fresh run reconciled %#v; recovery should have left nothing stale", result)
	}
	if second := f.service.Recover(f.ctx, false); !second.Recovered || second.Changed {
		t.Fatalf("repeated recovery = %#v", second)
	}
}

// TestRecoverLeavesAnUnprovenStaleGateHeadInPlace pins the fail-closed edges:
// recovery deletes the gate branch only for the run's own submitted head
// replaced by a review-approved recovered head. Every other shape keeps the
// earlier behavior - custody returns, and the gate branch and tags are
// untouched, so the fresh run still refuses with its own at-risk report.
func TestKeepLocalRecoverArchivesThePreRebaseGateHead(t *testing.T) {
	t.Parallel()
	f, _ := newRebasedTerminalFixture(t, rebasedTerminalOptions{})

	state := f.service.Recover(f.ctx, true)
	if !state.Recovered || state.State != StateCustodyReturned {
		t.Fatalf("keep-local recovery = %#v", state)
	}
	if got := mustRun(t, f.gate, "rev-parse", staleGateArchiveTag(f.submitted)); got != f.submitted {
		t.Fatalf("archive tag = %s, want pre-rebase submitted head %s", got, f.submitted)
	}
	if _, exists, err := gitpkg.DirectRefTarget(f.ctx, f.gate, "refs/heads/"+staleGateBranch); err != nil || exists {
		t.Fatalf("stale gate branch still exists after keep-local recovery (err %v)", err)
	}
	if got := mustRun(t, f.gate, "rev-parse", f.anchorRef()); got != f.preserved {
		t.Fatalf("gate recovery anchor = %s, want preserved head %s", got, f.preserved)
	}
}

func TestCustodyReturnedDoesNotOfferRunWhenFreshMirrorReconciliationFails(t *testing.T) {
	t.Parallel()
	f, _ := newRebasedTerminalFixture(t, rebasedTerminalOptions{})
	if err := f.db.SetRunCustodyReturned(f.run.ID); err != nil {
		t.Fatal(err)
	}

	state, _, ok := f.service.inspect(f.ctx)
	if !ok {
		t.Fatal("custody-returned run was not inspected")
	}
	if state.NextAction != nil && state.NextAction.Code == "run_pipeline" {
		t.Fatalf("status offers a fresh run although mirror reconciliation refuses: %#v", state)
	}
	if state.Safety == "custody_returned" {
		t.Fatalf("status reports ready custody although the mirror is unsafe: %#v", state)
	}
}

func TestRecoverSurfacesAStaleGateArchiveFailure(t *testing.T) {
	for _, keepLocal := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "keep_local"}[keepLocal], func(t *testing.T) {
			f, _ := newRebasedTerminalFixture(t, rebasedTerminalOptions{})
			wrongHead := f.preserved
			tag := staleGateArchiveTag(f.submitted)
			mustRun(t, f.gate, "update-ref", tag, wrongHead)

			state := f.service.Recover(f.ctx, keepLocal)
			if state.Recovered || state.Safety == "custody_returned" || state.Error == "" {
				t.Fatalf("recovery hid the stale gate archive failure: %#v", state)
			}
			if got := mustRun(t, f.gate, "rev-parse", "refs/heads/"+staleGateBranch); got != f.submitted {
				t.Fatalf("gate branch = %s, want untouched submitted head %s", got, f.submitted)
			}
			run, err := f.db.GetRun(f.run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if run.CustodyReturnedAt != nil {
				t.Fatalf("custody was stamped despite archive failure: %+v", run)
			}
		})
	}
}

func TestArchiveStaleSubmittedGateHeadRequiresWorktreeProof(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *recoverFixture)
	}{
		{name: "different branch", mutate: func(t *testing.T, f *recoverFixture) { mustRun(t, f.local, "checkout", "-b", "other") }},
		{name: "head behind recovered", mutate: func(t *testing.T, f *recoverFixture) { mustRun(t, f.local, "reset", "--hard", f.submitted) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newRebasedTerminalFixture(t, rebasedTerminalOptions{})
			tc.mutate(t, f)
			archived, err := f.service.archiveStaleSubmittedGateHead(f.ctx, f.run)
			if err != nil || archived.Reconciled {
				t.Fatalf("archive = %+v, err %v; wrong worktree evidence must be a no-op", archived, err)
			}
			if got := mustRun(t, f.gate, "rev-parse", "refs/heads/"+staleGateBranch); got != f.submitted {
				t.Fatalf("gate branch = %s, want untouched submitted head %s", got, f.submitted)
			}
			if _, exists, err := gitpkg.DirectRefTarget(f.ctx, f.gate, staleGateArchiveTag(f.submitted)); err != nil || exists {
				t.Fatalf("unexpected archive tag after guard refusal (exists %v, err %v)", exists, err)
			}
		})
	}
}

func TestArchiveStaleSubmittedGateHeadRefusesAConflictingAnchor(t *testing.T) {
	f, _ := newRebasedTerminalFixture(t, rebasedTerminalOptions{})
	mustRun(t, f.gate, "update-ref", f.anchorRef(), f.submitted)

	archived, err := f.service.archiveStaleSubmittedGateHead(f.ctx, f.run)
	if err == nil || archived.Reconciled {
		t.Fatalf("archive = %+v, err %v; conflicting recovery evidence must refuse", archived, err)
	}
	if got := mustRun(t, f.gate, "rev-parse", "refs/heads/"+staleGateBranch); got != f.submitted {
		t.Fatalf("gate branch = %s, want untouched submitted head %s", got, f.submitted)
	}
}

func TestRecoverRestoresStaleGateHeadWhenCustodyStampFails(t *testing.T) {
	for _, keepLocal := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "keep_local"}[keepLocal], func(t *testing.T) {
			f, _ := newRebasedTerminalFixture(t, rebasedTerminalOptions{})
			f.service.markRunsCustodyReturned = func([]string) error { return errors.New("injected stamp failure") }

			state := f.service.Recover(f.ctx, keepLocal)
			if state.Recovered || state.Safety != "blocked_recover_stamp_failed" {
				t.Fatalf("recovery after stamp failure = %#v", state)
			}
			if got := mustRun(t, f.gate, "rev-parse", "refs/heads/"+staleGateBranch); got != f.submitted {
				t.Fatalf("restored gate branch = %s, want submitted head %s", got, f.submitted)
			}
		})
	}
}

func TestRecoverReportsStaleGateRestoreFailure(t *testing.T) {
	for _, keepLocal := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "keep_local"}[keepLocal], func(t *testing.T) {
			f, _ := newRebasedTerminalFixture(t, rebasedTerminalOptions{})
			f.service.markRunsCustodyReturned = func([]string) error { return errors.New("injected stamp failure") }
			f.service.beforeRecoverStaleBranchRestore = func() {
				mustRun(t, f.gate, "update-ref", "-d", staleGateArchiveTag(f.submitted))
			}

			state := f.service.Recover(f.ctx, keepLocal)
			if state.Recovered || state.Safety != "blocked_recover_stamp_failed" || !strings.Contains(state.Error, "restoring the stale gate branch also failed") {
				t.Fatalf("restore failure was not surfaced: %#v", state)
			}
		})
	}
}

func TestRecoverLeavesAnUnprovenStaleGateHeadInPlace(t *testing.T) {
	t.Parallel()

	assertUntouched := func(t *testing.T, f *recoverFixture, gateHead string) {
		t.Helper()
		state := f.service.Recover(f.ctx, false)
		if !state.Recovered || state.State != StateCustodyReturned {
			t.Fatalf("recovery = %#v", state)
		}
		if got := mustRun(t, f.gate, "rev-parse", "refs/heads/"+staleGateBranch); got != gateHead {
			t.Fatalf("gate branch = %s, want the untouched %s", got, gateHead)
		}
		if got := mustRun(t, f.gate, "for-each-ref", "refs/tags/no-mistakes-abandoned/"); got != "" {
			t.Fatalf("recovery archived without deleting: %q", got)
		}
	}

	t.Run("no review authority", func(t *testing.T) {
		t.Parallel()
		f, _ := newRebasedTerminalFixture(t, rebasedTerminalOptions{withoutReviewAuthority: true})
		assertUntouched(t, f, f.submitted)
	})
	t.Run("review authority outside the recovered history", func(t *testing.T) {
		t.Parallel()
		f, _ := newRebasedTerminalFixture(t, rebasedTerminalOptions{})
		outside := commitOutsideRecoveredHistory(t, f)
		if err := f.db.UpdateRunReviewApprovedHeadSHA(f.run.ID, outside); err != nil {
			t.Fatal(err)
		}
		assertUntouched(t, f, f.submitted)
	})
	t.Run("gate branch moved off the submitted head", func(t *testing.T) {
		t.Parallel()
		f, _ := newRebasedTerminalFixture(t, rebasedTerminalOptions{})
		outside := commitOutsideRecoveredHistory(t, f)
		mustRun(t, f.gate, "update-ref", "refs/heads/"+staleGateBranch, outside)
		assertUntouched(t, f, outside)
	})
}
