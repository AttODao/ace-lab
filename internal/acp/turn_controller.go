package acp

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

// defaultTurnExemptTools are the swarm board tools that stay allowed and are never
// charged against the per-turn step budget, so a swarm member can always publish its
// verified findings and conclude.
var defaultTurnExemptTools = []string{"ace_swarm_post", "ace_swarm_board"}

// wrapUpAllowedTools are the only tools permitted once the soft-deadline wrap-up window
// has opened: publishing verified findings, nothing else.
var wrapUpAllowedTools = []string{"ace_swarm_post"}

const (
	// stepWarnNumerator and stepWarnDenominator define the one-shot step-budget advisory
	// threshold at 4/5 (80%) of the per-turn budget.
	stepWarnNumerator   = 4
	stepWarnDenominator = 5
	// deadlineWarnFactor is the multiple of the wrap-up margin at which the one-shot
	// soft-deadline pre-warning fires. It keeps the invariant that the warning always
	// precedes the wrap-up gate, mirroring the L5 swarm package's swarmDeadlineMargins
	// without importing it (internal/acp is L4).
	deadlineWarnFactor = 2
)

// TurnUsageTotals is the monotonic per-turn token and cost accounting owned by a
// TurnController.
type TurnUsageTotals struct {
	InputTokens      int64
	OutputTokens     int64
	CachedReadTokens int64
	TotalTokens      int64
	CostUSD          float64
}

// TurnBudget describes the per-turn envelope enforced by a TurnController. Both the
// hook-driven acp_stdio driver (via WorkerManager.PreToolUsePolicyLookup) and the
// in-process openai_http tool loop build one per turn so the step budget, the
// soft-deadline wrap-up gate, the wrap-up tool allowlist, and usage accounting share a
// single implementation instead of duplicated per-driver state flags.
type TurnBudget struct {
	// MaxToolSteps is the per-turn tool step budget. Zero means unbounded unless
	// StepCap or ReadOnlyStepCap supply a driver default.
	MaxToolSteps int
	// StepCap and ReadOnlyStepCap are driver defaults applied by EffectiveMaxSteps when
	// MaxToolSteps is zero. Zero disables the default for that mode.
	StepCap         int
	ReadOnlyStepCap int
	// Deadline is the absolute soft deadline of the turn; zero means unbounded.
	Deadline time.Time
	// WrapUpMargin is the soft-deadline wrap-up window; zero disables the wrap-up gate.
	WrapUpMargin time.Duration
	// IsSwarmWorker reports whether the turn belongs to a swarm worker, the only role
	// the hook-driven step budget and wrap-up gate apply to.
	IsSwarmWorker bool
	// StrictReadOnly is the effective read-only mode of the turn.
	StrictReadOnly bool
	// ExemptTools overrides the default exempt tool set (ace_swarm_post,
	// ace_swarm_board) when non-empty.
	ExemptTools []string
	// Now returns the current time; nil falls back to time.Now.
	Now func() time.Time
}

// TurnController owns the per-turn step budget, soft-deadline wrap-up gate, and
// monotonic usage accounting for one turn of one session. It is safe for concurrent use
// by the PreToolUse IPC hooks and the in-process tool loop.
type TurnController struct {
	mu sync.Mutex

	budget TurnBudget

	steps             int
	stepWarned        bool
	finalStepNotified bool
	deadlineWarned    bool
	wrapUpActive      bool
	notices           []string

	usage TurnUsageTotals
}

// NewTurnController builds a controller for one turn. The budget is immutable for the
// lifetime of the controller.
func NewTurnController(budget TurnBudget) *TurnController {
	return &TurnController{budget: budget}
}

// BudgetActive reports whether this controller must gate tool calls at all: only swarm
// workers with a positive step budget or an armed soft-deadline wrap-up window do.
func (c *TurnController) BudgetActive() bool {
	if c == nil || !c.budget.IsSwarmWorker {
		return false
	}
	return c.EffectiveMaxSteps(c.budget.StrictReadOnly) > 0 || c.softDeadlineArmed()
}

