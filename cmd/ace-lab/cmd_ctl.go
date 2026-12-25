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
	"sort"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/mcp"
)

func ctlCommands() []cliCommand {
	return []cliCommand{
		{
			Name:    "status",
			Summary: "Query /api/v1/bootstrap from a running daemon",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return ctlStatus(args, stdout)
			},
		},
		{
			Name:    "acp-run",
			Summary: "Run a one-shot ACP turn locally or against a daemon",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return ctlACPRun(args, stdout)
			},
		},
		{
			Name:    "flow",
			Summary: "Manage flow runs (list|run|ack|steer)",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return ctlFlow(args, stdout)
			},
		},
		{
			Name:    "fts",
			Summary: "Rebuild FTS5 indexes",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return ctlFTS(args, stdout)
			},
		},
		{
			Name:    "engine-audit",
			Summary: "Audit engine passthrough capabilities against behavior profiles",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return ctlEngineAudit(args, stdout)
			},
		},
		{
			Name:    "mcp-stdio",
			Summary: "Proxy MCP stdio framing to daemon Unix IPC socket",
			Run: func(args []string, stdin io.Reader, stdout, _ io.Writer) error {
				return ctlMCPStdio(args, stdin, stdout)
			},
		},
		{
			Name:    "pre-tool-use-hook",
			Summary: "Evaluate PreToolUse hook payload via IPC",
			Run: func(_ []string, stdin io.Reader, stdout, _ io.Writer) error {
				return acp.RunPreToolUseHook(context.Background(), stdin, stdout, "", "", "", false)
			},
		},
		{
			Name:    "pre-invocation-hook",
			Summary: "Inject mid-turn steer messages before invocation",
			Run: func(_ []string, stdin io.Reader, stdout, _ io.Writer) error {
				return acp.RunPreInvocationHook(context.Background(), stdin, stdout, "")
			},
		},
	}
}

func cmdCtl(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("ctl requires a subcommand: status, acp-run, flow, fts, engine-audit, mcp-stdio, pre-tool-use-hook, pre-invocation-hook")
	}
	sub := args[0]
	rest := args[1:]
	if sub == "-h" || sub == "--help" || sub == "help" {
		if _, err := fmt.Fprintln(stdout, "Usage: ace-ctl <status|acp-run|flow|fts rebuild|engine-audit|mcp-stdio|pre-tool-use-hook|pre-invocation-hook>"); err != nil {
			return err
		}
		return nil
	}
	found, err := dispatchCommand(ctlCommands(), sub, rest, stdin, stdout, stderr)
	if !found {
		return fmt.Errorf("unknown ctl subcommand %q (stderr hint: see ace-ctl --help)", sub)
	}
	return err
}

