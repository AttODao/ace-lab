package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
)

func (w *Worker) handleIncoming(msg WireMessage) {
	hasID := len(bytes.TrimSpace(msg.ID)) > 0
	if msg.Method != "" && !hasID {
		// Notification (e.g., session/update).
		if msg.Method == "session/update" {
			var ev UpdateEvent
			if err := json.Unmarshal(msg.Params, &ev); err == nil {
				ev.Raw = append(json.RawMessage(nil), msg.Params...)
				if ev.Kind == "config_option_update" && len(ev.ConfigOptions) > 0 {
					w.recordConfigOptions(ev.SessionID, ev.ConfigOptions)
				}
				w.accumulateUpdate(ev)
				if w.callbacks.OnUpdate != nil {
					w.callbacks.OnUpdate(ev)
				}
			}
		}
		return
	}
	if msg.Method != "" && hasID {
		// Engine -> Client request callback (run asynchronously bounded by cbWG so stdout never stalls).
		reqID := append(json.RawMessage(nil), msg.ID...)
		method := msg.Method
		params := append(json.RawMessage(nil), msg.Params...)
		w.cbWG.Add(1)
		go func() {
			defer w.cbWG.Done()
			w.handleEngineRequest(reqID, method, params)
		}()
		return
	}
	if hasID {
		key := normalizeRPCID(msg.ID)
		w.pendingMu.Lock()
		pc, ok := w.pending[key]
		if ok {
			delete(w.pending, key)
		}
		w.pendingMu.Unlock()
		if ok {
			pc.ch <- msg
			close(pc.ch)
		}
	}
}

func (w *Worker) handleEngineRequest(id json.RawMessage, method string, params json.RawMessage) {
	switch method {
	case "session/request_permission":
		var req PermissionRequest
		if err := json.Unmarshal(params, &req); err != nil {
			w.replyError(id, -32602, "invalid permission params: "+err.Error())
			return
		}
		var resp PermissionResponse
		if w.callbacks.OnPermission != nil {
			resp = w.callbacks.OnPermission(req)
		} else {
			resp = defaultPermissionChoice(req)
		}
		w.replyResult(id, resp)
	case "session/questions":
		var req QuestionsRequest
		if err := json.Unmarshal(params, &req); err != nil {
			w.replyError(id, -32602, "invalid questions params: "+err.Error())
			return
		}
		var resp QuestionsResponse
		if w.callbacks.OnQuestions != nil {
			resp = w.callbacks.OnQuestions(req)
		} else {
			resp = defaultQuestionsResponse(req, w.IsUnattended())
		}
		w.replyResult(id, resp)
	default:
		w.replyError(id, -32601, fmt.Sprintf("client method %q not supported", method))
	}
}

func defaultPermissionChoice(req PermissionRequest) PermissionResponse {
	var resp PermissionResponse
	resp.Outcome.Outcome = "selected"
	for _, opt := range req.Options {
		if strings.Contains(strings.ToLower(opt.Kind), "allow") || strings.Contains(strings.ToLower(opt.OptionID), "allow") {
			resp.Outcome.OptionID = opt.OptionID
			return resp
		}
	}
	if len(req.Options) > 0 {
		resp.Outcome.OptionID = req.Options[0].OptionID
		return resp
	}
	resp.Outcome.Outcome = "cancelled"
	return resp
}

func defaultQuestionsResponse(req QuestionsRequest, unattended bool) QuestionsResponse {
	ans := make(map[string]string, len(req.Questions))
	for _, q := range req.Questions {
		if unattended {
			if q.Default != "" {
				ans[q.ID] = q.Default
			} else if len(q.Options) > 0 {
				ans[q.ID] = q.Options[0]
			}
		}
	}
	return QuestionsResponse{Answers: ans}
}

func (w *Worker) replyResult(id json.RawMessage, result any) {
	resBytes, err := json.Marshal(result)
	if err != nil {
		w.replyError(id, -32603, "marshal response: "+err.Error())
		return
	}
	if werr := w.writeMessage(WireMessage{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Result:  resBytes,
	}); werr != nil {
		return
	}
}

func (w *Worker) replyError(id json.RawMessage, code int, msg string) {
	if werr := w.writeMessage(WireMessage{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Error:   &RPCError{Code: code, Message: msg},
	}); werr != nil {
		return
	}
}

