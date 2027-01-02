// Ambient TypeScript declarations for the zero-build Ace Lab Web SPA.
// Checked via `tsc --project internal/web/tsconfig.json --noEmit` (not embedded in StaticFS).

declare namespace AceLabTypes {
  type ReviewPinKind = 'diff_line' | 'visual_evidence';

  interface ReviewPinBase {
    id: string;
    kind: ReviewPinKind;
    comment: string;
    createdAt: number;
  }

  interface DiffLineReviewPin extends ReviewPinBase {
    kind: 'diff_line';
    path: string;
    lineStart: number;
    lineEnd: number;
    lineText: string;
  }

  interface VisualEvidenceReviewPin extends ReviewPinBase {
    kind: 'visual_evidence';
    artifactId?: string;
    viewport?: string;
    selector?: string;
    violationRule?: string;
    issue?: string;
    screenshotHash?: string;
  }

  type ReviewPin = DiffLineReviewPin | VisualEvidenceReviewPin;

  interface ReviewPinInput {
    kind: ReviewPinKind;
    path?: string;
    lineStart?: number;
    lineEnd?: number;
    lineText?: string;
    artifactId?: string;
    viewport?: string;
    selector?: string;
    violationRule?: string;
    issue?: string;
    screenshotHash?: string;
    comment: string;
  }

  interface BatchSteerPayload {
    content: string;
    delivery: 'steer';
    attachment_hashes?: string[];
    client_id?: string;
  }

  interface DOMViolation {
    code: string;
    viewport?: string;
    selector?: string;
    kind?: string;
    message: string;
    value?: number;
    threshold?: number;
  }

  interface CaptureEvidence {
    viewport: string;
    before_blob?: string;
    after_blob?: string;
    diff_blob?: string;
    metrics_blob?: string;
    pixel_diff_ratio: number;
    baseline_status?: string;
    dimension_mismatch?: boolean;
    anomaly_score?: number;
  }

  interface VLMInspectionResult {
    verdict: string;
    inspected_by_role?: string;
    images_sent: number;
    selected_indices?: number[];
    rounds?: number;
    findings: string[];
    resolved_findings?: string[];
  }

  interface CheckEvidence {
    check_name: string;
    capture_kind: string;
    status: string;
    skip_reason?: string;
    presentation_mode: string;
    baseline_status?: string;
    captures?: CaptureEvidence[];
    dom_invariant_violations: DOMViolation[];
    vlm_self_inspection?: VLMInspectionResult | null;
    infra_error?: string;
    should_strike?: boolean;
  }

  interface EvidenceManifestV2 {
    schema_version: number;
    base_sha: string;
    head_sha: string;
    gate_summary_line: string;
    checks: CheckEvidence[];
  }

  interface EvidenceEnvelope {
    turn_seq?: number;
    manifest?: EvidenceManifestV2 | null;
    [key: string]: any;
  }

  interface SessionAttachment {
    sha256: string;
    label?: string;
    [key: string]: any;
  }

  interface UserSettings {
    theme: string;
    ui_language: string;
    agent_language: string;
    default_mode: string;
    send_key: string;
    thinking_display: string;
    font_scale: string;
    code_wrap: boolean;
    auto_title_interval?: number;
    plan_swarm_review_rounds?: number;
    impl_swarm_review_rounds?: number;
    feature_models?: Record<string, any>;
    [key: string]: any;
  }

