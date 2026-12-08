package steps

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/branchsync"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/scm"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// mergeBranchRepo builds the shape behind the reported incident: a feature
// branch that already integrated its base with a real merge commit, pushed to
// a bare upstream, after which the base advanced again. conflicting decides
// whether that last base commit edits the same line the feature does.
func mergeBranchRepo(t *testing.T, conflicting bool) (dir, upstream, baseSHA, headSHA, baseTip string) {
	t.Helper()
	upstream = t.TempDir()
	gitCmd(t, upstream, "init", "--bare")
	gitCmd(t, upstream, "config", "gc.auto", "0")

	dir = t.TempDir()
	gitCmd(t, dir, "init")
	gitCmd(t, dir, "config", "user.name", "test")
	gitCmd(t, dir, "config", "user.email", "test@test.com")
	gitCmd(t, dir, "checkout", "-b", "main")
	writeTestFile(t, dir, "shared.txt", "base\n")
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "initial")
	baseSHA = gitCmd(t, dir, "rev-parse", "HEAD")
	gitCmd(t, dir, "remote", "add", "origin", upstream)
	gitCmd(t, dir, "push", "origin", "main")

	gitCmd(t, dir, "checkout", "-b", "feature")
	writeTestFile(t, dir, "shared.txt", "feature\n")
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "feature")

	gitCmd(t, dir, "checkout", "main")
	writeTestFile(t, dir, "other.txt", "first base advance\n")
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "first base advance")
	gitCmd(t, dir, "push", "origin", "main")

	gitCmd(t, dir, "checkout", "feature")
	gitCmd(t, dir, "merge", "--no-ff", "--no-edit", "main")
	headSHA = gitCmd(t, dir, "rev-parse", "HEAD")
	gitCmd(t, dir, "push", "origin", "feature")

	gitCmd(t, dir, "checkout", "main")
	if conflicting {
		writeTestFile(t, dir, "shared.txt", "base rewrote this line\n")
	} else {
		writeTestFile(t, dir, "later.txt", "second base advance\n")
	}
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "second base advance")
	baseTip = gitCmd(t, dir, "rev-parse", "HEAD")
	gitCmd(t, dir, "push", "origin", "main")
	gitCmd(t, dir, "checkout", "--detach", headSHA)
	return dir, upstream, baseSHA, headSHA, baseTip
}

func writeTestFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestCIStep_ForgeConflictIsVerifiedWithMergeTree pins the first half of the
// fix: a forge "merge conflict" verdict only reaches the fixer when git
// merge-tree reproduces it against the current base tip. In the incident the
// forge reported CONFLICTING for a head that merge-tree merged cleanly, and
// the repair that followed rewrote the branch for nothing.
func TestCIStep_ForgeConflictIsVerifiedWithMergeTree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		conflicting  bool
		wantConflict bool
	}{
		{name: "clean_merge_tree_repolls_instead_of_repairing", conflicting: false, wantConflict: false},
		{name: "reproduced_conflict_still_reaches_the_gate", conflicting: true, wantConflict: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, upstream, baseSHA, headSHA, _ := mergeBranchRepo(t, tc.conflicting)
			agentCalled := false
			ag := &mockAgent{name: "test", runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
				agentCalled = true
				return &agent.Result{}, nil
			}}
			prURL := "https://github.com/test/repo/pull/42"
			sctx := newTestContext(t, ag, dir, baseSHA, headSHA, config.Commands{})
			sctx.Env = fakeCIGHMergeable(t, "OPEN", `[{"name":"build","state":"SUCCESS","bucket":"pass"}]`, "CONFLICTING")
			sctx.Run.PRURL = &prURL
			sctx.Run.Branch = "refs/heads/feature"
			sctx.Repo.UpstreamURL = upstream
			sctx.Repo.DefaultBranch = "main"
			sctx.Config.CITimeout = 30 * time.Second
			sctx.Config.AutoFix = config.AutoFix{CI: 0}
			var logs []string
			sctx.Log = func(s string) { logs = append(logs, s) }

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sctx.Ctx = ctx
			polls := 0
			step := &CIStep{waitForNextPoll: func(ctx context.Context, d time.Duration) error {
				polls++
				if polls >= 3 {
					cancel()
				}
				return ctx.Err()
			}}
			outcome, _ := driveCI(t, step, sctx)

			if agentCalled {
				t.Fatal("the fixer ran; a conflict verdict alone must never start a repair here")
			}
			gotConflict := false
			if outcome != nil && outcome.Findings != "" {
				var findings Findings
				if err := json.Unmarshal([]byte(outcome.Findings), &findings); err != nil {
					t.Fatalf("unmarshal findings: %v", err)
				}
				for _, f := range findings.Items {
					if f.Category == types.FindingCategoryCIMergeConflict {
						gotConflict = true
					}
				}
			}
			if gotConflict != tc.wantConflict {
				t.Fatalf("merge conflict finding = %v, want %v\nlog:\n%s", gotConflict, tc.wantConflict, strings.Join(logs, "\n"))
			}
			if !tc.wantConflict && !strings.Contains(strings.Join(logs, "\n"), "merge-tree") {
				t.Fatalf("expected the log to say merge-tree did not reproduce the conflict, got:\n%s", strings.Join(logs, "\n"))
			}
		})
	}
}

