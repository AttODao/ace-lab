package acp

import (
	"fmt"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
)

// DefaultRequirePlanAboveFiles is the canonical file-count threshold above which
// changes require a read-only plan/explore Swarm before mutating Flow work.
const DefaultRequirePlanAboveFiles = 3

// BaseOrchestrationInstructions returns the canonical deterministic
// threshold-driven routing instructions injected into the Layer A frozen prefix
// of top-level (non-worker) sessions.
func BaseOrchestrationInstructions(requirePlanAboveFiles int) string {
	var b strings.Builder
	b.WriteString("## Orchestration Routing\n")
	b.WriteString("- Q&A/discussion: reply directly in chat.\n")
	if requirePlanAboveFiles > 0 {
		fmt.Fprintf(&b, "- Local single-project edits touching fewer than %d files without cross-subsystem or parallel scope: prefer the Warm Direct Loop (ace_read -> ace_edit -> ace_shell/ace_exec) in the main session.\n", requirePlanAboveFiles)
	}
	threshold := "any file change"
	if requirePlanAboveFiles > 0 {
		threshold = fmt.Sprintf("changes touching >= %d files", requirePlanAboveFiles)
	}
	fmt.Fprintf(&b, "- Non-trivial exploration/planning or %s, multi-project, or parallel work (when not inside a flow/swarm worker): run a read-only ace_swarm_start (preset=\"plan\" or preset=\"explore\", lens-only by default) before kind=\"agent\" Flow DAG nodes via ace_flow_create / ace_flow_add_nodes, monitor via ace_flow_wait, and run ace_swarm_start (preset=\"review\" or preset=\"final_review\") before committing/shipping non-trivial diffs.\n", threshold)
	b.WriteString("- Planning and implementation Swarm review rounds follow <swarm-review-policy> independently per task/project/worktree scope (0 = skip, N = up to N rounds, unlimited = repeat until 0 actionable findings remain; always stop early once 0 actionable findings remain within each scope).\n")
	return b.String()
}

// TopLevelOrchestrationPreset reports whether prof uses a top-level
// orchestration tool preset ("standard" or "orchestrator"; an empty preset
// defaults to "standard", matching the MCP tool-surface default).
func TopLevelOrchestrationPreset(prof config.ModelBehaviorProfile) bool {
	switch strings.ToLower(strings.TrimSpace(prof.ToolPreset.Preset)) {
	case "", "standard", "orchestrator":
		return true
	default:
		return false
	}
}

// ComposeTopLevelFrozenPrefix appends BaseOrchestrationInstructions to basePrefix
// exactly once for top-level non-worker sessions whose profile uses a
// standard/orchestrator tool preset.
func ComposeTopLevelFrozenPrefix(basePrefix string, prof config.ModelBehaviorProfile) string {
	if !TopLevelOrchestrationPreset(prof) {
		return basePrefix
	}
	instr := strings.TrimSpace(BaseOrchestrationInstructions(prof.WorkflowPolicy.RequirePlanAboveFiles))
	if instr == "" || strings.Contains(basePrefix, instr) {
		return basePrefix
	}
	base := strings.TrimSpace(basePrefix)
	if base == "" {
		return instr
	}
	return base + "\n\n" + instr
}