// EffectiveMaxSteps resolves the per-turn tool step budget. An explicit budget always
// wins over the driver default for the requested mode, and zero means unbounded.
func (c *TurnController) EffectiveMaxSteps(strictReadOnly bool) int {
	if c == nil {
		return 0
	}
	if c.budget.MaxToolSteps > 0 {
		return c.budget.MaxToolSteps
	}
	if strictReadOnly {
		return c.budget.ReadOnlyStepCap
	}
	return c.budget.StepCap
}

// CheckToolStep accounts one tool step for toolName and reports whether the call may
// proceed. Exempt tools (ace_swarm_post / ace_swarm_board, bare or namespaced) are
// always allowed and are never charged. Once the soft-deadline wrap-up window is open,
// or the step budget is spent, the call is denied fail-closed with an actionable reason.
func (c *TurnController) CheckToolStep(toolName string) (bool, string) {
	if c == nil {
		return true, ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if matchesToolName(toolName, c.exemptTools()) {
		return true, ""
	}
	if triggered, remSec := c.checkSoftDeadlineLocked(c.nowLocked()); triggered {
		return false, fmt.Sprintf("time budget wrap-up (%ds remaining); post verified findings via ace_swarm_post and conclude now.", remSec)
	}
	maxSteps := c.EffectiveMaxSteps(c.budget.StrictReadOnly)
	if maxSteps > 0 && c.steps >= maxSteps {
		return false, fmt.Sprintf("max_tool_steps (%d) reached; post verified findings via ace_swarm_post and conclude now.", maxSteps)
	}
	c.steps++
	c.noteStepLocked(maxSteps)
	return true, ""
}

// CountToolStep records one completed tool step and returns the number of steps the turn
// has consumed. Drivers that execute tool calls before enforcing the budget (the
// in-process HTTP loop) use it together with EffectiveMaxSteps; it applies the same
// counting and one-shot advisories as CheckToolStep.
func (c *TurnController) CountToolStep() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.steps++
	c.noteStepLocked(c.EffectiveMaxSteps(c.budget.StrictReadOnly))
	return c.steps
}

// ToolSteps returns the number of tool steps charged to the turn so far.
func (c *TurnController) ToolSteps() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.steps
}

// ResetSteps clears the step counter and its one-shot advisories so a retried turn
// attempt starts from a clean budget while the turn's usage totals are preserved.
func (c *TurnController) ResetSteps() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.steps = 0
	c.stepWarned = false
	c.finalStepNotified = false
}

// CheckSoftDeadline reports whether the turn must enter its wrap-up phase at now and how
// many seconds of budget remain (clamped at zero). While the remaining budget is still
// above the wrap-up margin but inside the pre-warning window
// (deadlineWarnFactor x the wrap-up margin), a one-shot pre-warning notice is queued for
// TakeNotices instead.
func (c *TurnController) CheckSoftDeadline(now time.Time) (triggered bool, remainingSec int) {
	if c == nil {
		return false, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.checkSoftDeadlineLocked(now)
}

// InWrapUp reports whether the soft-deadline wrap-up window has opened for this turn.
func (c *TurnController) InWrapUp() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wrapUpActive
}

// IsWrapUpAllowedTool reports whether toolName may still run once the turn is in its
// wrap-up phase: only ace_swarm_post (bare or namespaced) may publish verified findings.
func (c *TurnController) IsWrapUpAllowedTool(toolName string) bool {
	return matchesToolName(toolName, wrapUpAllowedTools)
}

// TakeNotices drains the one-shot advisory notices queued since the last call: the 80%
// step-budget warning, the final-step warning, and the soft-deadline pre-warning.
func (c *TurnController) TakeNotices() []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.notices) == 0 {
		return nil
	}
	out := c.notices
	c.notices = nil
	return out
}

