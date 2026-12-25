// Package visual implements Schema v2 EvidenceManifestV2 aggregation, trigger_globs skip,
// infra_error isolation, Stage B1 pure-Go PNG/JPEG pixel diffing, Stage B2 typed DOM/WCAG
// invariant checking, anomaly-priority Stage B3 VLM image selection/downscaling, and
// 2-round auto-return with zero Tier 1 notifications.
package visual

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/glob"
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

	VerdictPass            = "pass"
	VerdictFail            = "fail"
	VerdictSkippedNoVision = "vlm_skipped_no_vision"
	VerdictSkipped         = "skipped"
)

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
	Verdict         string   `json:"verdict"`
	InspectedByRole string   `json:"inspected_by_role,omitempty"`
	ImagesSent      int      `json:"images_sent"`
	SelectedIndices []int    `json:"selected_indices,omitempty"`
	Rounds          int      `json:"rounds,omitempty"`
	Findings        []string `json:"findings"`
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

// Evaluator runs trigger_globs matching, Stage B1 pixel diff, Stage B2 DOM/WCAG invariants,
// Stage B3 VLM selection/downscaling, and CAS persistence.
type Evaluator struct {
	blobs *blobs.Store
	store *db.Store
	clock config.Clock
}

// NewEvaluator constructs a visual Evaluator backed by blobStore and optional SQLite store.
func NewEvaluator(blobStore *blobs.Store, store *db.Store, clock config.Clock) *Evaluator {
	if clock == nil {
		clock = config.RealClock{}
	}
	return &Evaluator{
		blobs: blobStore,
		store: store,
		clock: clock,
	}
}

// MatchesTriggerGlobs reports whether any changed file matches any trigger glob.
// An empty trigger_globs slice matches unconditionally.
func MatchesTriggerGlobs(triggerGlobs, changedFiles []string) (bool, error) {
	if len(triggerGlobs) == 0 {
		return true, nil
	}
	for _, file := range changedFiles {
		for _, pat := range triggerGlobs {
			ok, err := glob.MatchGlobstar(pat, file)
			if err != nil {
				return false, fmt.Errorf("visual: invalid trigger glob %q: %w", pat, err)
			}
			if ok {
				return true, nil
			}
		}
	}
	return false, nil
}

// RunChecks evaluates all CheckInputs into a single unified EvidenceManifestV2 persisted in CAS.
func (e *Evaluator) RunChecks(ctx context.Context, baseSHA, headSHA, gateSummary string, inputs []CheckInput) (EvaluationResult, error) {
	manifest := EvidenceManifestV2{
		SchemaVersion:   ManifestSchemaVersion,
		BaseSHA:         baseSHA,
		HeadSHA:         headSHA,
		GateSummaryLine: gateSummary,
		Checks:          make([]CheckEvidence, 0, len(inputs)),
	}
	hashSet := make(map[string]bool)
	overall := StatusSkipped
	strikes := 0
	blocked := false
	maxReturnRounds := 0

	for _, inp := range inputs {
		ev, checkHashes, checkRounds, checkBlocked, err := e.evaluateCheck(ctx, inp)
		if err != nil {
			return EvaluationResult{}, err
		}
		manifest.Checks = append(manifest.Checks, ev)
		for _, h := range checkHashes {
			hashSet[h] = true
		}
		if checkRounds > maxReturnRounds {
			maxReturnRounds = checkRounds
		}
		if checkBlocked {
			blocked = true
		}
		if ev.ShouldStrike {
			strikes++
		}
		overall = mergeOverallStatus(overall, ev.Status)
	}

	blobHashes := make([]string, 0, len(hashSet))
	for h := range hashSet {
		blobHashes = append(blobHashes, h)
	}
	sort.Strings(blobHashes)

	res := EvaluationResult{
		Manifest:           manifest,
		EvidenceBlobHashes: blobHashes,
		OverallStatus:      overall,
		StrikeIncrement:    strikes,
		Blocked:            blocked,
		AutoReturnRounds:   maxReturnRounds,
	}

	if e.blobs != nil {
		raw, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			return EvaluationResult{}, fmt.Errorf("visual: marshal EvidenceManifestV2: %w", err)
		}
		rec, err := e.blobs.PutBytes(ctx, raw, "application/json")
		if err != nil {
			return EvaluationResult{}, fmt.Errorf("visual: store manifest blob: %w", err)
		}
		if e.store != nil {
			if err := e.store.RecordAttachment(ctx, rec, e.clock.Now().Unix()); err != nil {
				return EvaluationResult{}, fmt.Errorf("visual: record manifest attachment: %w", err)
			}
		}
		res.ManifestSHA256 = rec.SHA256
	}

	return res, nil
}