  interface AceLabState {
    view: string;
    projects: any[];
    generalBucket: any;
    workersSummary: any;
    quota: any[];
    offloadLeases: any[];
    sessionsBuckets: { needs_attention: any[]; active_now: any[]; recent: any[]; [key: string]: any };
    searchResults: any[] | null;
    includeArchive: boolean;
    hideFlowSessions: boolean;
    projectFilter: string;
    searchQuery: string;
    scrollPositions: Record<string, any>;
    lastChatTarget: any;
    renamingSid: string | null;
    activeFlows: any[];
    activeFlowsSig: string;
    flowCanvasHydrated: boolean;
    flowCanvasDirty: boolean;
    allFlows: any[];
    flowsByID: Record<string, any>;
    focusedRunId: string | null;
    currentFlowId: string | null;
    currentFlow: any;
    selectedRunId: string | null;
    selectedNodeId: string | null;
    flowStatusFilter: string;
    flowInspectorDock: string;
    flowInspectorDetail: any;
    flowInspectorLoading: boolean;
    flowInspectorReqSeq: number;
    flowQuickProject: string;
    flowQuickKind: string;
    currentSessionId: string | null;
    currentSession: any;
    draft: any;
    events: any[];
    eventsHasMore: boolean;
    eventsOldestSeq: number;
    loadingOlderEvents: boolean;
    optimisticMessages: any[];
    liveTurns: Record<string, any>;
    stoppingSessions: Set<string>;
    stoppedTurnSeqs: Record<string, number>;
    dequeuedQueueIds: Set<string>;
    draftCreatePromises: Record<string, Promise<any>>;
    cancelledDraftIds: Set<string>;
    consumedDraftIds: Set<string>;
    liveRafId: number | null;
    pinnedToBottom: boolean;
    expandedTraces: Set<string>;
    expandedThinking: Set<string>;
    expandedTools: Set<string>;
    collapsedFailedTools: Set<string>;
    collapsedOutputs: Set<string>;
    expandedGroups: Set<string>;
    checkpoints: any[];
    promptQueue: any[];
    handoffCard: any;
    renderedHandoffCardKey: string | null;
    lastAutoChatScrollAt: number;
    handoffConsumedOverride: string | null;
    handoffSubmitting: boolean;
    handoffError: string | null;
    evidence: EvidenceEnvelope | null;
    evCheckIdx: number;
    evViewportIdx: number;
    evCompare: string;
    evSliderPct: number;
    reviewPins: ReviewPin[];
    reviewPinSending: boolean;
    reviewPinError: string;
    reviewPinSelectionStart: number;
    reviewPinSelectionEnd: number;
    reviewPinDraftOpen: boolean;
    reviewPinDraftTarget: Partial<ReviewPinInput> | null;
    attachments: SessionAttachment[];
    settings: UserSettings;
    [key: string]: any;
  }

  interface AceLabNamespace {
    MAX_REVIEW_PINS: number;
    MAX_BATCH_STEER_BYTES: number;
    I18N: {
      en: Record<string, string>;
      ja: Record<string, string>;
      [locale: string]: Record<string, string>;
    };
    state: AceLabState;
    views: Record<string, any>;
    modals: Record<string, any>;
    actions: Record<string, (target?: any, evt?: any) => any>;
    el: (tagOrId: string, props?: Record<string, any> | null, ...children: any[]) => any;
    esc: (value: any) => string;
    t: (key: string, vars?: Record<string, any>) => string;
    tr?: (key: string, en?: string, ja?: string, vars?: Record<string, any>) => string;
    icon: (name: string, size?: number, extraClass?: string) => string;
    showToast: (msg: string, isError?: boolean, opts?: any) => any;
    apiFetch: (url: string, opts?: any) => Promise<any>;
    setHTMLIfChanged: (node: any, html: string) => boolean;
    registerView: (name: string, spec: any) => void;
    registerModal: (name: string, spec: any) => void;
    registerActions: (map: Record<string, (target?: any, evt?: any) => any>) => void;
    addReviewPin: (pinInput: ReviewPinInput) => { ok: boolean; pin?: ReviewPin; error?: string };
    removeReviewPin: (pinId: string) => boolean;
    clearReviewPins: () => void;
    formatBatchSteerMessage: (pins?: ReviewPin[], extraNote?: string) => { text: string; bytes: number; truncated: boolean; error?: string };
    sendBatchSteerPins: (opts?: { sessionId?: string; extraNote?: string }) => Promise<{ ok: boolean; count?: number; error?: string; response?: any }>;
    renderReviewPinTray?: () => void;
    [key: string]: any;
  }
}

interface Window {
  AceLab?: AceLabTypes.AceLabNamespace;
  __ACE_LAB_ROUTE_TEST__?: any;
  webkitAudioContext?: typeof AudioContext;
  [key: string]: any;
}

declare var webkitAudioContext: typeof AudioContext | undefined;
