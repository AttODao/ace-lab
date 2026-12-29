package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/oklog/ulid/v2"
)

func ctlACPRun(args []string, stdout io.Writer) (retErr error) {
	fs := flag.NewFlagSet("ctl acp-run", flag.ContinueOnError)
	role := fs.String("role", "fast", "role id (architect|implementer|reviewer|fast)")
	effort := fs.String("effort", "", "optional effort level (low|medium|high|xhigh|max)")
	prompt := fs.String("prompt", "", "prompt text")
	archive := fs.Bool("archive", false, "mark created session as archived")
	var bf bundleFlags
	bf.register(fs, defaultConfigDir())
	addr := fs.String("addr", "", "optional daemon HTTP URL (otherwise direct one-shot run)")
	authTokenFile := fs.String("auth-token-file", "", "optional path to auth token file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*prompt) == "" {
		return errors.New("ctl acp-run requires --prompt")
	}
	reqEffort := strings.TrimSpace(*effort)
	if reqEffort != "" && !config.IsValidEffortLevel(reqEffort) {
		return fmt.Errorf("ctl acp-run: invalid --effort %q (must be low|medium|high|xhigh|max)", reqEffort)
	}
	if strings.TrimSpace(*addr) != "" {
		tok, terr := resolveCtlAuthToken(*authTokenFile, flagWasSet(fs, "auth-token-file"), bf.configDir, flagWasSet(fs, "config-dir"), bf.pluginDirs)
		if terr != nil {
			return fmt.Errorf("ctl acp-run: %w", terr)
		}
		baseURL := strings.TrimRight(*addr, "/")
		payload := map[string]any{
			"role_id":         *role,
			"title":           "acp-run:" + *role,
			"initial_message": *prompt,
		}
		if reqEffort != "" {
			payload["effort"] = reqEffort
		}
		raw, err := doJSONRequest(http.MethodPost, baseURL+"/api/v1/sessions", payload, tok)
		if err != nil {
			return err
		}
		if *archive {
			var created struct {
				ID string `json:"id"`
			}
			if jerr := json.Unmarshal(raw, &created); jerr != nil {
				return jerr
			}
			if created.ID != "" {
				if werr := awaitSessionIdle(baseURL, created.ID, 5*time.Minute, tok); werr != nil {
					return werr
				}
				patched, perr := doJSONRequest(http.MethodPatch, baseURL+"/api/v1/sessions/"+url.PathEscape(created.ID), map[string]any{
					"attention_state": "archived",
				}, tok)
				if perr != nil {
					return perr
				}
				raw = patched
			}
		}
		_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
		return werr
	}

	bundle, err := bf.load()
	if err != nil {
		return err
	}
	binding, ok := bundle.Routing.Roles[config.RoleID(*role)]
	if !ok {
		return fmt.Errorf("unknown role %q", *role)
	}
	effectiveEffort := reqEffort
	if effectiveEffort != "" {
		if len(bundle.Routing.Models) > 0 {
			if cat, ok := bundle.FindModelCatalogEntry(binding.Engine, binding.Model); ok {
				if len(cat.Efforts) == 0 || !slices.Contains(cat.Efforts, effectiveEffort) {
					return fmt.Errorf("ctl acp-run: effort %q is not supported by model %q", effectiveEffort, binding.Model)
				}
			}
		}
	} else {
		effectiveEffort = resolveRoleDefaultEffort(&bundle, binding)
	}
	engSpec := bundle.Engines.Engines[binding.Engine]
	prof := bundle.Profiles[binding.BehaviorProfile]
	sid := ulid.Make().String()
	workDir, err := os.Getwd()
	if err != nil {
		return err
	}

	var store *db.Store
	var blobStore *blobs.Store
	dataDir := strings.TrimSpace(bundle.Daemon.DataDir)
	if dataDir == "" {
		dataDir = defaultDataDir()
	}
	if *archive {
		for _, sub := range []string{"db", "blobs"} {
			if merr := os.MkdirAll(filepath.Join(dataDir, sub), 0o700); merr != nil {
				return merr
			}
		}
		blobStore, err = blobs.NewStore(filepath.Join(dataDir, "blobs"))
		if err != nil {
			return err
		}
		store, err = db.Open(context.Background(), coreDBPath(dataDir), blobStore)
		if err != nil {
			return err
		}
		defer func() {
			if cerr := store.Close(); cerr != nil {
				retErr = errors.Join(retErr, cerr)
			}
		}()
	} else {
		blobsDir := filepath.Join(dataDir, "blobs")
		if info, serr := os.Stat(blobsDir); serr == nil && info.IsDir() {
			blobStore, err = blobs.NewStore(blobsDir)
			if err != nil {
				return err
			}
		} else {
			tmpBlobsDir, merr := os.MkdirTemp("", "ace-blobs-*")
			if merr != nil {
				return merr
			}
			defer func() {
				if rerr := os.RemoveAll(tmpBlobsDir); rerr != nil {
					retErr = errors.Join(retErr, rerr)
				}
			}()
			blobStore, err = blobs.NewStore(tmpBlobsDir)
			if err != nil {
				return err
			}
		}
	}

	runDir := bundle.Daemon.RuntimeDir
	if strings.TrimSpace(runDir) == "" {
		runDir = defaultRuntimeDir()
	}
	ephemeralDir, sockPath, err := makeEphemeralIPCSockDir()
	if err != nil {
		return err
	}
	defer func() {
		if rerr := os.RemoveAll(ephemeralDir); rerr != nil {
			retErr = errors.Join(retErr, rerr)
		}
	}()

	stack, err := buildExecutionStack(bundle, bf.configDir, store, blobStore, nil)
	if err != nil {
		return err
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
		defer cancel()
		if serr := stack.execRouter.Shutdown(shutCtx); serr != nil {
			retErr = errors.Join(retErr, serr)
		}
	}()
	defer stack.acpMgr.Shutdown(context.Background())

	ipcLn, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		return err
	}
	ipcMux := http.NewServeMux()
	acp.RegisterIPCRoutes(ipcMux, stack.mcpSrv, stack.acpMgr)
	ipcSrv := &http.Server{Handler: ipcMux, ReadHeaderTimeout: 10 * time.Second}
	ipcErrCh := make(chan error, 1)
	go func() {
		if serr := ipcSrv.Serve(ipcLn); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			ipcErrCh <- serr
		}
	}()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if serr := ipcSrv.Shutdown(shutCtx); serr != nil {
			retErr = errors.Join(retErr, serr)
		}
	}()

	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		return err
	}
	pctx := policy.SessionContext{
		SessionID:              sid,
		WorktreePath:           workDir,
		Mode:                   "act",
		EditStrategyMode:       prof.EditStrategy.Mode,
		BlockShellFileMutation: prof.EditStrategy.BlockShellFileMutation,
	}
	aceBin, xerr := os.Executable()
	if xerr != nil {
		aceBin = "ace-lab"
	}
	loaded, lerr := knowledge.LoadSessionKnowledge(bundle.Daemon.KnowledgeDir, bf.configDir, workDir, knowledge.LoadOptions{OwnerProfileFile: bundle.Daemon.OwnerProfileFile})
	if lerr != nil {
		return fmt.Errorf("ctl acp-run: load session knowledge: %w", lerr)
	}
	if err := stack.acpMgr.BindSessionWithMCP(stack.mcpSrv, acp.SessionConfig{
		SessionID:      sid,
		EngineID:       binding.Engine,
		EngineSpec:     engSpec,
		ModelID:        binding.Model,
		Effort:         effectiveEffort,
		RoleID:         config.RoleID(*role),
		Profile:        prof,
		WorktreePath:   workDir,
		StaticPrefix:   knowledge.BuildKnowledgeStaticPrefix(prof.PromptOverlay.StaticPrefixAddendum, loaded, false),
		KnowledgeRules: loaded.PathGatedRules,
		ACECommand:     aceBin,
		HookBinary:     aceBin,
		IPCSock:        sockPath,
		IPCToken:       tok,
		RuntimeDir:     runDir,
		Mode:           "act",
		PolicyContext:  pctx,
	}); err != nil {
		return err
	}
	stack.mcpSrv.AdvanceTurn(sid, 1)
	defer stack.mcpSrv.UnregisterSession(sid)

	nowUnix := time.Now().Unix()
	if *archive && store != nil {
		if ierr := store.InsertSession(context.Background(), db.SessionRecord{
			ID:                sid,
			Title:             "acp-run:" + *role,
			Source:            "cli",
			TaskKind:          "general",
			Mode:              "act",
			WorktreePath:      workDir,
			RoleID:            *role,
			EngineID:          binding.Engine,
			ModelID:           binding.Model,
			Effort:            effectiveEffort,
			BehaviorProfileID: binding.BehaviorProfile,
			AttentionState:    "running",
			UpdatedAt:         nowUnix,
		}); ierr != nil {
			return ierr
		}
		if _, uerr := store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET turn_count = 1 WHERE id = ?;`, sid,
		); uerr != nil {
			return uerr
		}
		promptSummary, promptBlobSHA, serr := spillSummaryIfLarge(context.Background(), store, blobStore, *prompt, nowUnix)
		if serr != nil {
			return serr
		}
		if _, eerr := store.InsertEvent(context.Background(), db.EventRecord{
			SessionID:         sid,
			TurnSeq:           1,
			Layer:             1,
			Kind:              "user_message",
			SummaryText:       promptSummary,
			PayloadBlobSHA256: promptBlobSHA,
			CreatedAt:         nowUnix,
		}); eerr != nil {
			return eerr
		}
	}

	reanchorVars := map[string]string{
		"project_monograms": "GN",
		"worktree_path":     workDir,
		"target_paths":      "none",
		"gate_names":        "none",
		"remaining_strikes": "3",
	}
	for _, p := range bundle.Daemon.Projects {
		if p.RootPath != "" && (workDir == p.RootPath || strings.HasPrefix(workDir, p.RootPath+string(filepath.Separator))) {
			if strings.TrimSpace(p.Monogram) != "" {
				reanchorVars["project_monograms"] = strings.TrimSpace(p.Monogram)
			}
			break
		}
	}
	if rcfg, rerr := config.LoadProjectRepoConfig(filepath.Join(workDir, ".ace", "project.toml")); rerr == nil && len(rcfg.Gates) > 0 {
		names := make([]string, 0, len(rcfg.Gates))
		for _, g := range rcfg.Gates {
			if n := strings.TrimSpace(g.Name); n != "" {
				names = append(names, n)
			}
		}
		if len(names) > 0 {
			reanchorVars["gate_names"] = strings.Join(names, ", ")
		}
	}

	res, err := stack.acpMgr.RunTurn(context.Background(), acp.TurnRequest{
		SessionID:    sid,
		TurnSeq:      1,
		UserPrompt:   *prompt,
		ReanchorVars: reanchorVars,
	})
	if err != nil {
		select {
		case ierr := <-ipcErrCh:
			return errors.Join(err, ierr)
		default:
			return err
		}
	}

	if *archive && store != nil {
		endUnix := time.Now().Unix()
		assistantSummary, assistantBlobSHA, serr := spillSummaryIfLarge(context.Background(), store, blobStore, res.AssistantText, endUnix)
		if serr != nil {
			return serr
		}
		if _, eerr := store.InsertEvent(context.Background(), db.EventRecord{
			SessionID:         sid,
			TurnSeq:           1,
			Layer:             1,
			Kind:              "assistant_message",
			SummaryText:       assistantSummary,
			PayloadBlobSHA256: assistantBlobSHA,
			CreatedAt:         endUnix,
		}); eerr != nil {
			return eerr
		}
		if _, uerr := store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'archived', updated_at = ? WHERE id = ?;`,
			endUnix, sid,
		); uerr != nil {
			return uerr
		}
	}

	out, merr := json.Marshal(map[string]any{
		"session_id": sid,
		"role":       *role,
		"archived":   *archive,
		"text":       res.AssistantText,
	})
	if merr != nil {
		return merr
	}
	_, werr := stdout.Write(append(out, '\n'))
	return werr
}