// PersistCheckpointEvidence updates checkpoints.visual_manifest_sha256 and
// evidence_blob_hashes_json with canonical bare 64-hex digests.
func (e *Evaluator) PersistCheckpointEvidence(ctx context.Context, sessionID string, turnSeq int, res EvaluationResult) error {
	if e.store == nil {
		return nil
	}
	var manifestPtr *string
	if res.ManifestSHA256 != "" {
		norm, err := blobs.NormalizeSHA256Hex(res.ManifestSHA256)
		if err != nil {
			return err
		}
		manifestPtr = &norm
	}
	hashesJSON, err := db.NormalizeHashListJSON(res.EvidenceBlobHashes)
	if err != nil {
		return err
	}
	if _, err := e.store.Writer().ExecContext(ctx, `
		UPDATE checkpoints
		SET visual_manifest_sha256 = ?, evidence_blob_hashes_json = ?, verification_status = ?
		WHERE session_id = ? AND turn_seq = ?;`,
		manifestPtr, hashesJSON, mapVerificationStatus(res.OverallStatus), sessionID, turnSeq,
	); err != nil {
		return fmt.Errorf("visual: persist checkpoint evidence: %w", err)
	}
	return nil
}

func mapVerificationStatus(status string) string {
	switch status {
	case StatusPassed, StatusSkipped:
		return "passed"
	case StatusInfraError:
		return "infra_error"
	default:
		return "failed"
	}
}

func mergeOverallStatus(cur, next string) string {
	rank := func(s string) int {
		switch s {
		case StatusSkipped:
			return 0
		case StatusPassed:
			return 1
		case StatusInfraError:
			return 2
		case StatusFailed:
			return 3
		default:
			return 3
		}
	}
	if rank(next) > rank(cur) {
		return next
	}
	return cur
}