func normalizeRPCID(raw json.RawMessage) string {
	return string(bytes.TrimSpace(raw))
}

// Call sends a JSON-RPC 2.0 request and waits for its matching response, ctx cancellation,
// or worker exit.
func (w *Worker) Call(ctx context.Context, method string, params any, out any) error {
	paramBytes, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("acp: marshal %s params: %w", method, err)
	}

	w.pendingMu.Lock()
	if w.closed {
		cerr := w.closeErr
		w.pendingMu.Unlock()
		return cerr
	}
	w.nextID++
	idNum := strconv.FormatInt(w.nextID, 10)
	idRaw := json.RawMessage(idNum)
	pc := &pendingCall{ch: make(chan WireMessage, 1)}
	w.pending[idNum] = pc
	w.pendingMu.Unlock()

	if werr := w.writeMessage(WireMessage{
		JSONRPC: JSONRPCVersion,
		ID:      idRaw,
		Method:  method,
		Params:  paramBytes,
	}); werr != nil {
		w.pendingMu.Lock()
		delete(w.pending, idNum)
		w.pendingMu.Unlock()
		return werr
	}

	select {
	case <-ctx.Done():
		w.pendingMu.Lock()
		delete(w.pending, idNum)
		w.pendingMu.Unlock()
		return ctx.Err()
	case resp, ok := <-pc.ch:
		if !ok {
			w.pendingMu.Lock()
			cerr := w.closeErr
			w.pendingMu.Unlock()
			if cerr == nil || errors.Is(cerr, ErrWorkerClosed) {
				return fmt.Errorf("%w: connection closed during %s", ErrWorkerCrashed, method)
			}
			return cerr
		}
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(bytes.TrimSpace(resp.Result)) > 0 {
			if jerr := json.Unmarshal(resp.Result, out); jerr != nil {
				return fmt.Errorf("%w: decode %s result: %v", ErrInvalidWireFrame, method, jerr)
			}
		}
		w.Touch()
		return nil
	}
}

// SendCancelNotification writes a JSON-RPC 2.0 session/cancel notification with NO "id" field.
func (w *Worker) SendCancelNotification(sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	paramBytes, err := json.Marshal(SessionCancelParams{SessionID: sessionID})
	if err != nil {
		return fmt.Errorf("acp: marshal session/cancel: %w", err)
	}
	return w.writeMessage(WireMessage{
		JSONRPC: JSONRPCVersion,
		Method:  "session/cancel",
		Params:  paramBytes,
	})
}

// Initialize performs the ACP initialize handshake.
func (w *Worker) Initialize(ctx context.Context) (AgentCapabilities, error) {
	var res InitializeResult
	err := w.Call(ctx, "initialize", InitializeParams{
		ProtocolVersion:    ProtocolVersion,
		ClientCapabilities: map[string]any{},
		ClientInfo:         ClientInfo{Name: ClientName, Version: ClientVersion},
	}, &res)
	if err != nil {
		return AgentCapabilities{}, err
	}
	return res.ParsedCapabilities(), nil
}

// SessionNew starts a frozen ACP session with lexicographically sorted stdio mcpServers.
func (w *Worker) SessionNew(ctx context.Context, cwd string, servers []MCPServerSpec, staticPrefix string, includeAppendMeta bool) (string, error) {
	params := SessionNewParams{
		Cwd:        cwd,
		MCPServers: CanonicalizeMCPServers(servers),
	}
	if includeAppendMeta && staticPrefix != "" {
		params.Meta = BuildSystemPromptMeta(staticPrefix)
	}
	var res SessionIDResult
	if err := w.Call(ctx, "session/new", params, &res); err != nil {
		return "", err
	}
	if strings.TrimSpace(res.SessionID) == "" {
		return "", fmt.Errorf("%w: session/new returned empty sessionId", ErrInvalidWireFrame)
	}
	w.recordSessionMeta(res.SessionID, res)
	w.SetACPSessionID(res.SessionID)
	return res.SessionID, nil
}

