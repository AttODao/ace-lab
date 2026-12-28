package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// RPCRequest is a JSON-RPC 2.0 request accepted by the built-in "ace" MCP server.
type RPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// RPCError represents a JSON-RPC 2.0 protocol error.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// RPCResponse is a JSON-RPC 2.0 response returned by the built-in "ace" MCP server.
type RPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// NewIPCHandler returns an http.Handler serving authenticated POST /internal/ipc/mcp requests.
func (s *Server) NewIPCHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/ipc/mcp", s.handleIPCMCP)
	return mux
}

// ExtractIPCSessionID extracts the IPC session ID from X-Ace-Session-ID, query "session",
// and query "session_id" (trimmed). If two or more distinct non-empty values are present,
// it returns ("", true). Otherwise it returns the single value (or "", false).
func ExtractIPCSessionID(r *http.Request) (sessionID string, conflict bool) {
	if r == nil {
		return "", false
	}
	var cands []string
	cands = append(cands, r.Header.Values("X-Ace-Session-ID")...)
	if r.URL != nil {
		q := r.URL.Query()
		cands = append(cands, q["session"]...)
		cands = append(cands, q["session_id"]...)
	}
	for _, raw := range cands {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if sessionID == "" {
			sessionID = v
		} else if sessionID != v {
			return "", true
		}
	}
	return sessionID, false
}

func (s *Server) handleIPCMCP(w http.ResponseWriter, r *http.Request) {
	sessionID, conflict := ExtractIPCSessionID(r)
	if conflict {
		writeJSONError(w, http.StatusForbidden, "forbidden", "conflicting session identifiers")
		return
	}
	if status := s.Authenticate(sessionID, r.Header.Get("Authorization")); status != 0 {
		code := "unauthorized"
		if status == http.StatusForbidden {
			code = "forbidden"
		}
		writeJSONError(w, status, code, "missing or invalid IPC session bearer token")
		return
	}
	if sessionID == "" {
		writeJSONError(w, http.StatusForbidden, "forbidden", "missing session id")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxIPCBodyBytes)
	var req RPCRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "IPC request body exceeds limit")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON-RPC request: "+err.Error())
		return
	}
	resp, hasResp := s.HandleRPCMessage(r.Context(), sessionID, req)
	if !hasResp {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		return
	}
}