func (e *Evaluator) evaluateCheck(ctx context.Context, inp CheckInput) (CheckEvidence, []string, int, bool, error) {
	presMode := inp.Spec.PresentationMode
	if presMode == "" {
		presMode = "before_after"
	}
	matched, err := MatchesTriggerGlobs(inp.Spec.TriggerGlobs, inp.ChangedFiles)
	if err != nil {
		return CheckEvidence{}, nil, 0, false, err
	}
	if !matched {
		return CheckEvidence{
			CheckName:              inp.Spec.Name,
			CaptureKind:            inp.Spec.CaptureKind,
			Status:                 StatusSkipped,
			SkipReason:             "not_applicable",
			PresentationMode:       "gate_summary_only",
			DOMInvariantViolations: []DOMViolation{},
		}, nil, 0, false, nil
	}

	onInfra := inp.Spec.OnInfraError
	if onInfra == "" {
		onInfra = "block_no_strike"
	}
	makeInfraErr := func(msg string) CheckEvidence {
		return CheckEvidence{
			CheckName:              inp.Spec.Name,
			CaptureKind:            inp.Spec.CaptureKind,
			Status:                 StatusInfraError,
			PresentationMode:       presMode,
			DOMInvariantViolations: []DOMViolation{},
			InfraError:             msg,
			ShouldStrike:           onInfra == "fail_with_strike",
		}
	}

	if inp.CaptureErr != nil {
		return makeInfraErr(inp.CaptureErr.Error()), nil, 0, false, nil
	}
	if inp.MissingJSON {
		return makeInfraErr("evidence.json missing"), nil, 0, false, nil
	}
	if len(inp.Captures) == 0 {
		return makeInfraErr("no visual captures provided"), nil, 0, false, nil
	}

	ev, hashes, b1b2OK, decodedAfter, infraMsg, err := e.runStageB1AndB2(ctx, inp.Spec, presMode, inp.Captures)
	if err != nil {
		return CheckEvidence{}, nil, 0, false, err
	}
	if infraMsg != "" {
		return makeInfraErr(infraMsg), hashes, 0, false, nil
	}
	if !b1b2OK {
		// Hard rule: Stage B1 or B2 failure short-circuits Stage B3 (0 VLM calls).
		ev.Status = StatusFailed
		ev.ShouldStrike = true
		return ev, hashes, 0, false, nil
	}

	if !inp.Spec.VLMSelfInspect {
		ev.Status = StatusPassed
		return ev, hashes, 0, false, nil
	}
	if !inp.ReviewerVision {
		ev.Status = StatusPassed
		ev.VLMSelfInspection = &VLMInspectionResult{
			Verdict:         VerdictSkippedNoVision,
			InspectedByRole: "reviewer",
			ImagesSent:      0,
			Findings:        []string{},
		}
		return ev, hashes, 0, false, nil
	}
	if inp.Inspector == nil {
		ev.Status = StatusPassed
		ev.VLMSelfInspection = &VLMInspectionResult{
			Verdict:         VerdictSkipped,
			InspectedByRole: "reviewer",
			ImagesSent:      0,
			Findings:        []string{},
		}
		return ev, hashes, 0, false, nil
	}

	// Stage B3: anomaly-priority bounded VLM selection & aspect-preserving downscale,
	// with up to 2 silent auto-return rounds (0 Tier 1 notifications -> blocked).
	maxImages := inp.Spec.MaxVLMImages
	if maxImages <= 0 {
		maxImages = DefaultMaxVLMImages
	}
	maxDim := inp.Spec.VLMMaxDimensionPx
	if maxDim <= 0 {
		maxDim = DefaultVLMMaxDimensionPx
	}

	curCaptures := ev.Captures
	curImages := decodedAfter
	autoReturnRounds := 0
	for round := 0; ; round++ {
		selected, selIdx, serr := SelectAndDownscaleVLMImages(curCaptures, curImages, maxImages, maxDim)
		if serr != nil {
			return CheckEvidence{}, nil, autoReturnRounds, false, serr
		}
		vlmResp, verr := inp.Inspector.Inspect(ctx, VLMRequest{
			CheckName: inp.Spec.Name,
			Round:     round,
			Images:    selected,
		})
		if verr != nil {
			return makeInfraErr("vlm inspection failed: " + verr.Error()), hashes, autoReturnRounds, false, nil
		}
		findings := vlmResp.Findings
		if findings == nil {
			findings = []string{}
		}
		ev.VLMSelfInspection = &VLMInspectionResult{
			Verdict:         vlmResp.Verdict,
			InspectedByRole: "reviewer",
			ImagesSent:      len(selected),
			SelectedIndices: selIdx,
			Rounds:          autoReturnRounds,
			Findings:        findings,
		}
		if vlmResp.Verdict == VerdictPass {
			ev.Status = StatusPassed
			return ev, hashes, autoReturnRounds, false, nil
		}

		// VLM failed: auto-return up to 2 rounds before blocking.
		if round >= 2 || inp.AutoReturnFn == nil {
			ev.Status = StatusFailed
			ev.ShouldStrike = true
			return ev, hashes, autoReturnRounds, round >= 2, nil
		}
		autoReturnRounds++
		nextCaptures, rerr := inp.AutoReturnFn(ctx, autoReturnRounds, findings)
		if rerr != nil {
			return makeInfraErr("vlm auto-return failed: " + rerr.Error()), hashes, autoReturnRounds, false, nil
		}
		if len(nextCaptures) > 0 {
			nextEV, nextHashes, nextOK, nextDecoded, nextInfra, nerr := e.runStageB1AndB2(ctx, inp.Spec, presMode, nextCaptures)
			if nerr != nil {
				return CheckEvidence{}, nil, autoReturnRounds, false, nerr
			}
			hashes = append(hashes, nextHashes...)
			if nextInfra != "" {
				return makeInfraErr(nextInfra), hashes, autoReturnRounds, false, nil
			}
			if !nextOK {
				nextEV.Status = StatusFailed
				nextEV.ShouldStrike = true
				nextEV.VLMSelfInspection = &VLMInspectionResult{
					Verdict:         VerdictFail,
					InspectedByRole: "reviewer",
					Rounds:          autoReturnRounds,
					Findings:        findings,
				}
				return nextEV, hashes, autoReturnRounds, false, nil
			}
			ev = nextEV
			curCaptures = nextEV.Captures
			curImages = nextDecoded
		}
	}
}