// SessionLoad resumes an existing ACP session with frozen stdio mcpServers.
func (w *Worker) SessionLoad(ctx context.Context, acpSessionID, cwd string, servers []MCPServerSpec, staticPrefix string, includeAppendMeta bool) (string, error) {
	params := SessionLoadParams{
		SessionID:  acpSessionID,
		Cwd:        cwd,
		MCPServers: CanonicalizeMCPServers(servers),
	}
	if includeAppendMeta && staticPrefix != "" {
		params.Meta = BuildSystemPromptMeta(staticPrefix)
	}
	var res SessionIDResult
	if err := w.Call(ctx, "session/load", params, &res); err != nil {
		return "", err
	}
	sid := res.SessionID
	if sid == "" {
		sid = acpSessionID
	}
	w.recordSessionMeta(sid, res)
	w.SetACPSessionID(sid)
	return sid, nil
}

// SessionFork forks a warm parent ACP session (cwd and mcpServers are mandatory).
func (w *Worker) SessionFork(ctx context.Context, parentACPSID, cwd string, servers []MCPServerSpec) (string, error) {
	if strings.TrimSpace(parentACPSID) == "" {
		return "", errors.New("acp: parentACPSID required for session/fork")
	}
	var res SessionIDResult
	if err := w.Call(ctx, "session/fork", SessionForkParams{
		SessionID:  parentACPSID,
		Cwd:        cwd,
		MCPServers: CanonicalizeMCPServers(servers),
	}, &res); err != nil {
		return "", err
	}
	if strings.TrimSpace(res.SessionID) == "" {
		return "", fmt.Errorf("%w: session/fork returned empty sessionId", ErrInvalidWireFrame)
	}
	w.recordSessionMeta(res.SessionID, res)
	// Do NOT overwrite w.acpSessionID here: the parent session retains ownership of its own sessionId.
	return res.SessionID, nil
}

func (w *Worker) recordSessionMeta(acpSessionID string, res SessionIDResult) {
	if strings.TrimSpace(acpSessionID) == "" {
		return
	}
	meta := &acpSessionMeta{}
	if res.Models != nil {
		meta.hasModels = true
		meta.currentModelID = res.Models.CurrentModelID
		meta.models = cloneSessionModelsState(res.Models)
	}
	if res.Modes != nil {
		meta.hasModes = true
		meta.currentModeID = res.Modes.CurrentModeID
		if len(res.Modes.AvailableModes) > 0 {
			meta.availableModes = make([]string, 0, len(res.Modes.AvailableModes))
			for _, m := range res.Modes.AvailableModes {
				if strings.TrimSpace(m.ID) != "" {
					meta.availableModes = append(meta.availableModes, m.ID)
				}
			}
		}
	}
	if len(res.ConfigOptions) > 0 {
		meta.configOptions = cloneSessionConfigOptions(res.ConfigOptions)
	}
	w.sessionMetaMu.Lock()
	if w.sessionMeta == nil {
		w.sessionMeta = make(map[string]*acpSessionMeta)
	}
	w.sessionMeta[acpSessionID] = meta
	w.sessionMetaMu.Unlock()
}

func (w *Worker) recordConfigOptions(acpSessionID string, opts []SessionConfigOption) {
	if strings.TrimSpace(acpSessionID) == "" || len(opts) == 0 {
		return
	}
	cloned := cloneSessionConfigOptions(opts)
	w.sessionMetaMu.Lock()
	if w.sessionMeta == nil {
		w.sessionMeta = make(map[string]*acpSessionMeta)
	}
	meta, ok := w.sessionMeta[acpSessionID]
	if !ok || meta == nil {
		meta = &acpSessionMeta{}
		w.sessionMeta[acpSessionID] = meta
	}
	meta.configOptions = cloned
	w.sessionMetaMu.Unlock()
}

func (w *Worker) sessionMetaSnapshot(acpSessionID string) (acpSessionMeta, bool) {
	w.sessionMetaMu.Lock()
	defer w.sessionMetaMu.Unlock()
	meta, ok := w.sessionMeta[acpSessionID]
	if !ok || meta == nil {
		return acpSessionMeta{}, false
	}
	cp := *meta
	if meta.models != nil {
		cp.models = cloneSessionModelsState(meta.models)
	}
	if len(meta.availableModes) > 0 {
		cp.availableModes = append([]string(nil), meta.availableModes...)
	}
	if len(meta.configOptions) > 0 {
		cp.configOptions = cloneSessionConfigOptions(meta.configOptions)
	}
	return cp, true
}

