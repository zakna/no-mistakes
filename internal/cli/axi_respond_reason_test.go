package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// --reason rides any approval, not only a Test approval: a review gate
// approved with a reason forwards that reason to the daemon unchanged.
func TestAxiRespond_ForwardsAReasonWithAReviewApproval(t *testing.T) {
	const reason = "coverage rows deferred to the daily docs batch"
	var gotParams ipc.RespondParams
	var responded atomic.Bool
	fx := newAxiTimeoutFixture(t, axiTimeoutOpts{
		respond: func(_ context.Context, raw json.RawMessage) (interface{}, error) {
			if err := json.Unmarshal(raw, &gotParams); err != nil {
				return nil, err
			}
			responded.Store(true)
			return &ipc.RespondResult{OK: true}, nil
		},
	})
	fx.setGetRun(func(context.Context, int) (*ipc.RunInfo, error) {
		if responded.Load() {
			return fx.completed(), nil
		}
		return fx.awaiting(), nil
	})

	out, err := executeCmd("axi", "respond", "--action", "approve", "--reason", reason, "--wait", "3s")
	if err != nil {
		t.Fatalf("respond: %v\n%s", err, out)
	}
	if !responded.Load() {
		t.Fatalf("the approval never reached the daemon:\n%s", out)
	}
	if gotParams.Step != types.StepReview || gotParams.Action != types.ActionApprove || gotParams.ApprovalReason != reason {
		t.Fatalf("respond params = %+v, want a review approval carrying %q", gotParams, reason)
	}
}

// A reason still explains only an approval: fix and skip refuse it before
// the daemon sees the response.
func TestAxiRespond_RefusesAReasonWithoutAnApproval(t *testing.T) {
	for _, action := range []string{"fix", "skip"} {
		t.Run(action, func(t *testing.T) {
			var responded atomic.Bool
			fx := newAxiTimeoutFixture(t, axiTimeoutOpts{
				respond: func(context.Context, json.RawMessage) (interface{}, error) {
					responded.Store(true)
					return &ipc.RespondResult{OK: true}, nil
				},
			})
			fx.setGetRun(func(context.Context, int) (*ipc.RunInfo, error) {
				return fx.awaiting(), nil
			})

			args := []string{"axi", "respond", "--action", action, "--reason", "why", "--wait", "3s"}
			if action == "fix" {
				args = append(args, "--findings", "R1")
			}
			out, err := executeCmd(args...)
			var ee *exitError
			if !errors.As(err, &ee) || ee.code != 2 {
				t.Fatalf("error = %v, want usage exit 2\n%s", err, out)
			}
			if !strings.Contains(out, "--reason applies only to --action approve") {
				t.Fatalf("usage output missing the flag contract:\n%s", out)
			}
			if responded.Load() {
				t.Fatal("a reason on a non-approval still reached the daemon")
			}
		})
	}
}