func (e *Evaluator) runStageB1AndB2(
	ctx context.Context,
	spec config.VisualCheckSpec,
	presMode string,
	captures []CaptureInput,
) (ev CheckEvidence, hashes []string, ok bool, afterImgs []image.Image, infraMsg string, err error) {
	ev = CheckEvidence{
		CheckName:              spec.Name,
		CaptureKind:            spec.CaptureKind,
		PresentationMode:       presMode,
		Captures:               make([]CaptureEvidence, 0, len(captures)),
		DOMInvariantViolations: []DOMViolation{},
	}
	afterImgs = make([]image.Image, len(captures))

	matchedCount := 0
	zeroDiffCount := 0
	newSurfaceCount := 0
	b1Failed := false

	for i, capIn := range captures {
		ce := CaptureEvidence{
			Viewport:     capIn.Viewport,
			AnomalyScore: capIn.AnomalyScore,
		}
		afterImg, afterFmt, derr := decodeRasterStrict(capIn.AfterBytes)
		if derr != nil {
			return ev, hashes, false, nil, fmt.Sprintf("viewport %s after image invalid: %v", capIn.Viewport, derr), nil
		}
		afterImgs[i] = afterImg
		afterMIME := capIn.AfterMIME
		if afterMIME == "" {
			afterMIME = "image/" + afterFmt
		}
		afterSHA, serr := e.storeBlob(ctx, capIn.AfterBytes, afterMIME)
		if serr != nil {
			return ev, hashes, false, nil, "", serr
		}
		if afterSHA != "" {
			ce.AfterBlob = "sha256:" + afterSHA
			hashes = append(hashes, afterSHA)
		}

		if spec.BaselinePolicy == "none" || len(capIn.BeforeBytes) == 0 {
			ce.BaselineStatus = BaselineNewSurface
			newSurfaceCount++
		} else {
			beforeImg, beforeFmt, berr := decodeRasterStrict(capIn.BeforeBytes)
			if berr != nil {
				return ev, hashes, false, nil, fmt.Sprintf("viewport %s before image invalid: %v", capIn.Viewport, berr), nil
			}
			beforeMIME := capIn.BeforeMIME
			if beforeMIME == "" {
				beforeMIME = "image/" + beforeFmt
			}
			beforeSHA, bserr := e.storeBlob(ctx, capIn.BeforeBytes, beforeMIME)
			if bserr != nil {
				return ev, hashes, false, nil, "", bserr
			}
			if beforeSHA != "" {
				ce.BeforeBlob = "sha256:" + beforeSHA
				hashes = append(hashes, beforeSHA)
			}

			ce.BaselineStatus = BaselineMatched
			matchedCount++

			ratio, diffPNG, mismatch, perr := ComputePixelDiff(beforeImg, afterImg, PixelChannelThreshold)
			if perr != nil {
				return ev, hashes, false, nil, "", perr
			}
			ce.PixelDiffRatio = ratio
			ce.DimensionMismatch = mismatch
			if mismatch {
				b1Failed = true
			} else {
				if ratio == 0.0 {
					zeroDiffCount++
				}
				if ratio > spec.MaxPixelDiffRatio {
					b1Failed = true
				}
			}
			if len(diffPNG) > 0 {
				diffSHA, dserr := e.storeBlob(ctx, diffPNG, "image/png")
				if dserr != nil {
					return ev, hashes, false, nil, "", dserr
				}
				if diffSHA != "" {
					ce.DiffBlob = "sha256:" + diffSHA
					hashes = append(hashes, diffSHA)
				}
			}
		}

		var metrics *DOMMetrics
		if capIn.DOMMetrics != nil {
			metrics = capIn.DOMMetrics
		} else if len(capIn.MetricsBytes) > 0 {
			var parsed DOMMetrics
			if jerr := json.Unmarshal(capIn.MetricsBytes, &parsed); jerr != nil {
				return ev, hashes, false, nil, fmt.Sprintf("viewport %s invalid dom-metrics.json: %v", capIn.Viewport, jerr), nil
			}
			metrics = &parsed
			mSHA, mserr := e.storeBlob(ctx, capIn.MetricsBytes, "application/json")
			if mserr != nil {
				return ev, hashes, false, nil, "", mserr
			}
			if mSHA != "" {
				ce.MetricsBlob = "sha256:" + mSHA
				hashes = append(hashes, mSHA)
			}
		}
		if metrics != nil {
			viols := CheckDOMInvariants(capIn.Viewport, *metrics, spec.DOMInvariants)
			ev.DOMInvariantViolations = append(ev.DOMInvariantViolations, viols...)
		}

		ev.Captures = append(ev.Captures, ce)
	}

	if matchedCount > 0 {
		ev.BaselineStatus = BaselineMatched
		// Multi-viewport zero_visual_change triggers ONLY when ALL matched viewports are 0.0.
		if zeroDiffCount == matchedCount {
			b1Failed = true
		}
	} else if newSurfaceCount > 0 {
		ev.BaselineStatus = BaselineNewSurface
	}

	b2Failed := len(ev.DOMInvariantViolations) > 0
	return ev, hashes, !b1Failed && !b2Failed, afterImgs, "", nil
}

