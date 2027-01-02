// Package flow implements the native multi-wave FlowEngine DAG scheduler with Kahn cycle
// rejection, agent vs exec zero-ACP separation, 2-zone completed_order tracking,
// resolution_state transitions, exact 24h auto-dismissal via injectable Clock, and
// outbox_notifications / NotificationSink resolution sync.
package flow

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
)

const (
	// AutoDismissAfterSec is the exact 24-hour threshold (86400s) for auto-dismissing unresolved nodes.
	AutoDismissAfterSec int64 = 86400
	// FlowNodeRetentionSec is the exact 7-day TTL (604800s) for auto-deleting inactive flow nodes.
	FlowNodeRetentionSec int64 = 7 * 86400
	// DefaultSelectMinQuotaRatio is the minimum remaining quota ratio required before invoking a multi-candidate selector.
	DefaultSelectMinQuotaRatio = 0.30
)

// Flow node kinds and resolution states.
const (
	NodeKindAgent  = "agent"
	NodeKindExec   = "exec"
	NodeKindSelect = "select"

	ResolutionUnresolved    = "unresolved"
	ResolutionSuperseded    = "superseded"
	ResolutionAcked         = "acked"
	ResolutionAutoDismissed = "auto_dismissed"
)

// Sentinel errors returned by FlowEngine.
var (
	ErrFlowCycleDetected         = errors.New("flow: cycle detected in DAG")
	ErrFlowRunNotFound           = errors.New("flow: run not found")
	ErrFlowNodeNotFound          = errors.New("flow: node not found")
	ErrInvalidNodeSpec           = errors.New("flow: invalid node specification")
	ErrNodeNotSteerable          = errors.New("flow: node is not a running agent node")
	ErrFlowRunAlreadyRunning     = errors.New("flow: run already executing")
	ErrInvalidNodeState          = errors.New("flow: invalid node state transition")
	ErrNoPassingCandidates       = errors.New("flow: no passing candidates for selection")
	ErrSelectQuotaBelowThreshold = errors.New("flow: remaining quota below select threshold")
	ErrSelectorNotConfigured     = errors.New("flow: selector not configured")
)

// NodeSpec declares one node in a Flow DAG submission.
type NodeSpec struct {
	ID               string
	Kind             string // "agent" | "exec" | "select" | custom registered NodeExecutor kind
	ProjectID        string
	RepoPath         string
	LockClass        string // "light" | "heavy" | "device:<name>"
	Backend          string // "default" | "local" | "offload"
	Title            string
	PromptSpec       string
	Argv             []string          // optional direct argv for exec nodes (no shell interpolation)
	Env              map[string]string // optional extra environment variables for exec nodes
	ResourceLock     string
	DependsOn        []string
	EngineID         string
	ModelID          string
	Effort           string
	FallbackEngineID string
	FallbackModelID  string
	FallbackEffort   string
}

// EdgeSpec declares a directed dependency edge From -> To.
type EdgeSpec struct {
	From string
	To   string
}

// RunSpec declares a Flow DAG run.
type RunSpec struct {
	ID                string
	PrimaryProjectID  *string
	LinkedProjectIDs  []string
	OriginSessionID   *string
	Title             string
	MaxPeerRoundTrips int
	Nodes             []NodeSpec
	Edges             []EdgeSpec
}

// NodeView describes a persisted flow_nodes row.
type NodeView struct {
	ID                      string
	RunID                   string
	WaveIndex               int
	Kind                    string
	ProjectID               *string
	RepoPath                string
	WorktreePath            string
	LockClass               string
	Backend                 string
	ResourceLock            string
	Title                   string
	PromptSpec              string
	Argv                    []string
	Env                     map[string]string
	EngineID                string
	ModelID                 string
	Effort                  string
	FallbackEngineID        string
	FallbackModelID         string
	FallbackEffort          string
	WorkerSessionID         *string
	Status                  string
	ResolutionState         string
	ConsecutiveGateFailures int
	CompletedOrder          *int64
	ErrorSummary            string
	UpdatedAt               int64
	StartedAt               int64
	FinishedAt              int64
	ExitCode                *int
	OutputExcerpt           string
	GitBranch               string
	ReviewVerdictJSON       string
}

// RunView describes a persisted flow_runs row plus its nodes and edges.
type RunView struct {
	ID                string
	PrimaryProjectID  *string
	OriginSessionID   *string `json:"origin_session_id,omitempty"`
	Title             string
	MaxPeerRoundTrips int `json:"max_peer_round_trips,omitempty"`
	CurrentWave       int
	TotalWaves        int
	Status            string
	CreatedAt         int64
	FinishedAt        *int64
	Nodes             []NodeView
	Edges             []EdgeSpec
}

