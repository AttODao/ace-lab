package visual

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/glob"
)

// Evaluator runs trigger_globs matching, Stage B1 pixel diff, Stage B2 DOM/WCAG invariants,
// Stage B3 VLM selection/downscaling, and CAS persistence.
type Evaluator struct {
	blobs    *blobs.Store
	store    *db.Store
	clock    config.Clock
	backends map[string]CaptureBackend
}

// NewEvaluator constructs a visual Evaluator backed by blobStore and optional SQLite store.
func NewEvaluator(blobStore *blobs.Store, store *db.Store, clock config.Clock) *Evaluator {
	if clock == nil {
		clock = config.RealClock{}
	}
	return &Evaluator{
		blobs:    blobStore,
		store:    store,
		clock:    clock,
		backends: make(map[string]CaptureBackend),
	}
}

// RegisterBackend registers one or more CaptureBackends keyed by CaptureBackend.Kind().
func (e *Evaluator) RegisterBackend(backends ...CaptureBackend) {
	if e == nil {
		return
	}
	if e.backends == nil {
		e.backends = make(map[string]CaptureBackend)
	}
	for _, b := range backends {
		if b != nil && b.Kind() != "" {
			e.backends[b.Kind()] = b
		}
	}
}

// MatchesTriggerGlobs reports whether spec triggers a visual check for changedFiles.
//
// Changed paths matching any spec.ExcludeGlobs pattern never trigger the check; when every
// changed path is excluded the check does not trigger at all. An empty trigger_globs slice
// matches unconditionally once at least one non-excluded changed path remains.
func MatchesTriggerGlobs(spec config.VisualCheckSpec, changedFiles []string) (bool, error) {
	remaining := changedFiles
	if len(spec.ExcludeGlobs) > 0 {
		kept := make([]string, 0, len(changedFiles))
		for _, file := range changedFiles {
			ok, err := matchAnyGlob(spec.ExcludeGlobs, file)
			if err != nil {
				return false, fmt.Errorf("visual: invalid exclude glob: %w", err)
			}
			if !ok {
				kept = append(kept, file)
			}
		}
		if len(kept) == 0 && len(changedFiles) > 0 {
			// Every changed path is excluded, so nothing can trigger the check.
			return false, nil
		}
		remaining = kept
	}
	if len(spec.TriggerGlobs) == 0 {
		return true, nil
	}
	for _, file := range remaining {
		ok, err := matchAnyGlob(spec.TriggerGlobs, file)
		if err != nil {
			return false, fmt.Errorf("visual: invalid trigger glob: %w", err)
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

// matchAnyGlob reports whether file matches at least one pattern in patterns.
func matchAnyGlob(patterns []string, file string) (bool, error) {
	for _, pat := range patterns {
		ok, err := glob.MatchGlobstar(pat, file)
		if err != nil {
			return false, fmt.Errorf("pattern %q: %w", pat, err)
		}
		if ok {
			return true, nil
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
		ev, checkHashes, checkRounds, checkBlocked, err := e.evaluateCheck(ctx, baseSHA, headSHA, inp)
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
		sha, err := e.storeBlob(ctx, raw, "application/json")
		if err != nil {
			return EvaluationResult{}, fmt.Errorf("visual: store manifest blob: %w", err)
		}
		res.ManifestSHA256 = sha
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
		v := res.ManifestSHA256
		manifestPtr = &v
	}
	if err := e.store.UpdateCheckpointVisualEvidence(
		ctx, sessionID, turnSeq, manifestPtr, res.EvidenceBlobHashes, mapVerificationStatus(res.OverallStatus),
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

func (e *Evaluator) resolveCheckCaptures(ctx context.Context, baseSHA, headSHA string, inp CheckInput) ([]CaptureInput, CaptureBackend, error) {
	if len(inp.Captures) > 0 || inp.MissingJSON || inp.CaptureErr != nil {
		return inp.Captures, nil, inp.CaptureErr
	}
	if backend, ok := e.backends[inp.Spec.CaptureKind]; ok && backend != nil {
		caps, err := backend.Capture(ctx, CaptureRequest{
			WorktreePath: inp.WorktreePath,
			BaseSHA:      baseSHA,
			HeadSHA:      headSHA,
			Round:        0,
			Spec:         inp.Spec,
		})
		return caps, backend, err
	}
	return nil, nil, nil
}

func (e *Evaluator) evaluateCheck(ctx context.Context, baseSHA, headSHA string, inp CheckInput) (CheckEvidence, []string, int, bool, error) {
	presMode := inp.Spec.PresentationMode
	if presMode == "" {
		presMode = "before_after"
	}
	matched, err := MatchesTriggerGlobs(inp.Spec, inp.ChangedFiles)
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

	captures, usedBackend, capErr := e.resolveCheckCaptures(ctx, baseSHA, headSHA, inp)
	if capErr != nil {
		return makeInfraErr(capErr.Error()), nil, 0, false, nil
	}
	if inp.MissingJSON {
		return makeInfraErr("evidence.json missing"), nil, 0, false, nil
	}
	if len(captures) == 0 {
		return makeInfraErr("no visual captures provided"), nil, 0, false, nil
	}

	ev, hashes, b1b2OK, decodedAfter, infraMsg, err := e.runStageB1AndB2(ctx, inp.Spec, presMode, captures)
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
	if ev.BaselineStatus == BaselineUnchangedVerified {
		// zero_diff_policy == "allow_if_b2_passes" accepted an all-viewport 0.0 diff because
		// every Stage B2 DOM/WCAG invariant passed: pass with 0 strikes and 0 Stage B3 VLM calls.
		ev.Status = StatusPassed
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

	return e.runStageB3Loop(ctx, baseSHA, headSHA, inp, usedBackend, presMode, ev, hashes, decodedAfter, makeInfraErr)
}

func (e *Evaluator) storeBlob(ctx context.Context, data []byte, mimeType string) (string, error) {
	if e.blobs == nil || len(data) == 0 {
		return "", nil
	}
	if e.store != nil {
		rec, err := e.store.PutAndRecordBlob(ctx, data, mimeType)
		if err == nil {
			return rec.SHA256, nil
		}
		if !errors.Is(err, db.ErrNilBlobStore) {
			return "", fmt.Errorf("visual: store blob %s: %w", mimeType, err)
		}
		// Fallback only when store was opened with a nil blobStore while Evaluator has its own e.blobs.
		rec, perr := e.blobs.PutBytes(ctx, data, mimeType)
		if perr != nil {
			return "", fmt.Errorf("visual: store blob %s: %w", mimeType, perr)
		}
		if rerr := e.store.RecordAttachment(ctx, rec, e.clock.Now().Unix()); rerr != nil {
			return "", fmt.Errorf("visual: record blob attachment: %w", rerr)
		}
		return rec.SHA256, nil
	}
	rec, err := e.blobs.PutBytes(ctx, data, mimeType)
	if err != nil {
		return "", fmt.Errorf("visual: store blob %s: %w", mimeType, err)
	}
	return rec.SHA256, nil
}