func (e *Evaluator) storeBlob(ctx context.Context, data []byte, mimeType string) (string, error) {
	if e.blobs == nil || len(data) == 0 {
		return "", nil
	}
	rec, err := e.blobs.PutBytes(ctx, data, mimeType)
	if err != nil {
		return "", fmt.Errorf("visual: store blob %s: %w", mimeType, err)
	}
	if e.store != nil {
		if err := e.store.RecordAttachment(ctx, rec, e.clock.Now().Unix()); err != nil {
			return "", fmt.Errorf("visual: record blob attachment: %w", err)
		}
	}
	return rec.SHA256, nil
}

func decodeRasterStrict(data []byte) (image.Image, string, error) {
	if len(data) == 0 {
		return nil, "", errors.New("empty image (0 bytes)")
	}
	img, format, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("corrupted image: %w", err)
	}
	if format != "png" && format != "jpeg" {
		return nil, "", fmt.Errorf("unsupported raster format %q (only png/jpeg allowed)", format)
	}
	if img.Bounds().Dx() <= 0 || img.Bounds().Dy() <= 0 {
		return nil, "", errors.New("non-positive image dimensions")
	}
	return img, format, nil
}

// ComputePixelDiff compares before and after images pixel-by-pixel using strict |Δc| > threshold
// across R, G, B, and A channels, returning (diffRatio, highlightDiffPNG, dimensionMismatch, err).
// Dimension mismatch returns (1.0, nil, true, nil).
func ComputePixelDiff(before, after image.Image, threshold int) (float64, []byte, bool, error) {
	bb := before.Bounds()
	ab := after.Bounds()
	if bb.Dx() != ab.Dx() || bb.Dy() != ab.Dy() {
		return 1.0, nil, true, nil
	}
	w, h := ab.Dx(), ab.Dy()
	total := w * h
	if total == 0 {
		return 0.0, nil, false, nil
	}

	diffImg := image.NewNRGBA(image.Rect(0, 0, w, h))
	diffPixels := 0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			bc := color.NRGBAModel.Convert(before.At(bb.Min.X+x, bb.Min.Y+y)).(color.NRGBA)
			ac := color.NRGBAModel.Convert(after.At(ab.Min.X+x, ab.Min.Y+y)).(color.NRGBA)
			if absDiffU8(bc.R, ac.R) > threshold ||
				absDiffU8(bc.G, ac.G) > threshold ||
				absDiffU8(bc.B, ac.B) > threshold ||
				absDiffU8(bc.A, ac.A) > threshold {
				diffPixels++
				diffImg.SetNRGBA(x, y, color.NRGBA{R: 230, G: 126, B: 128, A: 255})
			} else {
				// Dim matching pixels for crisp visual diff highlight.
				diffImg.SetNRGBA(x, y, color.NRGBA{R: ac.R / 3, G: ac.G / 3, B: ac.B / 3, A: 255})
			}
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, diffImg); err != nil {
		return 0, nil, false, fmt.Errorf("visual: encode diff png: %w", err)
	}
	return float64(diffPixels) / float64(total), buf.Bytes(), false, nil
}

func absDiffU8(a, b uint8) int {
	d := int(a) - int(b)
	if d < 0 {
		return -d
	}
	return d
}

