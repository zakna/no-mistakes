package steps

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/scm"
)

// ciConflictBaseBranch is the branch a CI conflict is measured against: the
// live PR's base when the forge reported one, else the run's effective base.
// The monitor's merge-tree check and the repair use the same branch, so the
// verdict they act on and the base they integrate never disagree.
func ciConflictBaseBranch(sctx *pipeline.StepContext, pr *scm.PR) string {
	if pr != nil && strings.TrimSpace(pr.BaseBranch) != "" {
		return strings.TrimSpace(pr.BaseBranch)
	}
	return effectivePRBaseBranch(sctx)
}

// forgeConflictReproduced reports whether git merge-tree reproduces a merge
// conflict the forge reported for the run's head against the current base
// tip. A forge's mergeability verdict can be stale or wrong (a branch that
// already merged its base was reported CONFLICTING while merge-tree merged it
// cleanly), and a conflict repair rewrites the branch, so the repair only runs
// on a conflict git itself can see.
//
// It fails toward the forge: when the base tip cannot be fetched or merge-tree
// cannot run, the forge's verdict stands and the conflict is repaired as
// before. Only a clean merge-tree (exit 0) overrules it. The second return is
// the base tip merge-tree compared against, for the log.
func forgeConflictReproduced(sctx *pipeline.StepContext, pr *scm.PR) (bool, string) {
	ctx := sctx.Ctx
	head := strings.TrimSpace(sctx.Run.HeadSHA)
	if head == "" {
		return true, ""
	}
	tip, ok := resolveRunDefaultBranchTip(ctx, sctx, sctx.Run.BaseSHA, ciConflictBaseBranch(sctx, pr))
	if !ok {
		return true, ""
	}
	_, err := git.Run(ctx, sctx.WorkDir, "merge-tree", "--write-tree", head, tip)
	if err == nil {
		return false, tip
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		sctx.Log(fmt.Sprintf("warning: could not verify the merge conflict with git merge-tree: %v", err))
	}
	return true, tip
}

// branchHasMergeCommits reports whether the run's head carries a merge commit
// the base tip does not have. Such a branch integrates its base by merging,
// and a rebase would linearize it and drop those merge commits, so a conflict
// repair must merge the base instead. An unreadable history reports false and
// keeps the rebase repair.
func branchHasMergeCommits(sctx *pipeline.StepContext, baseTip, head string) bool {
	if strings.TrimSpace(baseTip) == "" || strings.TrimSpace(head) == "" {
		return false
	}
	out, err := git.Run(sctx.Ctx, sctx.WorkDir, "rev-list", "--merges", "--count", baseTip+".."+head)
	if err != nil {
		return false
	}
	count, err := strconv.Atoi(strings.TrimSpace(out))
	return err == nil && count > 0
}