// ListenUnixIPC creates a mode-0600 Unix domain socket at sockPath enforcing SUN_LEN <= 104.
func ListenUnixIPC(sockPath string) (net.Listener, error) {
	if strings.TrimSpace(sockPath) == "" || strings.ContainsRune(sockPath, 0) {
		return nil, errors.New("mcp: invalid unix socket path")
	}
	if len(sockPath) > MaxUnixSocketPathLen {
		return nil, fmt.Errorf("mcp: unix socket path length %d exceeds SUN_LEN safety limit %d", len(sockPath), MaxUnixSocketPathLen)
	}
	dir := filepath.Dir(sockPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("mcp: mkdir unix socket dir: %w", err)
	}
	if info, err := os.Lstat(sockPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("mcp: refusing to remove non-socket file %q", sockPath)
		}
		if rerr := os.Remove(sockPath); rerr != nil {
			return nil, fmt.Errorf("mcp: remove stale socket %q: %w", sockPath, rerr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("mcp: stat socket %q: %w", sockPath, err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("mcp: listen unix %q: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		cerr := ln.Close()
		rerr := os.Remove(sockPath)
		return nil, errors.Join(fmt.Errorf("mcp: chmod 0600 socket %q: %w", sockPath, err), cerr, rerr)
	}
	return ln, nil
}

// ServeStdio serves newline-delimited JSON-RPC 2.0 frames directly over r/w for sessionID.
// JSON-RPC notifications produce no output frame.
func (s *Server) ServeStdio(ctx context.Context, sessionID string, r io.Reader, w io.Writer) error {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var req RPCRequest
			if jerr := json.Unmarshal(bytes.TrimSpace(line), &req); jerr != nil {
				errResp := RPCResponse{
					JSONRPC: "2.0",
					Error:   &RPCError{Code: -32700, Message: "parse error: " + jerr.Error()},
				}
				if werr := writeJSONLine(w, errResp); werr != nil {
					return werr
				}
			} else {
				resp, hasResp := s.HandleRPCMessage(ctx, sessionID, req)
				if hasResp {
					if werr := writeJSONLine(w, resp); werr != nil {
						return werr
					}
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("mcp: read stdio frame: %w", err)
		}
	}
}

func writeJSONLine(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("mcp: marshal frame: %w", err)
	}
	data = append(data, '\n')
	if _, err := w.Write(data); err != nil {
		return fmt.Errorf("mcp: write stdio frame: %w", err)
	}
	return nil
}

const maxProxyConcurrency = 16

// ProxyStdioToUnixIPC bridges newline-delimited MCP stdio frames to POST /internal/ipc/mcp
// over the Unix domain socket at sockPath, dispatching requests concurrently (bounded) so slow
// calls do not head-of-line block other frames, suppressing output for HTTP 204 notifications,
// and returning JSON-RPC 2.0 error frames (-32000) instead of terminating on HTTP >= 400 responses.
func ProxyStdioToUnixIPC(ctx context.Context, sockPath, sessionID, bearerToken string, r io.Reader, w io.Writer) error {
	if strings.TrimSpace(sockPath) == "" || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(bearerToken) == "" {
		return errors.New("mcp: sockPath, sessionID, and bearerToken are required")
	}
	if len(sockPath) > MaxUnixSocketPathLen {
		return fmt.Errorf("mcp: unix socket path length %d exceeds SUN_LEN safety limit %d", len(sockPath), MaxUnixSocketPathLen)
	}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(dctx, "unix", sockPath)
			},
		},
	}
	defer client.CloseIdleConnections()

	proxyCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var writeMu sync.Mutex
	var errMu sync.Mutex
	var firstErr error
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		errMu.Unlock()
	}
	getErr := func() error {
		errMu.Lock()
		defer errMu.Unlock()
		return firstErr
	}
	writeFrame := func(raw []byte) error {
		trimmed := bytes.TrimRight(raw, "\r\n")
		out := make([]byte, len(trimmed)+1)
		copy(out, trimmed)
		out[len(trimmed)] = '\n'
		writeMu.Lock()
		_, werr := w.Write(out)
		writeMu.Unlock()
		if werr != nil {
			return fmt.Errorf("mcp: write proxied response: %w", werr)
		}
		return nil
	}
	writeRPCError := func(payload []byte, code int, msg string) error {
		var env struct {
			ID json.RawMessage `json:"id"`
		}
		if jerr := json.Unmarshal(payload, &env); jerr != nil {
			return nil
		}
		if len(bytes.TrimSpace(env.ID)) == 0 {
			return nil
		}
		frame, merr := json.Marshal(RPCResponse{
			JSONRPC: "2.0",
			ID:      env.ID,
			Error:   &RPCError{Code: code, Message: msg},
		})
		if merr != nil {
			return fmt.Errorf("mcp: marshal proxy error response: %w", merr)
		}
		return writeFrame(frame)
	}

	sem := make(chan struct{}, maxProxyConcurrency)
	var wg sync.WaitGroup

	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		payload := bytes.TrimSpace(line)
		if len(payload) > 0 {
			select {
			case sem <- struct{}{}:
			case <-proxyCtx.Done():
				wg.Wait()
				if ferr := getErr(); ferr != nil {
					return ferr
				}
				return proxyCtx.Err()
			}
			frameCopy := append([]byte(nil), payload...)
			wg.Add(1)
			go func(reqPayload []byte) {
				defer wg.Done()
				defer func() { <-sem }()

				req, rerr := http.NewRequestWithContext(proxyCtx, http.MethodPost, "http://unix/internal/ipc/mcp", bytes.NewReader(reqPayload))
				if rerr != nil {
					recordErr(fmt.Errorf("mcp: build ipc request: %w", rerr))
					return
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+bearerToken)
				req.Header.Set("X-Ace-Session-ID", sessionID)

				resp, derr := client.Do(req)
				if derr != nil {
					if proxyCtx.Err() != nil {
						return
					}
					recordErr(fmt.Errorf("mcp: ipc request failed: %w", derr))
					return
				}
				body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
				closeErr := resp.Body.Close()
				if readErr != nil {
					recordErr(errors.Join(fmt.Errorf("mcp: read ipc response: %w", readErr), closeErr))
					return
				}
				if closeErr != nil {
					recordErr(fmt.Errorf("mcp: close ipc response: %w", closeErr))
					return
				}
				if resp.StatusCode == http.StatusNoContent {
					// JSON-RPC notification acknowledged with no response frame.
					return
				}
				if resp.StatusCode >= 400 {
					msg := fmt.Sprintf("ipc HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
					if werr := writeRPCError(reqPayload, -32000, msg); werr != nil {
						recordErr(werr)
					}
					return
				}
				if werr := writeFrame(body); werr != nil {
					recordErr(werr)
				}
			}(frameCopy)
		}
		if errors.Is(err, io.EOF) {
			wg.Wait()
			return getErr()
		}
		if err != nil {
			cancel()
			wg.Wait()
			if ferr := getErr(); ferr != nil {
				return ferr
			}
			return fmt.Errorf("mcp: read stdio input: %w", err)
		}
	}
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": msg,
		},
	}); err != nil {
		return
	}
}

// HandleRPC processes a single JSON-RPC 2.0 request for an already-authenticated session.
func (s *Server) HandleRPC(ctx context.Context, sessionID string, req RPCRequest) RPCResponse {
	resp, _ := s.HandleRPCMessage(ctx, sessionID, req)
	return resp
}

// HandleRPCMessage processes a single JSON-RPC 2.0 request or notification.
// It returns hasResp == false for valid JSON-RPC 2.0 notifications (len(req.ID) == 0).
func (s *Server) HandleRPCMessage(ctx context.Context, sessionID string, req RPCRequest) (RPCResponse, bool) {
	if req.JSONRPC != "2.0" {
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &RPCError{Code: -32600, Message: "invalid jsonrpc version; must be \"2.0\""},
		}, true
	}
	isNotification := len(bytes.TrimSpace(req.ID)) == 0
	if isNotification {
		return RPCResponse{}, false
	}
	rs := s.lookup(sessionID)
	if rs == nil {
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &RPCError{Code: -32001, Message: "unknown session"},
		}, true
	}

	switch req.Method {
	case "initialize":
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "ace", "version": "0.1.0"},
			},
		}, true
	case "ping":
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}, true
	case "tools/list":
		rs.state.mu.Lock()
		prof := rs.state.Profile
		rs.state.mu.Unlock()
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": s.ListTools(prof)},
		}, true
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return RPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &RPCError{Code: -32602, Message: "invalid tools/call params: " + err.Error()},
			}, true
		}
		res := s.callTool(ctx, rs.state, params.Name, params.Arguments)
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  res,
		}, true
	default:
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &RPCError{Code: -32601, Message: fmt.Sprintf("method %q not found", req.Method)},
		}, true
	}
}