// CheckDOMInvariants evaluates Stage B2 typed dom-metrics.json invariants.
func CheckDOMInvariants(viewport string, m DOMMetrics, spec config.DOMInvariantsSpec) []DOMViolation {
	var viols []DOMViolation
	if spec.NoHorizontalOverflow && m.ScrollW > m.ViewportW {
		viols = append(viols, DOMViolation{
			Code:      "horizontal_overflow",
			Viewport:  viewport,
			Message:   fmt.Sprintf("scroll_w (%d) exceeds viewport_w (%d)", m.ScrollW, m.ViewportW),
			Value:     float64(m.ScrollW),
			Threshold: float64(m.ViewportW),
		})
	}

	for _, el := range m.Elements {
		if spec.CheckClippedZeroSize {
			if el.Rect.W <= 0 || el.Rect.H <= 0 {
				viols = append(viols, DOMViolation{
					Code:     "zero_size",
					Viewport: viewport,
					Selector: el.Selector,
					Kind:     el.Kind,
					Message:  fmt.Sprintf("element %q has zero or negative size (%.1fx%.1f)", el.Selector, el.Rect.W, el.Rect.H),
				})
			}
			if el.Clipped {
				viols = append(viols, DOMViolation{
					Code:     "clipped",
					Viewport: viewport,
					Selector: el.Selector,
					Kind:     el.Kind,
					Message:  fmt.Sprintf("element %q is clipped", el.Selector),
				})
			}
		}

		switch el.Kind {
		case "primary_control":
			if spec.MinTouchTargetPx > 0 {
				minDim := math.Min(el.Rect.W, el.Rect.H)
				if minDim < float64(spec.MinTouchTargetPx) {
					viols = append(viols, DOMViolation{
						Code:      "touch_target_too_small",
						Viewport:  viewport,
						Selector:  el.Selector,
						Kind:      el.Kind,
						Message:   fmt.Sprintf("primary_control %q size %.1fx%.1f below %dpx", el.Selector, el.Rect.W, el.Rect.H, spec.MinTouchTargetPx),
						Value:     minDim,
						Threshold: float64(spec.MinTouchTargetPx),
					})
				}
			}
		case "inline_control":
			minDim := math.Min(el.Rect.W, el.Rect.H)
			if minDim < DefaultMinInlineControlAA {
				viols = append(viols, DOMViolation{
					Code:      "inline_control_too_small",
					Viewport:  viewport,
					Selector:  el.Selector,
					Kind:      el.Kind,
					Message:   fmt.Sprintf("inline_control %q size %.1fx%.1f below WCAG 2.2 AA 24px", el.Selector, el.Rect.W, el.Rect.H),
					Value:     minDim,
					Threshold: DefaultMinInlineControlAA,
				})
			} else if spec.MinInlineControlPx > 0 && minDim < float64(spec.MinInlineControlPx) {
				viols = append(viols, DOMViolation{
					Code:      "inline_control_too_small",
					Viewport:  viewport,
					Selector:  el.Selector,
					Kind:      el.Kind,
					Message:   fmt.Sprintf("inline_control %q size %.1fx%.1f below configured %dpx", el.Selector, el.Rect.W, el.Rect.H, spec.MinInlineControlPx),
					Value:     minDim,
					Threshold: float64(spec.MinInlineControlPx),
				})
			}
			if el.NeighborGapPx != nil && *el.NeighborGapPx < DefaultMinInlineGapPx {
				viols = append(viols, DOMViolation{
					Code:      "inline_control_neighbor_gap",
					Viewport:  viewport,
					Selector:  el.Selector,
					Kind:      el.Kind,
					Message:   fmt.Sprintf("inline_control %q neighbor_gap_px %.1f below %.1fpx", el.Selector, *el.NeighborGapPx, DefaultMinInlineGapPx),
					Value:     *el.NeighborGapPx,
					Threshold: DefaultMinInlineGapPx,
				})
			}
		case "focused_input":
			if spec.OSKNoOcclusion && m.OSKRect != nil && rectsIntersect(el.Rect, *m.OSKRect) {
				viols = append(viols, DOMViolation{
					Code:     "osk_occlusion",
					Viewport: viewport,
					Selector: el.Selector,
					Kind:     el.Kind,
					Message:  fmt.Sprintf("focused_input %q intersects osk_rect", el.Selector),
				})
			}
		}

		if spec.MinWCAGContrast > 0 && el.FGHEX != "" && el.BGHEX != "" {
			ratio, err := WCAGContrastRatioHex(el.FGHEX, el.BGHEX)
			if err != nil {
				viols = append(viols, DOMViolation{
					Code:     "invalid_color",
					Viewport: viewport,
					Selector: el.Selector,
					Kind:     el.Kind,
					Message:  err.Error(),
				})
				continue
			}
			if el.Kind == "border" {
				if ratio < DefaultBorderContrastRatio {
					viols = append(viols, DOMViolation{
						Code:      "wcag_contrast_border",
						Viewport:  viewport,
						Selector:  el.Selector,
						Kind:      el.Kind,
						Message:   fmt.Sprintf("border %q contrast %.2f below %.1f:1", el.Selector, ratio, DefaultBorderContrastRatio),
						Value:     ratio,
						Threshold: DefaultBorderContrastRatio,
					})
				}
			} else {
				if ratio < spec.MinWCAGContrast {
					viols = append(viols, DOMViolation{
						Code:      "wcag_contrast",
						Viewport:  viewport,
						Selector:  el.Selector,
						Kind:      el.Kind,
						Message:   fmt.Sprintf("%s %q contrast %.2f below %.1f:1", el.Kind, el.Selector, ratio, spec.MinWCAGContrast),
						Value:     ratio,
						Threshold: spec.MinWCAGContrast,
					})
				}
			}
		}
	}
	return viols
}

