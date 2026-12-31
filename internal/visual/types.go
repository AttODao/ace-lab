// Package visual implements Schema v2 EvidenceManifestV2 aggregation, trigger_globs skip,
// infra_error isolation, Stage B1 pure-Go PNG/JPEG pixel diffing, Stage B2 typed DOM/WCAG
// invariant checking, anomaly-priority Stage B3 VLM image selection/downscaling, and
// 2-round auto-return with zero Tier 1 notifications.
package visual

import (
	"context"

	"github.com/AttODao/ace-lab/internal/config"
)

const (
	// ManifestSchemaVersion is the authoritative EvidenceManifestV2 schema version.
	ManifestSchemaVersion = 2
	// PixelChannelThreshold defines the strict |Δc| > 4 pixel diff threshold.
	PixelChannelThreshold = 4
	// DefaultMaxVLMImages caps images sent to Stage B3 VLM self-inspection.
	DefaultMaxVLMImages = 6
	// DefaultVLMMaxDimensionPx caps the longest edge of images sent to Stage B3 VLM.
	DefaultVLMMaxDimensionPx = 1280
	// DefaultMinInlineGapPx is the WCAG 2.2 spacing threshold for inline controls.
	DefaultMinInlineGapPx = 6.0
	// DefaultMinInlineControlAA is the WCAG 2.2 AA minimum inline target size.
	DefaultMinInlineControlAA = 24.0
	// DefaultBorderContrastRatio is the WCAG 1.4.11 non-text border contrast minimum.
	DefaultBorderContrastRatio = 3.0
)

// Check status and verdict constants.
const (
	StatusPassed     = "passed"
	StatusFailed     = "failed"
	StatusSkipped    = "skipped"
	StatusInfraError = "infra_error"

	BaselineMatched    = "matched"
	BaselineNewSurface = "new_surface"
	// BaselineUnchangedVerified records an all-viewport pixel_diff_ratio == 0.0 run that was
	// accepted because zero_diff_policy == "allow_if_b2_passes" and every Stage B2 DOM/WCAG
	// invariant passed.
	BaselineUnchangedVerified = "unchanged_verified"

	VerdictPass            = "pass"
	VerdictFail            = "fail"
	VerdictSkippedNoVision = "vlm_skipped_no_vision"
	VerdictSkipped         = "skipped"
)

// CaptureRequest supplies context for an extensible CaptureBackend invocation.
type CaptureRequest struct {
	WorktreePath string
	BaseSHA      string
	HeadSHA      string
	Round        int
	Spec         config.VisualCheckSpec
}

// CaptureBackend captures raw visual artifacts for a specific capture_kind
// (e.g. "playwright", "wayland_sway", "android_avd", "headless_3d", "pdf_pages").
type CaptureBackend interface {
	Kind() string
	Capture(ctx context.Context, req CaptureRequest) ([]CaptureInput, error)
}

// VLMImage is one selected and optionally downscaled image passed to VLMInspector.
type VLMImage struct {
	Index    int
	Viewport string
	MIMEType string
	Data     []byte
	Width    int
	Height   int
	Score    float64
}

// VLMRequest carries images and context for a Stage B3 VLM inspection round.
type VLMRequest struct {
	CheckName string
	Round     int
	Images    []VLMImage
}

// VLMResponse carries the VLM verdict and findings.
type VLMResponse struct {
	Verdict  string   `json:"verdict"`
	Findings []string `json:"findings,omitempty"`
}

// VLMInspector is the consumer-defined interface implemented by internal/gate via a
// clean-context reviewer session in internal/acp.
type VLMInspector interface {
	Inspect(ctx context.Context, req VLMRequest) (VLMResponse, error)
}

// EvidenceManifestV2 is the turn-unified visual evidence JSON document persisted to CAS.
// Blob fields inside JSON use "sha256:<64hex>" while DB columns store bare 64-hex digests.
type EvidenceManifestV2 struct {
	SchemaVersion   int             `json:"schema_version"`
	BaseSHA         string          `json:"base_sha"`
	HeadSHA         string          `json:"head_sha"`
	GateSummaryLine string          `json:"gate_summary_line"`
	Checks          []CheckEvidence `json:"checks"`
}

