package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
)

func (s *Server) toolRead(state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Path string `json:"path"`
		Mode string `json:"mode"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	if strings.TrimSpace(args.Path) == "" {
		return "ace_read: path is required", true
	}
	switch args.Mode {
	case "", "raw", "hashline":
	default:
		return fmt.Sprintf("ace_read: invalid mode %q (want raw or hashline)", args.Mode), true
	}
	state.mu.Lock()
	pctx := state.Policy
	editMode := state.Profile.EditStrategy.Mode
	state.mu.Unlock()

	if err := s.policy.CheckPathAccess(pctx, args.Path, policy.AccessRead); err != nil {
		return err.Error(), true
	}
	canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, args.Path)
	if err != nil {
		return err.Error(), true
	}
	info, err := os.Lstat(canon)
	if err != nil {
		return fmt.Sprintf("ace_read: %v", err), true
	}
	if !info.Mode().IsRegular() {
		return fmt.Sprintf("ace_read: %q is not a regular file", args.Path), true
	}
	data, err := os.ReadFile(canon)
	if err != nil {
		return fmt.Sprintf("ace_read: %v", err), true
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return fmt.Sprintf("ace_read: binary or invalid UTF-8 file %q rejected", args.Path), true
	}
	content := string(data)
	mode := args.Mode
	if mode == "" && editMode == edit.ModeHashline {
		mode = "hashline"
	}
	if mode == "hashline" {
		return edit.FormatHashlines(content), false
	}
	return content, false
}

func (s *Server) toolEdit(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Path        string `json:"path"`
		StartRef    string `json:"start_ref"`
		EndRef      string `json:"end_ref"`
		Replacement string `json:"replacement"`
		OldText     string `json:"old_text"`
		NewText     string `json:"new_text"`
		Patch       string `json:"patch"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}

	// Serialize plan-gate check, disk mutation, and EditedFiles update per session.
	state.editMu.Lock()
	defer state.editMu.Unlock()

	state.mu.Lock()
	pctx := state.Policy
	prof := rsProfileCopy(state.Profile)
	planRecorded := state.PlanRecorded
	existingEdited := make(map[string]bool, len(state.EditedFiles))
	for k, v := range state.EditedFiles {
		existingEdited[k] = v
	}
	state.mu.Unlock()

	if prof.EditStrategy.Mode == edit.ModeReadOnly {
		return edit.ApplyReadOnly().Error(), true
	}
	if pctx.ConsecutiveGateFailures >= 3 {
		return fmt.Errorf("%w: %w", policy.ErrPolicyDenied, policy.ErrEditHardLocked).Error(), true
	}
	if pctx.Mode == "ask_plan" {
		return fmt.Errorf("%w: %w", policy.ErrPolicyDenied, policy.ErrReadOnlyMode).Error(), true
	}
	if pctx.ReplanRequired {
		return fmt.Errorf("%w: %w: output a revised <plan> before editing", policy.ErrPolicyDenied, policy.ErrReplanRequired).Error(), true
	}

	threshold := prof.WorkflowPolicy.RequirePlanAboveFiles
	maxLines := prof.EditStrategy.MaxSingleEditLines
	auth := func(p string) error {
		return s.policy.CheckPathAccess(pctx, p, policy.AccessWrite)
	}

	checkPlanGate := func(targets []string) error {
		if threshold <= 0 || planRecorded {
			return nil
		}
		projected := len(existingEdited)
		seen := make(map[string]bool, len(targets))
		for _, t := range targets {
			canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, t)
			if err != nil {
				return err
			}
			if !existingEdited[canon] && !seen[canon] {
				seen[canon] = true
				projected++
			}
		}
		if projected >= threshold {
			return fmt.Errorf("plan required: editing %d distinct files reaches require_plan_above_files=%d; emit a concise <plan> first", projected, threshold)
		}
		return nil
	}

	recordEdited := func(targets []string) {
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.EditedFiles == nil {
			state.EditedFiles = make(map[string]bool)
		}
		for _, t := range targets {
			canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, t)
			if err != nil {
				continue
			}
			state.EditedFiles[canon] = true
		}
	}

	withLock := func(fn func() error) error {
		if pctx.WorktreePath != "" {
			return gitlock.WithWorktreeLock(ctx, pctx.WorktreePath, fn)
		}
		return fn()
	}

	strat := resolveEditStrategy(prof.EditStrategy.Mode)
	if strat == nil {
		return fmt.Sprintf("ace_edit: unsupported edit strategy %q", prof.EditStrategy.Mode), true
	}

	displayPath := args.Path
	if strings.TrimSpace(displayPath) == "" {
		displayPath = ""
	}
	req := edit.EditRequest{
		WorktreeDir:        pctx.WorktreePath,
		DisplayPath:        displayPath,
		StartRef:           args.StartRef,
		EndRef:             args.EndRef,
		Replacement:        args.Replacement,
		OldText:            args.OldText,
		NewText:            args.NewText,
		Patch:              args.Patch,
		MaxSingleEditLines: maxLines,
		Authorize:          auth,
	}

	targets, err := strat.TargetPaths(req)
	if err != nil {
		return err.Error(), true
	}
	if err := checkPlanGate(targets); err != nil {
		return err.Error(), true
	}
	if displayPath != "" {
		canon, rerr := s.policy.ResolveCanonicalPath(pctx.WorktreePath, displayPath)
		if rerr != nil {
			return rerr.Error(), true
		}
		req.ResolvedPath = canon
	}

	var res edit.EditResult
	if err := withLock(func() error {
		var eerr error
		res, eerr = strat.Apply(req)
		return eerr
	}); err != nil {
		return err.Error(), true
	}
	recordEdited(res.TouchedPaths)
	return res.Summary, false
}