func rectsIntersect(a, b DOMRect) bool {
	if a.W <= 0 || a.H <= 0 || b.W <= 0 || b.H <= 0 {
		return false
	}
	return a.X < b.X+b.W && a.X+a.W > b.X && a.Y < b.Y+b.H && a.Y+a.H > b.Y
}

// WCAGContrastRatioHex computes the W3C WCAG 2.1 contrast ratio between two #rgb or #rrggbb hex colors.
func WCAGContrastRatioHex(fgHex, bgHex string) (float64, error) {
	fg, err := parseHexColor(fgHex)
	if err != nil {
		return 0, fmt.Errorf("fg_hex: %w", err)
	}
	bg, err := parseHexColor(bgHex)
	if err != nil {
		return 0, fmt.Errorf("bg_hex: %w", err)
	}
	l1 := relativeLuminance(fg)
	l2 := relativeLuminance(bg)
	if l1 < l2 {
		l1, l2 = l2, l1
	}
	return (l1 + 0.05) / (l2 + 0.05), nil
}

func parseHexColor(s string) (color.NRGBA, error) {
	h := strings.TrimPrefix(strings.TrimSpace(s), "#")
	if len(h) == 3 {
		h = string([]byte{h[0], h[0], h[1], h[1], h[2], h[2]})
	}
	if len(h) != 6 {
		return color.NRGBA{}, fmt.Errorf("invalid hex color %q", s)
	}
	r, err := strconv.ParseUint(h[0:2], 16, 8)
	if err != nil {
		return color.NRGBA{}, fmt.Errorf("invalid hex color %q", s)
	}
	g, err := strconv.ParseUint(h[2:4], 16, 8)
	if err != nil {
		return color.NRGBA{}, fmt.Errorf("invalid hex color %q", s)
	}
	b, err := strconv.ParseUint(h[4:6], 16, 8)
	if err != nil {
		return color.NRGBA{}, fmt.Errorf("invalid hex color %q", s)
	}
	return color.NRGBA{R: uint8(r), G: uint8(g), B: uint8(b), A: 255}, nil
}