// CheckEvidence captures the outcome of one [[visual_checks]] entry.
type CheckEvidence struct {
	CheckName              string               `json:"check_name"`
	CaptureKind            string               `json:"capture_kind"`
	Status                 string               `json:"status"`
	SkipReason             string               `json:"skip_reason,omitempty"`
	PresentationMode       string               `json:"presentation_mode"`
	BaselineStatus         string               `json:"baseline_status,omitempty"`
	Captures               []CaptureEvidence    `json:"captures,omitempty"`
	DOMInvariantViolations []DOMViolation       `json:"dom_invariant_violations"`
	VLMSelfInspection      *VLMInspectionResult `json:"vlm_self_inspection,omitempty"`
	InfraError             string               `json:"infra_error,omitempty"`
	ShouldStrike           bool                 `json:"should_strike,omitempty"`
}

// CaptureEvidence captures per-viewport pixel diff outputs and manifest blob URIs.
type CaptureEvidence struct {
	Viewport          string  `json:"viewport"`
	BeforeBlob        string  `json:"before_blob,omitempty"`
	AfterBlob         string  `json:"after_blob,omitempty"`
	DiffBlob          string  `json:"diff_blob,omitempty"`
	MetricsBlob       string  `json:"metrics_blob,omitempty"`
	PixelDiffRatio    float64 `json:"pixel_diff_ratio"`
	BaselineStatus    string  `json:"baseline_status,omitempty"`
	DimensionMismatch bool    `json:"dimension_mismatch,omitempty"`
	AnomalyScore      float64 `json:"anomaly_score,omitempty"`
}

// DOMViolation describes one Stage B2 layout or WCAG contrast failure.
type DOMViolation struct {
	Code      string  `json:"code"`
	Viewport  string  `json:"viewport,omitempty"`
	Selector  string  `json:"selector,omitempty"`
	Kind      string  `json:"kind,omitempty"`
	Message   string  `json:"message"`
	Value     float64 `json:"value,omitempty"`
	Threshold float64 `json:"threshold,omitempty"`
}

// VLMInspectionResult captures Stage B3 VLM self-inspection metadata.
type VLMInspectionResult struct {
	Verdict          string   `json:"verdict"`
	InspectedByRole  string   `json:"inspected_by_role,omitempty"`
	ImagesSent       int      `json:"images_sent"`
	SelectedIndices  []int    `json:"selected_indices,omitempty"`
	Rounds           int      `json:"rounds,omitempty"`
	Findings         []string `json:"findings"`
	ResolvedFindings []string `json:"resolved_findings,omitempty"`
}

// DOMMetrics is the typed dom-metrics.json schema evaluated in Stage B2.
type DOMMetrics struct {
	ViewportW int          `json:"viewport_w"`
	ViewportH int          `json:"viewport_h"`
	ScrollW   int          `json:"scroll_w"`
	OSKRect   *DOMRect     `json:"osk_rect,omitempty"`
	Elements  []DOMElement `json:"elements"`
}

// DOMRect represents a CSS pixel bounding box.
type DOMRect struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

// DOMElement describes a single measured DOM element.
type DOMElement struct {
	Selector      string   `json:"selector"`
	Kind          string   `json:"kind"` // "text"|"primary_control"|"inline_control"|"border"|"focused_input"
	Rect          DOMRect  `json:"rect"`
	NeighborGapPx *float64 `json:"neighbor_gap_px,omitempty"`
	FGHEX         string   `json:"fg_hex,omitempty"`
	BGHEX         string   `json:"bg_hex,omitempty"`
	Clipped       bool     `json:"clipped,omitempty"`
}

// CaptureInput supplies raw artifacts for a single viewport capture.
type CaptureInput struct {
	Viewport     string
	BeforeBytes  []byte
	BeforeMIME   string
	AfterBytes   []byte
	AfterMIME    string
	DOMMetrics   *DOMMetrics
	MetricsBytes []byte
	AnomalyScore float64
}

// CheckInput supplies inputs for running one [[visual_checks]] gate.
type CheckInput struct {
	Spec           config.VisualCheckSpec
	WorktreePath   string
	ChangedFiles   []string
	Captures       []CaptureInput
	MissingJSON    bool
	CaptureErr     error
	ReviewerVision bool
	Inspector      VLMInspector
	// AutoReturnFn is invoked on VLM fail for Rounds 1 and 2 (0 Tier 1 notifications).
	// It returns replacement captures (nil keeps existing captures) or an error.
	AutoReturnFn func(ctx context.Context, round int, findings []string) ([]CaptureInput, error)
}

// EvaluationResult aggregates the manifest, stored CAS digest, and gate verdicts.
type EvaluationResult struct {
	Manifest           EvidenceManifestV2
	ManifestSHA256     string   // bare 64-hex
	EvidenceBlobHashes []string // bare 64-hex
	OverallStatus      string   // "passed" | "failed" | "skipped" | "infra_error"
	StrikeIncrement    int
	Blocked            bool
	AutoReturnRounds   int
}