func ctlStatus(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("ctl status", flag.ContinueOnError)
	addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(strings.TrimRight(*addr, "/") + "/api/v1/bootstrap")
	if err != nil {
		return fmt.Errorf("ctl status: %w", err)
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		return errors.Join(rerr, cerr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ctl status: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if _, err := stdout.Write(append(bytes.TrimRight(body, "\n"), '\n')); err != nil {
		return err
	}
	return nil
}

func ctlFlowCommands() []cliCommand {
	return []cliCommand{
		{
			Name: "list",
			Run: func(rest []string, _ io.Reader, stdout, _ io.Writer) error {
				fs := flag.NewFlagSet("ctl flow list", flag.ContinueOnError)
				addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
				if err := fs.Parse(rest); err != nil {
					return err
				}
				raw, err := doJSONRequest(http.MethodGet, strings.TrimRight(*addr, "/")+"/api/v1/flows", nil)
				if err != nil {
					return err
				}
				_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
				return werr
			},
		},
		{
			Name: "run",
			Run: func(rest []string, _ io.Reader, stdout, _ io.Writer) error {
				fs := flag.NewFlagSet("ctl flow run", flag.ContinueOnError)
				addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
				specFile := fs.String("file", "", "path to flow run JSON specification")
				if err := fs.Parse(rest); err != nil {
					return err
				}
				if strings.TrimSpace(*specFile) == "" {
					return errors.New("ctl flow run requires --file")
				}
				data, err := os.ReadFile(*specFile)
				if err != nil {
					return err
				}
				var payload any
				if jerr := json.Unmarshal(data, &payload); jerr != nil {
					return jerr
				}
				if m, ok := payload.(map[string]any); ok {
					if _, hasStart := m["start"]; !hasStart {
						m["start"] = true
					}
				}
				raw, err := doJSONRequest(http.MethodPost, strings.TrimRight(*addr, "/")+"/api/v1/flows", payload)
				if err != nil {
					return err
				}
				_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
				return werr
			},
		},
		{
			Name: "ack",
			Run: func(rest []string, _ io.Reader, stdout, _ io.Writer) error {
				fs := flag.NewFlagSet("ctl flow ack", flag.ContinueOnError)
				addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
				runID := fs.String("run", "", "flow run ID")
				nodeID := fs.String("node", "", "flow node ID")
				if err := fs.Parse(rest); err != nil {
					return err
				}
				if *runID == "" || *nodeID == "" {
					return errors.New("ctl flow ack requires --run and --node")
				}
				raw, err := doJSONRequest(http.MethodPost, fmt.Sprintf("%s/api/v1/flows/%s/nodes/%s/ack", strings.TrimRight(*addr, "/"), url.PathEscape(*runID), url.PathEscape(*nodeID)), map[string]any{})
				if err != nil {
					return err
				}
				_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
				return werr
			},
		},
		{
			Name: "steer",
			Run: func(rest []string, _ io.Reader, stdout, _ io.Writer) error {
				fs := flag.NewFlagSet("ctl flow steer", flag.ContinueOnError)
				addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
				runID := fs.String("run", "", "flow run ID")
				nodeID := fs.String("node", "", "flow node ID")
				action := fs.String("action", "steer", "action: steer|retry|skip|cancel")
				text := fs.String("text", "", "steer message text")
				if err := fs.Parse(rest); err != nil {
					return err
				}
				if *runID == "" || *nodeID == "" {
					return errors.New("ctl flow steer requires --run and --node")
				}
				raw, err := doJSONRequest(http.MethodPost, fmt.Sprintf("%s/api/v1/flows/%s/nodes/%s/steer", strings.TrimRight(*addr, "/"), url.PathEscape(*runID), url.PathEscape(*nodeID)), map[string]any{
					"action": *action,
					"text":   *text,
				})
				if err != nil {
					return err
				}
				_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
				return werr
			},
		},
	}
}

func ctlFlow(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("ctl flow requires a subcommand: run, list, ack, steer")
	}
	found, err := dispatchCommand(ctlFlowCommands(), args[0], args[1:], nil, stdout, io.Discard)
	if !found {
		return fmt.Errorf("unknown ctl flow subcommand %q", args[0])
	}
	return err
}

func ctlFTS(args []string, stdout io.Writer) (retErr error) {
	if len(args) == 0 || args[0] != "rebuild" {
		return errors.New("usage: ace-ctl fts rebuild [--data-dir <dir>]")
	}
	fs := flag.NewFlagSet("ctl fts rebuild", flag.ContinueOnError)
	configDir := fs.String("config-dir", "", "optional config directory")
	dataDir := fs.String("data-dir", "", "optional data directory")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	resolvedData := strings.TrimSpace(*dataDir)
	if resolvedData == "" && strings.TrimSpace(*configDir) != "" {
		if dcfg, err := config.LoadDaemonConfig(filepath.Join(*configDir, "config.toml")); err == nil {
			resolvedData = dcfg.DataDir
		}
	}
	if resolvedData == "" {
		resolvedData = defaultDataDir()
	}
	blobStore, err := blobs.NewStore(filepath.Join(resolvedData, "blobs"))
	if err != nil {
		return err
	}
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(resolvedData, "db", "core.db"), blobStore)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()
	if err := store.RebuildFTS(ctx); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "FTS5 rebuilt at %s\n", filepath.Join(resolvedData, "db", "core.db"))
	return err
}

func ctlEngineAudit(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("ctl engine-audit", flag.ContinueOnError)
	var bf bundleFlags
	bf.register(fs, defaultConfigDir())
	if err := fs.Parse(args); err != nil {
		return err
	}
	bundle, err := bf.load()
	if err != nil {
		return err
	}
	reports := make(map[string]acp.EngineAuditReport)
	for _, role := range config.AllRequiredRoles {
		b := bundle.Routing.Roles[role]
		eng := bundle.Engines.Engines[b.Engine]
		prof := bundle.Profiles[b.BehaviorProfile]
		reports[string(role)] = acp.AuditEnginePassthrough(eng, prof)
	}
	for name, b := range bundle.Routing.OptionalProfiles {
		eng := bundle.Engines.Engines[b.Engine]
		prof := bundle.Profiles[b.BehaviorProfile]
		reports["optional:"+name] = acp.AuditEnginePassthrough(eng, prof)
	}
	data, merr := json.MarshalIndent(reports, "", "  ")
	if merr != nil {
		return merr
	}
	if _, err = stdout.Write(append(data, '\n')); err != nil {
		return err
	}
	var failed []string
	for name, rep := range reports {
		if !rep.Passed {
			failed = append(failed, name)
		}
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		return fmt.Errorf("engine-audit failed for: %s", strings.Join(failed, ", "))
	}
	return nil
}

func ctlMCPStdio(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("ctl mcp-stdio", flag.ContinueOnError)
	sessionID := fs.String("session", os.Getenv("ACE_LAB_SESSION_ID"), "session ID")
	sockPath := fs.String("sock", os.Getenv("ACE_LAB_IPC_SOCK"), "Unix IPC socket path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*sockPath) == "" {
		*sockPath = filepath.Join(defaultRuntimeDir(), "ipc.sock")
	}
	token := os.Getenv("ACE_LAB_IPC_TOKEN")
	return mcp.ProxyStdioToUnixIPC(context.Background(), *sockPath, *sessionID, token, stdin, stdout)
}

func doJSONRequest(method, url string, payload any) ([]byte, error) {
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, bodyReader)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		return nil, errors.Join(rerr, cerr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}