func relativeLuminance(c color.NRGBA) float64 {
	lin := func(v uint8) float64 {
		s := float64(v) / 255.0
		if s <= 0.04045 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(c.R) + 0.7152*lin(c.G) + 0.0722*lin(c.B)
}

// SelectAndDownscaleVLMImages selects up to maxImages sorted by descending anomaly/diff priority
// (defeating naive captures[:maxImages] slicing) and downscales each image's longest edge to
// <= maxDimPx preserving aspect ratio without ever upscaling smaller images.
func SelectAndDownscaleVLMImages(
	captures []CaptureEvidence,
	imgs []image.Image,
	maxImages, maxDimPx int,
) ([]VLMImage, []int, error) {
	if maxImages <= 0 {
		maxImages = DefaultMaxVLMImages
	}
	if maxDimPx <= 0 {
		maxDimPx = DefaultVLMMaxDimensionPx
	}

	type scoredItem struct {
		idx   int
		score float64
	}
	items := make([]scoredItem, 0, len(captures))
	for i, c := range captures {
		if i >= len(imgs) || imgs[i] == nil {
			continue
		}
		score := c.AnomalyScore
		if score == 0 {
			score = c.PixelDiffRatio
		}
		items = append(items, scoredItem{idx: i, score: score})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score > items[j].score
		}
		return items[i].idx < items[j].idx
	})
	if len(items) > maxImages {
		items = items[:maxImages]
	}

	selected := make([]VLMImage, 0, len(items))
	indices := make([]int, 0, len(items))
	for _, it := range items {
		if it.idx < 0 || it.idx >= len(imgs) || imgs[it.idx] == nil {
			continue
		}
		scaled := DownscaleLongestEdge(imgs[it.idx], maxDimPx)
		var buf bytes.Buffer
		if err := png.Encode(&buf, scaled); err != nil {
			return nil, nil, fmt.Errorf("visual: encode vlm image %d: %w", it.idx, err)
		}
		selected = append(selected, VLMImage{
			Index:    it.idx,
			Viewport: captures[it.idx].Viewport,
			MIMEType: "image/png",
			Data:     buf.Bytes(),
			Width:    scaled.Bounds().Dx(),
			Height:   scaled.Bounds().Dy(),
			Score:    it.score,
		})
		indices = append(indices, it.idx)
	}
	return selected, indices, nil
}

// DownscaleLongestEdge shrinks src with bilinear interpolation so max(w, h) <= maxDimPx,
// preserving aspect ratio. Images already within maxDimPx are never upscaled.
func DownscaleLongestEdge(src image.Image, maxDimPx int) image.Image {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if maxDimPx <= 0 || (sw <= maxDimPx && sh <= maxDimPx) {
		return src
	}
	var dw, dh int
	if sw >= sh {
		dw = maxDimPx
		dh = int(math.Round(float64(sh) * float64(maxDimPx) / float64(sw)))
	} else {
		dh = maxDimPx
		dw = int(math.Round(float64(sw) * float64(maxDimPx) / float64(sh)))
	}
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}

	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	scaleX := float64(sw) / float64(dw)
	scaleY := float64(sh) / float64(dh)
	for y := 0; y < dh; y++ {
		sy := (float64(y)+0.5)*scaleY - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(math.Floor(sy))
		y1 := y0 + 1
		if y1 >= sh {
			y1 = sh - 1
		}
		fy := sy - float64(y0)
		for x := 0; x < dw; x++ {
			sx := (float64(x)+0.5)*scaleX - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(math.Floor(sx))
			x1 := x0 + 1
			if x1 >= sw {
				x1 = sw - 1
			}
			fx := sx - float64(x0)

			c00 := color.NRGBAModel.Convert(src.At(sb.Min.X+x0, sb.Min.Y+y0)).(color.NRGBA)
			c10 := color.NRGBAModel.Convert(src.At(sb.Min.X+x1, sb.Min.Y+y0)).(color.NRGBA)
			c01 := color.NRGBAModel.Convert(src.At(sb.Min.X+x0, sb.Min.Y+y1)).(color.NRGBA)
			c11 := color.NRGBAModel.Convert(src.At(sb.Min.X+x1, sb.Min.Y+y1)).(color.NRGBA)

			bilerp := func(a, b, c, d uint8) uint8 {
				top := float64(a)*(1-fx) + float64(b)*fx
				bot := float64(c)*(1-fx) + float64(d)*fx
				v := math.Round(top*(1-fy) + bot*fy)
				if v < 0 {
					return 0
				}
				if v > 255 {
					return 255
				}
				return uint8(v)
			}
			dst.SetNRGBA(x, y, color.NRGBA{
				R: bilerp(c00.R, c10.R, c01.R, c11.R),
				G: bilerp(c00.G, c10.G, c01.G, c11.G),
				B: bilerp(c00.B, c10.B, c01.B, c11.B),
				A: bilerp(c00.A, c10.A, c01.A, c11.A),
			})
		}
	}
	return dst
}