// TestCIStep_ConflictRepairOnMergeBranchMerges pins the second half: a branch
// that already carries merge commits is repaired by merging the base into it,
// never by a rebase. A rebase drops the merge commit, so the repaired head no
// longer descends from the reviewed head and the repair must revalidate from
// Review; a merge keeps the reviewed head as a parent and publishes directly.
func TestCIStep_ConflictRepairOnMergeBranchStillFixesOtherSelectedFindings(t *testing.T) {
	dir, upstream, baseSHA, headSHA, baseTip := mergeBranchRepo(t, true)

	var prompts []string
	ag := &mockAgent{name: "test", runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
		prompts = append(prompts, opts.Prompt)
		if len(prompts) == 1 {
			if _, err := os.Stat(filepath.Join(opts.CWD, ".git", "MERGE_HEAD")); err != nil {
				return nil, err
			}
			writeTestFile(t, opts.CWD, "shared.txt", "base rewrote this line\nfeature\n")
			gitCmd(t, opts.CWD, "add", "shared.txt")
			gitCmd(t, opts.CWD, "commit", "--no-edit")
			return &agent.Result{Output: []byte(`{"summary":"merged the base"}`)}, nil
		}
		writeTestFile(t, opts.CWD, "other.txt", "selected finding fixed\n")
		return &agent.Result{Output: []byte(`{"summary":"fixed the selected finding"}`)}, nil
	}}

	prURL := "https://github.com/test/repo/pull/42"
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = append(fakeCIGHMergeable(t, "OPEN", `[{"name":"build","state":"SUCCESS","bucket":"pass"}]`, "CONFLICTING"),
		"FAKE_CLI_PR_HEAD_SHA="+headSHA,
		`FAKE_CLI_PR_LIST_JSON=[{"number":42,"url":"https://github.com/test/repo/pull/42","baseRefName":"main"}]`,
	)
	sctx.Run.PRURL = &prURL
	sctx.Run.Branch = "refs/heads/feature"
	sctx.Repo.UpstreamURL = "https://github.com/test/repo"
	sctx.Repo.DefaultBranch = "main"
	sctx.Config.CITimeout = 30 * time.Second
	sctx.Config.AutoFix = config.AutoFix{CI: 1}
	if err := sctx.DB.UpdateRunReviewApprovedHeadSHA(sctx.Run.ID, headSHA); err != nil {
		t.Fatal(err)
	}
	sctx.Run.ReviewApprovedHeadSHA = &headSHA
	if err := sctx.DB.UpdateRunPushBinding(sctx.Run.ID, db.PushBinding{
		HeadSHA: headSHA, TargetKind: "upstream",
		TargetFingerprint: branchsync.TargetFingerprint(upstream), Ref: "refs/heads/feature",
	}); err != nil {
		t.Fatal(err)
	}

	targets := ciTargetsFor(nil, true)
	targets.Findings.Items = append(targets.Findings.Items, Finding{
		ID: "user-1", Severity: types.FindingSeverityError, Action: types.ActionAutoFix,
		File: "other.txt", Description: "RETRO-SELECTED-FINDING rewrite other.txt",
	})
	host, skip := buildHost(sctx, scm.ProviderGitHub)
	if host == nil {
		t.Fatal(skip)
	}
	pr := &scm.PR{Number: "42", URL: prURL, BaseBranch: "main"}
	repair, err := (&CIStep{}).autoFixCI(sctx, host, pr, targets)
	if err != nil {
		t.Fatalf("conflict repair: %v", err)
	}
	if len(prompts) != 2 {
		t.Fatalf("agent turns = %d, want conflict resolution plus selected-finding repair", len(prompts))
	}
	if !strings.Contains(prompts[1], "RETRO-SELECTED-FINDING") {
		t.Fatalf("follow-up fix prompt omitted the selected finding: %s", prompts[1])
	}
	if strings.Contains(prompts[1], "Do not modify any files that don't have conflicts") {
		t.Fatalf("follow-up fix prompt retained the conflict-only restriction: %s", prompts[1])
	}
	if got := gitCmd(t, dir, "show", "HEAD:other.txt"); got != "selected finding fixed" {
		t.Fatalf("selected file content = %q, want the selected finding fixed", got)
	}
	if !repair.HeadAdvanced || repair.Revalidate {
		t.Fatalf("repair = %+v, want the merge repair plus selected finding fix to preserve review continuity", repair)
	}
	if _, err := gitCmdErr(dir, "merge-base", "--is-ancestor", headSHA, gitCmd(t, dir, "rev-parse", "HEAD")); err != nil {
		t.Fatalf("repair rewrote the reviewed head: %v", err)
	}
	if _, err := gitCmdErr(dir, "merge-base", "--is-ancestor", baseTip, gitCmd(t, dir, "rev-parse", "HEAD")); err != nil {
		t.Fatalf("repair did not retain the base tip: %v", err)
	}
}