func makeEphemeralIPCSockDir() (string, string, error) {
	dir, err := os.MkdirTemp("", "ace-ipc-*")
	if err != nil {
		return "", "", err
	}
	sockPath := filepath.Join(dir, "ipc.sock")
	if len(sockPath) <= mcp.MaxUnixSocketPathLen {
		return dir, sockPath, nil
	}
	if rerr := os.RemoveAll(dir); rerr != nil {
		return "", "", rerr
	}
	dir, err = os.MkdirTemp("/tmp", "ace-ipc-*")
	if err != nil {
		return "", "", err
	}
	sockPath = filepath.Join(dir, "ipc.sock")
	if len(sockPath) > mcp.MaxUnixSocketPathLen {
		if rerr := os.RemoveAll(dir); rerr != nil {
			return "", "", rerr
		}
		return "", "", fmt.Errorf("ephemeral IPC socket path %q exceeds %d bytes", sockPath, mcp.MaxUnixSocketPathLen)
	}
	return dir, sockPath, nil
}

func spillSummaryIfLarge(ctx context.Context, store *db.Store, blobStore *blobs.Store, text string, nowUnix int64) (string, *string, error) {
	if len(text) <= db.MaxEventSummaryBytes {
		return text, nil, nil
	}
	var blobSHA *string
	if blobStore != nil {
		rec, err := blobStore.PutBytes(ctx, []byte(text), "text/plain")
		if err != nil {
			return "", nil, fmt.Errorf("spill event text to CAS: %w", err)
		}
		if store != nil {
			if err := store.RecordAttachment(ctx, rec, nowUnix); err != nil {
				return "", nil, fmt.Errorf("record event spill attachment: %w", err)
			}
		}
		sha := rec.SHA256
		blobSHA = &sha
	}
	return procutil.TruncateUTF8Bytes(text, db.MaxEventSummaryBytes), blobSHA, nil
}

func awaitSessionIdle(baseURL, sessionID string, timeout time.Duration, authToken string) error {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		raw, err := doJSONRequest(http.MethodGet, baseURL+"/api/v1/sessions/"+url.PathEscape(sessionID), nil, authToken)
		if err != nil {
			return err
		}
		var detail struct {
			Session struct {
				AttentionState string `json:"attention_state"`
			} `json:"session"`
		}
		if jerr := json.Unmarshal(raw, &detail); jerr != nil {
			return jerr
		}
		st := detail.Session.AttentionState
		if st != "running" && st != "waiting_exec" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("ctl acp-run: timed out waiting for session %s to finish (state=%s)", sessionID, st)
		}
		<-ticker.C
	}
}