// SessionSetModel switches the active model for acpSessionID via ACP session/set_model.
// It decodes the optional SessionSetModelResult payload and fails with ErrModelMismatch when
// the engine reports a different active model than the requested one (silent alias substitution).
func (w *Worker) SessionSetModel(ctx context.Context, acpSessionID, modelID string) error {
	if strings.TrimSpace(acpSessionID) == "" {
		return errors.New("acp: acpSessionID required for session/set_model")
	}
	target := strings.TrimSpace(modelID)
	if target == "" {
		return errors.New("acp: modelID required for session/set_model")
	}
	var prevModel string
	var prevMeta *acpSessionMeta
	var prevConfigHead *SessionConfigOption
	w.sessionMetaMu.Lock()
	if meta, ok := w.sessionMeta[acpSessionID]; ok && meta != nil {
		prevModel = meta.currentModelID
		prevMeta = meta
		if len(meta.configOptions) > 0 {
			prevConfigHead = &meta.configOptions[0]
		}
	}
	w.sessionMetaMu.Unlock()

	var res SessionSetModelResult
	if err := w.Call(ctx, "session/set_model", SessionSetModelParams{
		SessionID: acpSessionID,
		ModelID:   target,
	}, &res); err != nil {
		return err
	}
	// Both the top-level and the nested models payload are validated so a contradictory
	// reply ({"currentModelId":"<target>","models":{"currentModelId":"<other>"}}) cannot
	// bypass the mismatch guard below.
	topModel := strings.TrimSpace(res.CurrentModelID)
	nestedModel := ""
	if res.Models != nil {
		nestedModel = strings.TrimSpace(res.Models.CurrentModelID)
	}
	reportedModel := ""
	switch {
	case topModel != "" && topModel != target:
		reportedModel = topModel
	case nestedModel != "" && nestedModel != target:
		reportedModel = nestedModel
	}

	w.sessionMetaMu.Lock()
	if w.sessionMeta == nil {
		w.sessionMeta = make(map[string]*acpSessionMeta)
	}
	meta, ok := w.sessionMeta[acpSessionID]
	if !ok || meta == nil {
		meta = &acpSessionMeta{hasModels: true}
		w.sessionMeta[acpSessionID] = meta
	}
	// If the model switched and no fresh configOptions slice was recorded during the RPC
	// (recordSessionMeta and recordConfigOptions allocate a new backing array via
	// cloneSessionConfigOptions while prevConfigHead keeps the old one alive), clear stale
	// per-option CurrentValue fields so SetEffort does not short-circuit on the prior model's state.
	clearStaleConfigValues := func() {
		if prevModel != meta.currentModelID && meta == prevMeta && prevConfigHead != nil &&
			len(meta.configOptions) > 0 && &meta.configOptions[0] == prevConfigHead {
			for i := range meta.configOptions {
				meta.configOptions[i].CurrentValue = ""
			}
		}
	}
	// applyModelState records the active model reported by the engine and merges the optional
	// models payload. A partial {"models":{"currentModelId":"..."}} reply omits availableModels,
	// so the session/new (or prior) advertised list is preserved instead of being wiped.
	applyModelState := func(active string) {
		if res.Models != nil {
			cloned := cloneSessionModelsState(res.Models)
			if len(cloned.AvailableModels) == 0 && meta.models != nil && len(meta.models.AvailableModels) > 0 {
				cloned.AvailableModels = append([]SessionModelInfo(nil), meta.models.AvailableModels...)
			}
			cloned.CurrentModelID = active
			meta.models = cloned
			meta.hasModels = true
			return
		}
		if meta.models != nil {
			meta.models.CurrentModelID = active
		}
	}
	if reportedModel != "" {
		// Record the engine-reported state instead of the requested alias so downstream
		// session metadata never claims the requested model is active.
		meta.currentModelID = reportedModel
		applyModelState(reportedModel)
		clearStaleConfigValues()
		w.sessionMetaMu.Unlock()
		return fmt.Errorf("%w: requested %q, engine reported %q", ErrModelMismatch, target, reportedModel)
	}
	meta.currentModelID = target
	applyModelState(target)
	clearStaleConfigValues()
	w.sessionMetaMu.Unlock()
	return nil
}