func TestCIStep_ConflictRepairOnMergeBranchMerges(t *testing.T) {
	dir, upstream, baseSHA, headSHA, baseTip := mergeBranchRepo(t, true)

	// The mock fixer follows whatever the worktree hands it: with a merge in
	// progress it resolves additively and concludes the merge; otherwise it
	// does what the rebase prompt asks.
	ag := &mockAgent{name: "test", runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
		resolved := "base rewrote this line\nfeature\n"
		if _, err := os.Stat(filepath.Join(opts.CWD, ".git", "MERGE_HEAD")); err == nil {
			writeTestFile(t, opts.CWD, "shared.txt", resolved)
			gitCmd(t, opts.CWD, "add", "shared.txt")
			gitCmd(t, opts.CWD, "commit", "--no-edit")
			return &agent.Result{Output: []byte(`{"summary":"merged the base"}`)}, nil
		}
		gitCmd(t, opts.CWD, "fetch", "origin", "main")
		if _, err := gitCmdErr(opts.CWD, "rebase", "origin/main"); err == nil {
			return &agent.Result{Output: []byte(`{"summary":"rebased"}`)}, nil
		}
		writeTestFile(t, opts.CWD, "shared.txt", resolved)
		gitCmd(t, opts.CWD, "add", "shared.txt")
		gitCmd(t, opts.CWD, "-c", "core.editor=true", "rebase", "--continue")
		return &agent.Result{Output: []byte(`{"summary":"rebased onto the base"}`)}, nil
	}}

	prURL := "https://github.com/test/repo/pull/42"
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = append(fakeCIGHMergeable(t, "OPEN", `[{"name":"build","state":"SUCCESS","bucket":"pass"}]`, "CONFLICTING"),
		"FAKE_CLI_PR_HEAD_SHA="+headSHA,
		`FAKE_CLI_PR_LIST_JSON=[{"number":42,"url":"https://github.com/test/repo/pull/42","baseRefName":"main"}]`,
	)
	sctx.Run.PRURL = &prURL
	sctx.Run.Branch = "refs/heads/feature"
	sctx.Repo.UpstreamURL = "https://github.com/test/repo"
	sctx.Repo.DefaultBranch = "main"
	sctx.Config.CITimeout = 30 * time.Second
	sctx.Config.AutoFix = config.AutoFix{CI: 1}
	if err := sctx.DB.UpdateRunReviewApprovedHeadSHA(sctx.Run.ID, headSHA); err != nil {
		t.Fatal(err)
	}
	sctx.Run.ReviewApprovedHeadSHA = &headSHA
	if err := sctx.DB.UpdateRunPushBinding(sctx.Run.ID, db.PushBinding{
		HeadSHA: headSHA, TargetKind: "upstream",
		TargetFingerprint: branchsync.TargetFingerprint(upstream), Ref: "refs/heads/feature",
	}); err != nil {
		t.Fatal(err)
	}
	var logs []string
	sctx.Log = func(s string) { logs = append(logs, s) }

	host, skip := buildHost(sctx, scm.ProviderGitHub)
	if host == nil {
		t.Fatal(skip)
	}
	pr := &scm.PR{Number: "42", URL: prURL, BaseBranch: "main"}
	repair, err := (&CIStep{}).autoFixCI(sctx, host, pr, ciTargetsFor(nil, true))
	if err != nil {
		t.Fatalf("conflict repair: %v\nlog:\n%s", err, strings.Join(logs, "\n"))
	}
	newHead := gitCmd(t, dir, "rev-parse", "HEAD")
	if _, err := gitCmdErr(dir, "merge-base", "--is-ancestor", headSHA, newHead); err != nil {
		t.Fatalf("the repair rewrote the reviewed merge branch: %s does not descend from %s\nlog:\n%s", newHead, headSHA, strings.Join(logs, "\n"))
	}
	if _, err := gitCmdErr(dir, "merge-base", "--is-ancestor", baseTip, newHead); err != nil {
		t.Fatalf("the repair did not integrate the base tip %s into %s", baseTip, newHead)
	}
	if !repair.HeadAdvanced || repair.Revalidate {
		t.Fatalf("repair = %+v, want a published repair that keeps the review\nlog:\n%s", repair, strings.Join(logs, "\n"))
	}
	if got := gitCmd(t, upstream, "rev-parse", "refs/heads/feature"); got != newHead {
		t.Fatalf("remote feature = %s, want the merge repair %s", got, newHead)
	}
}

// gitCmdErr runs git like gitCmd but returns the failure instead of failing
// the test, for commands whose exit status is the assertion.
func gitCmdErr(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@test.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@test.com",
	)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