// RecordUsage folds one usage report into the turn totals and returns the reconciled
// totals. Reports are additive per streaming step, and the accumulated totals are
// monotonic high-water marks: zero, negative, duplicated, or out-of-order reports can
// never move the turn's recorded token or cost accounting backwards.
func (c *TurnController) RecordUsage(inTok, outTok, cachedTok int, costUSD float64) TurnUsageTotals {
	if c == nil {
		return TurnUsageTotals{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.usage.InputTokens = advanceCounter(c.usage.InputTokens, inTok)
	c.usage.OutputTokens = advanceCounter(c.usage.OutputTokens, outTok)
	c.usage.CachedReadTokens = advanceCounter(c.usage.CachedReadTokens, cachedTok)
	c.usage.TotalTokens = c.usage.InputTokens + c.usage.OutputTokens
	if costUSD > 0 {
		c.usage.CostUSD += costUSD
	}
	return c.usage
}

// Usage returns a snapshot of the reconciled per-turn usage totals.
func (c *TurnController) Usage() TurnUsageTotals {
	if c == nil {
		return TurnUsageTotals{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usage
}

// checkSoftDeadlineLocked implements the shared soft-deadline state machine. Callers
// must hold c.mu.
func (c *TurnController) checkSoftDeadlineLocked(now time.Time) (bool, int) {
	if !c.softDeadlineArmed() {
		return false, 0
	}
	rem := c.budget.Deadline.Sub(now)
	remSec := ceilSeconds(rem)
	if rem <= c.budget.WrapUpMargin {
		c.wrapUpActive = true
		return true, remSec
	}
	if !c.deadlineWarned && rem <= time.Duration(deadlineWarnFactor)*c.budget.WrapUpMargin {
		c.deadlineWarned = true
		c.notices = append(c.notices, fmt.Sprintf(
			"Time budget notice: ~%ds remaining before deadline. Stop broad exploration, post verified findings via ace_swarm_post, and prepare your concise final summary.",
			remSec))
	}
	return false, 0
}

// noteStepLocked queues the one-shot step-budget advisories for the current step count.
// Callers must hold c.mu.
func (c *TurnController) noteStepLocked(maxSteps int) {
	if maxSteps <= 0 {
		return
	}
	if !c.stepWarned && c.steps*stepWarnDenominator >= maxSteps*stepWarnNumerator {
		c.stepWarned = true
		c.notices = append(c.notices, fmt.Sprintf(
			"Tool step budget notice: %d of %d tool steps used. Stop broad exploration and start converging on your final answer.",
			c.steps, maxSteps))
	}
	if !c.finalStepNotified && c.steps == maxSteps-1 {
		c.finalStepNotified = true
		c.notices = append(c.notices, "Tool step budget notice: you have 1 final step remaining. Synthesize your final answer.")
	}
}

func (c *TurnController) softDeadlineArmed() bool {
	return !c.budget.Deadline.IsZero() && c.budget.WrapUpMargin > 0
}

func (c *TurnController) exemptTools() []string {
	if len(c.budget.ExemptTools) > 0 {
		return c.budget.ExemptTools
	}
	return defaultTurnExemptTools
}

func (c *TurnController) nowLocked() time.Time {
	if c.budget.Now != nil {
		return c.budget.Now()
	}
	return time.Now()
}

// advanceCounter adds delta to cur while guaranteeing monotonicity: a zero or negative
// delta leaves the high-water mark untouched.
func advanceCounter(cur int64, delta int) int64 {
	if delta <= 0 {
		return cur
	}
	return cur + int64(delta)
}

// matchesToolName reports whether toolName names one of names, either bare or namespaced
// by an MCP server prefix (for example ace_swarm_post or mcp__swarm__ace_swarm_post).
func matchesToolName(toolName string, names []string) bool {
	low := strings.ToLower(strings.TrimSpace(toolName))
	if low == "" {
		return false
	}
	for _, n := range names {
		if low == n || strings.HasSuffix(low, "__"+n) {
			return true
		}
	}
	return false
}

// ceilSeconds rounds d up to whole seconds, clamping negative values to zero.
func ceilSeconds(d time.Duration) int {
	sec := int(math.Ceil(d.Seconds()))
	if sec < 0 {
		return 0
	}
	return sec
}