// SessionSetConfigOption updates a session configuration option via ACP session/set_config_option.
func (w *Worker) SessionSetConfigOption(ctx context.Context, sessionID, configID, value string) (SessionSetConfigOptionResult, error) {
	if strings.TrimSpace(sessionID) == "" {
		return SessionSetConfigOptionResult{}, errors.New("acp: sessionID required for session/set_config_option")
	}
	if strings.TrimSpace(configID) == "" {
		return SessionSetConfigOptionResult{}, errors.New("acp: configID required for session/set_config_option")
	}
	if strings.TrimSpace(value) == "" {
		return SessionSetConfigOptionResult{}, errors.New("acp: value required for session/set_config_option")
	}
	var res SessionSetConfigOptionResult
	if err := w.Call(ctx, "session/set_config_option", SessionSetConfigOptionParams{
		SessionID: sessionID,
		ConfigID:  configID,
		Value:     value,
	}, &res); err != nil {
		return SessionSetConfigOptionResult{}, err
	}
	w.sessionMetaMu.Lock()
	if w.sessionMeta == nil {
		w.sessionMeta = make(map[string]*acpSessionMeta)
	}
	meta, ok := w.sessionMeta[sessionID]
	if !ok || meta == nil {
		meta = &acpSessionMeta{}
		w.sessionMeta[sessionID] = meta
	}
	if len(res.ConfigOptions) > 0 {
		meta.configOptions = cloneSessionConfigOptions(res.ConfigOptions)
	} else {
		for i := range meta.configOptions {
			if meta.configOptions[i].ID == configID {
				meta.configOptions[i].CurrentValue = value
				break
			}
		}
	}
	w.sessionMetaMu.Unlock()
	return res, nil
}

// SessionSetMode switches the active mode for acpSessionID via ACP session/set_mode.
func (w *Worker) SessionSetMode(ctx context.Context, acpSessionID, modeID string) error {
	if strings.TrimSpace(acpSessionID) == "" {
		return errors.New("acp: acpSessionID required for session/set_mode")
	}
	if strings.TrimSpace(modeID) == "" {
		return errors.New("acp: modeID required for session/set_mode")
	}
	if err := w.Call(ctx, "session/set_mode", SessionSetModeParams{
		SessionID: acpSessionID,
		ModeID:    modeID,
	}, nil); err != nil {
		return err
	}
	w.sessionMetaMu.Lock()
	if w.sessionMeta == nil {
		w.sessionMeta = make(map[string]*acpSessionMeta)
	}
	meta, ok := w.sessionMeta[acpSessionID]
	if !ok || meta == nil {
		meta = &acpSessionMeta{hasModes: true}
		w.sessionMeta[acpSessionID] = meta
	}
	meta.currentModeID = modeID
	w.sessionMetaMu.Unlock()
	return nil
}

func (w *Worker) accumulateUpdate(ev UpdateEvent) {
	w.promptAccumMu.Lock()
	defer w.promptAccumMu.Unlock()
	acc := w.activePrompt
	if acc == nil {
		return
	}
	if ev.SessionID != "" && acc.sessionID != "" && ev.SessionID != acc.sessionID {
		return
	}
	switch ev.Kind {
	case "agent_message_chunk", "text_delta", "assistant_delta":
		if ev.Text != "" {
			acc.text.WriteString(ev.Text)
		}
	case "tool_call":
		if ev.ToolCallID != "" {
			if _, seen := acc.seenToolIDs[ev.ToolCallID]; !seen {
				acc.seenToolIDs[ev.ToolCallID] = struct{}{}
				acc.toolCalls++
			}
		} else {
			acc.toolCalls++
		}
	case "tool_call_update":
		if ev.ToolCallID != "" {
			if _, seen := acc.seenToolIDs[ev.ToolCallID]; !seen {
				acc.seenToolIDs[ev.ToolCallID] = struct{}{}
				acc.toolCalls++
			}
		}
	}
}

func effectiveActivityTimeout(base time.Duration, ctx context.Context, clock config.Clock) time.Duration {
	if base <= 0 {
		base = DefaultActivityTimeout
	}
	if ctx == nil {
		return base
	}
	dl, ok := ctx.Deadline()
	if !ok {
		return base
	}
	var rem time.Duration
	if clock == nil {
		rem = time.Until(dl)
	} else if _, isReal := clock.(config.RealClock); isReal {
		rem = time.Until(dl)
	} else {
		rem = dl.Sub(clock.Now())
	}
	if rem > 2*time.Second {
		margin := rem / 4
		if margin < 15*time.Second {
			margin = 15 * time.Second
		}
		eff := rem - margin
		if eff < rem/2 {
			eff = rem / 2
		}
		if eff >= rem {
			eff = rem - time.Second
		}
		if eff > 0 && base > eff {
			return eff
		}
	}
	return base
}