func validateSafeToken(field, val string) error {
	if val == "" || strings.TrimSpace(val) != val {
		return fmt.Errorf("%w: invalid %s %q", ErrInvalidNodeSpec, field, val)
	}
	if val == "." || val == ".." || strings.Contains(val, "..") || strings.ContainsAny(val, `/\`) {
		return fmt.Errorf("%w: unsafe path token in %s %q", ErrInvalidNodeSpec, field, val)
	}
	for i := 0; i < len(val); i++ {
		if val[i] < 0x20 || val[i] == 0x7f {
			return fmt.Errorf("%w: control byte in %s %q", ErrInvalidNodeSpec, field, val)
		}
	}
	return nil
}

// ComputeTopologicalWaves validates the graph using Kahn's algorithm for the built-in
// "agent", "exec", and "select" node kinds, rejecting cycles with ErrFlowCycleDetected and
// assigning 1-based wave_index.
func ComputeTopologicalWaves(nodes []NodeSpec, extraEdges []EdgeSpec) (waves map[string]int, totalWaves int, order []string, normalizedEdges []EdgeSpec, err error) {
	return ComputeTopologicalWavesWithKinds(nodes, extraEdges, map[string]bool{
		NodeKindAgent:  true,
		NodeKindExec:   true,
		NodeKindSelect: true,
	})
}

// ComputeTopologicalWavesWithKinds validates the graph using Kahn's algorithm against the
// provided allowedKinds set, rejecting cycles (self-loops, 2-node, multi-node) with
// ErrFlowCycleDetected and assigning 1-based wave_index.
func ComputeTopologicalWavesWithKinds(
	nodes []NodeSpec,
	extraEdges []EdgeSpec,
	allowedKinds map[string]bool,
) (waves map[string]int, totalWaves int, order []string, normalizedEdges []EdgeSpec, err error) {
	if len(nodes) == 0 {
		return nil, 0, nil, nil, fmt.Errorf("%w: flow run must define at least one node", ErrInvalidNodeSpec)
	}
	nodeSet := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if verr := validateSafeToken("node id", n.ID); verr != nil {
			return nil, 0, nil, nil, verr
		}
		if n.ProjectID != "" {
			if verr := validateSafeToken("project id", n.ProjectID); verr != nil {
				return nil, 0, nil, nil, verr
			}
		}
		if nodeSet[n.ID] {
			return nil, 0, nil, nil, fmt.Errorf("%w: duplicate node id %q", ErrInvalidNodeSpec, n.ID)
		}
		if n.Kind != "" && !allowedKinds[n.Kind] {
			return nil, 0, nil, nil, fmt.Errorf("%w: invalid node kind %q", ErrInvalidNodeSpec, n.Kind)
		}
		if n.Effort != "" && !config.IsValidEffortLevel(n.Effort) {
			return nil, 0, nil, nil, fmt.Errorf("%w: invalid effort %q on node %q", ErrInvalidNodeSpec, n.Effort, n.ID)
		}
		if n.FallbackEffort != "" && !config.IsValidEffortLevel(n.FallbackEffort) {
			return nil, 0, nil, nil, fmt.Errorf("%w: invalid fallback_effort %q on node %q", ErrInvalidNodeSpec, n.FallbackEffort, n.ID)
		}
		nodeSet[n.ID] = true
	}

	edgeSeen := make(map[EdgeSpec]bool)
	adj := make(map[string][]string, len(nodes))
	inDeg := make(map[string]int, len(nodes))
	for _, n := range nodes {
		inDeg[n.ID] = 0
	}
	addEdge := func(from, to string) error {
		if !nodeSet[from] || !nodeSet[to] {
			return fmt.Errorf("%w: edge %s -> %s references unknown node", ErrInvalidNodeSpec, from, to)
		}
		if from == to {
			return fmt.Errorf("%w: self-loop on node %q", ErrFlowCycleDetected, from)
		}
		e := EdgeSpec{From: from, To: to}
		if edgeSeen[e] {
			return nil
		}
		edgeSeen[e] = true
		normalizedEdges = append(normalizedEdges, e)
		adj[from] = append(adj[from], to)
		inDeg[to]++
		return nil
	}

	for _, n := range nodes {
		for _, dep := range n.DependsOn {
			if err := addEdge(dep, n.ID); err != nil {
				return nil, 0, nil, nil, err
			}
		}
	}
	for _, e := range extraEdges {
		if err := addEdge(e.From, e.To); err != nil {
			return nil, 0, nil, nil, err
		}
	}

	for _, n := range nodes {
		if n.Kind == NodeKindSelect && inDeg[n.ID] < 2 {
			return nil, 0, nil, nil, fmt.Errorf("%w: select node %s requires at least 2 upstream dependencies, got %d", ErrInvalidNodeSpec, n.ID, inDeg[n.ID])
		}
	}

	sort.Slice(normalizedEdges, func(i, j int) bool {
		if normalizedEdges[i].From != normalizedEdges[j].From {
			return normalizedEdges[i].From < normalizedEdges[j].From
		}
		return normalizedEdges[i].To < normalizedEdges[j].To
	})

	var queue []string
	waves = make(map[string]int, len(nodes))
	for _, n := range nodes {
		sort.Strings(adj[n.ID])
		if inDeg[n.ID] == 0 {
			queue = append(queue, n.ID)
			waves[n.ID] = 1
		}
	}
	sort.Strings(queue)

	totalWaves = 0
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		order = append(order, u)
		if waves[u] > totalWaves {
			totalWaves = waves[u]
		}
		for _, v := range adj[u] {
			if waves[u]+1 > waves[v] {
				waves[v] = waves[u] + 1
			}
			inDeg[v]--
			if inDeg[v] == 0 {
				queue = append(queue, v)
				sort.Strings(queue)
			}
		}
	}

	if len(order) != len(nodes) {
		return nil, 0, nil, nil, fmt.Errorf("%w: resolved %d of %d nodes", ErrFlowCycleDetected, len(order), len(nodes))
	}
	return waves, totalWaves, order, normalizedEdges, nil
}