func (s *Server) toolShell(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Cmd string `json:"cmd"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	state.mu.Lock()
	pctx := state.Policy
	state.mu.Unlock()

	if err := s.policy.CheckShellCommand(pctx, args.Cmd); err != nil {
		return err.Error(), true
	}

	runCtx, cancel := context.WithTimeout(ctx, s.shellTimeout)
	defer cancel()

	proc := exec.CommandContext(runCtx, "sh", "-c", args.Cmd)
	proc.Dir = pctx.WorktreePath
	procutil.ConfigureCmdPGID(proc, 500*time.Millisecond)

	var combined bytes.Buffer
	proc.Stdout = &combined
	proc.Stderr = &combined
	runErr := proc.Run()
	out := combined.String()
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			return fmt.Sprintf("[exit %d]\n%s", exitErr.ExitCode(), out), true
		}
		return fmt.Sprintf("ace_shell: %v\n%s", runErr, out), true
	}
	return out, false
}

func validateBackendAndLockClass(backend, lockClass string) (string, string, error) {
	b := backend
	if b == "" {
		b = "default"
	}
	switch b {
	case "default", "local", "offload":
	default:
		return "", "", fmt.Errorf("invalid backend %q (want default, local, or offload)", backend)
	}
	lc := lockClass
	if lc == "" {
		lc = "light"
	}
	switch lc {
	case "light", "heavy":
	default:
		if dev, ok := strings.CutPrefix(lc, "device:"); !ok || strings.TrimSpace(dev) == "" {
			return "", "", fmt.Errorf("invalid lock_class %q (want light, heavy, or device:<name>)", lockClass)
		}
	}
	return b, lc, nil
}

func (s *Server) toolExec(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Cmd       string `json:"cmd"`
		Backend   string `json:"backend"`
		LockClass string `json:"lock_class"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	if strings.TrimSpace(args.Cmd) == "" {
		return "ace_exec: cmd is required", true
	}
	backend, lockClass, verr := validateBackendAndLockClass(args.Backend, args.LockClass)
	if verr != nil {
		return "ace_exec: " + verr.Error(), true
	}

	state.mu.Lock()
	pctx := state.Policy
	state.mu.Unlock()

	if err := s.policy.CheckShellCommand(pctx, args.Cmd); err != nil {
		return err.Error(), true
	}
	if s.exec == nil {
		return "ace_exec: execution backend unavailable", true
	}

	res, err := s.exec.SubmitOrRun(ctx, ExecRequest{
		SessionID:    pctx.SessionID,
		WorktreePath: pctx.WorktreePath,
		Cmd:          args.Cmd,
		Backend:      backend,
		LockClass:    lockClass,
	})
	if err != nil {
		if strings.TrimSpace(res.Output) != "" {
			return fmt.Sprintf("ace_exec: %v\n%s", err, res.Output), true
		}
		return fmt.Sprintf("ace_exec: %v", err), true
	}
	if res.Status == "detached_queued" || res.Status == "detached_running" {
		b, merr := json.Marshal(map[string]string{
			"status": res.Status,
			"job_id": res.JobID,
		})
		if merr != nil {
			return fmt.Sprintf("ace_exec: marshal detached result: %v", merr), true
		}
		return string(b), false
	}
	if res.Status != "passed" {
		if res.Output == "" {
			return fmt.Sprintf("[status %s exit %d]", res.Status, res.ExitCode), true
		}
		return res.Output, true
	}
	return res.Output, false
}