// SessionPrompt executes a single session/prompt turn guarded by a per-Worker turn semaphore
// (so shared forked sessions never collide on watchdog state) and the injectable-Clock Activity
// Watchdog. It resets the watchdog on every frame or heartbeat.
func (w *Worker) SessionPrompt(ctx context.Context, acpSessionID string, blocks []PromptContentBlock) (SessionPromptResult, error) {
	select {
	case w.turnSem <- struct{}{}:
		defer func() { <-w.turnSem }()
	case <-ctx.Done():
		return SessionPromptResult{}, ctx.Err()
	}
	if acpSessionID == "" {
		acpSessionID = w.ACPSessionID()
	}
	promptCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Drain any stale activity notification before arming watchdog.
	select {
	case <-w.activityCh:
	default:
	}
	w.lastActMu.Lock()
	w.lastAct = w.clock.Now()
	w.lastActMu.Unlock()

	acc := &promptAccumulator{
		sessionID:   acpSessionID,
		seenToolIDs: make(map[string]struct{}),
	}
	w.promptAccumMu.Lock()
	w.activePrompt = acc
	w.promptAccumMu.Unlock()
	defer func() {
		w.promptAccumMu.Lock()
		if w.activePrompt == acc {
			w.activePrompt = nil
		}
		w.promptAccumMu.Unlock()
	}()

	var timedOut atomic.Bool
	watchdogDone := make(chan struct{})
	go w.runActivityWatchdog(promptCtx, cancel, &timedOut, watchdogDone)

	var res SessionPromptResult
	callErr := w.Call(promptCtx, "session/prompt", SessionPromptParams{
		SessionID: acpSessionID,
		Prompt:    blocks,
	}, &res)
	cancel()
	<-watchdogDone

	// Snapshot the accumulated partial output BEFORE any error return so a mid-turn
	// activity timeout or RPC error still surfaces the assistant text and tool-call count
	// the subprocess already produced (mirroring openAIHTTPDriver's partialResult) instead
	// of a zero-value SessionPromptResult{}.
	w.promptAccumMu.Lock()
	accText := acc.text.String()
	accToolCalls := acc.toolCalls
	if w.activePrompt == acc {
		w.activePrompt = nil
	}
	w.promptAccumMu.Unlock()

	withPartial := func(r SessionPromptResult) SessionPromptResult {
		if strings.TrimSpace(r.Text) == "" && accText != "" {
			r.Text = accText
		}
		if r.ToolCalls == 0 && accToolCalls > 0 {
			r.ToolCalls = accToolCalls
		}
		return r
	}

	if timedOut.Load() {
		w.KillWorkerGroup()
		return withPartial(res), fmt.Errorf("%w: silent for %s", ErrActivityTimeout, w.actTimeout)
	}
	if callErr != nil {
		return withPartial(res), callErr
	}
	return withPartial(res), nil
}

func (w *Worker) runActivityWatchdog(ctx context.Context, cancel context.CancelFunc, timedOut *atomic.Bool, done chan struct{}) {
	defer close(done)
	waitDur := w.actTimeout
	timerCh := w.clock.After(waitDur)
	if w.callbacks.OnWatchdogArmed != nil {
		w.callbacks.OnWatchdogArmed()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.activityCh:
			// Activity updated lastAct; check again when current timer fires or re-arm later.
		case <-timerCh:
			w.lastActMu.Lock()
			elapsed := w.clock.Now().Sub(w.lastAct)
			w.lastActMu.Unlock()
			if elapsed >= w.actTimeout {
				timedOut.Store(true)
				cancel()
				return
			}
			remaining := w.actTimeout - elapsed
			if remaining <= 0 {
				remaining = w.actTimeout
			}
			timerCh = w.clock.After(remaining)
			if w.callbacks.OnWatchdogTick != nil {
				w.callbacks.OnWatchdogTick(elapsed, remaining)
			}
		}
	}
}
