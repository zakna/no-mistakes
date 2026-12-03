package config

import (
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/agentcfg"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestReviewerFallbackParsesInOrderWithPerEntryProfiles(t *testing.T) {
	global, err := LoadGlobalFromBytes([]byte(`agent: claude
review_agents:
  reviewer:
    agent: antigravity
    model: gemini-4-neon-high
    fallback:
      - {agent: claude, model: opus, effort: medium}
      - {agent: antigravity, model: gemini-4-neon-medium}
      - {agent: codex, model: gpt-6.2-sol, effort: medium}
`))
	if err != nil {
		t.Fatal(err)
	}
	entry := global.ReviewAgents[RoleReviewer]
	cfg := Merge(global, &RepoConfig{})
	var got []string
	for _, candidate := range append([]ReviewAgent{entry}, entry.Fallback...) {
		profile := cfg.ForReviewAgent(candidate).AgentProfileFor(candidate.Agent)
		got = append(got, string(candidate.Agent)+" "+profile.String())
	}
	want := "antigravity model=gemini-4-neon-high|claude model=opus,effort=medium|antigravity model=gemini-4-neon-medium|codex model=gpt-6.2-sol,effort=medium"
	if strings.Join(got, "|") != want {
		t.Fatalf("reviewer chain = %q, want %q", strings.Join(got, "|"), want)
	}
}

func TestSingleReviewerStaysValid(t *testing.T) {
	global, err := LoadGlobalFromBytes([]byte("review_agents: {reviewer: {agent: antigravity}}"))
	if err != nil {
		t.Fatal(err)
	}
	if entry := global.ReviewAgents[RoleReviewer]; entry.Agent != types.AgentAntigravity || len(entry.Fallback) != 0 {
		t.Fatalf("single reviewer = %+v", entry)
	}
}

func TestReviewerFallbackRejectsInvalidEntries(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"fixer role":     {"fixer: {agent: claude, fallback: [{agent: codex}]}", "only reviewer roles"},
		"copilot":        {"reviewer: {agent: claude, fallback: [{agent: copilot}]}", "must not use copilot"},
		"auto":           {"reviewer: {agent: claude, fallback: [{agent: auto}]}", "explicit harness"},
		"nested":         {"reviewer: {agent: claude, fallback: [{agent: codex, fallback: [{agent: pi}]}]}", "accepts only agent, model and effort"},
		"after_round":    {"reviewer: {agent: claude, fallback: [{agent: codex, after_round: 1}]}", "accepts only agent, model and effort"},
		"agy effort":     {"reviewer: {agent: claude, fallback: [{agent: antigravity, effort: medium}]}", "cannot express effort"},
		"list as a role": {"reviewer: [{agent: claude}]", "cannot unmarshal"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LoadGlobalFromBytes([]byte("review_agents:\n  " + tc.yaml + "\n"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestPiProfileRefusesNonPiReviewerFallback(t *testing.T) {
	err := validatePiProfileAgents(types.AgentPi, nil, map[string]ReviewAgent{RoleReviewer: {
		Agent: types.AgentPi, Fallback: []ReviewAgent{{Agent: types.AgentCodex, Effort: agentcfg.EffortLow}},
	}})
	if err == nil {
		t.Fatal("Pi run profile silently dropped a non-Pi fallback")
	}
}
