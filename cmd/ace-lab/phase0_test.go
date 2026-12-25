package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/server"
)

func TestPhase0DaemonAuthTokenFileFailClosed(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

	cfgDir := filepath.Join(tmp, "conf")
	dataDir := filepath.Join(tmp, "data-dir")
	var outBuf, errBuf bytes.Buffer
	if err := cmdInit([]string{"--config-dir", cfgDir, "--data-dir", dataDir}, &outBuf); err != nil {
		t.Fatalf("cmdInit: %v", err)
	}

	// 1. Missing --auth-token-file must fail closed immediately.
	missingTok := filepath.Join(tmp, "does-not-exist.token")
	if err := cmdDaemon([]string{
		"--config-dir", cfgDir,
		"--data-dir", dataDir,
		"--runtime-dir", filepath.Join(tmp, "run1"),
		"--auth-token-file", missingTok,
	}, &outBuf, &errBuf); err == nil {
		t.Fatal("expected cmdDaemon to fail closed on missing auth_token_file")
	}

	// 2. Empty/whitespace-only --auth-token-file must fail closed immediately.
	emptyTok := filepath.Join(tmp, "empty.token")
	if err := os.WriteFile(emptyTok, []byte("   \n\t "), 0o600); err != nil {
		t.Fatalf("write empty.token: %v", err)
	}
	if err := cmdDaemon([]string{
		"--config-dir", cfgDir,
		"--data-dir", dataDir,
		"--runtime-dir", filepath.Join(tmp, "run2"),
		"--auth-token-file", emptyTok,
	}, &outBuf, &errBuf); err == nil {
		t.Fatal("expected cmdDaemon to fail closed on empty auth_token_file")
	}
}

func TestPhase0CtlAutoAuthAndGCOnlineAndOffline(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

	const token = "ctl-auto-auth-token-123"
	tokFile := filepath.Join(tmp, "auth.token")
	if err := os.WriteFile(tokFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatalf("write auth.token: %v", err)
	}
	cfgDir := filepath.Join(tmp, "conf")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir cfgDir: %v", err)
	}
	dataDir := filepath.Join(tmp, "srv-data")
	cfgTOML := "listen_addr = \"127.0.0.1:8790\"\n" +
		"data_dir = " + `"` + dataDir + `"` + "\n" +
		"auth_token_file = " + `"` + tokFile + `"` + "\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgTOML), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})

	agedRec, err := blobStore.PutBytes(ctx, []byte("aged-online-gc-blob"), "text/plain")
	if err != nil {
		t.Fatalf("PutBytes: %v", err)
	}
	oldTS := time.Now().Unix() - db.DefaultBlobGCGraceSec - 60
	if err := store.RecordAttachment(ctx, agedRec, oldTS); err != nil {
		t.Fatalf("RecordAttachment: %v", err)
	}

	srv, err := server.New(server.Options{
		Bundle:    config.Bundle{Daemon: config.DaemonConfig{DataDir: dataDir, RuntimeDir: filepath.Join(tmp, "run")}},
		Store:     store,
		Blobs:     blobStore,
		Bus:       notify.NewEventBus(32),
		AuthToken: token,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := srv.Shutdown(shutCtx); serr != nil {
			t.Errorf("srv.Shutdown: %v", serr)
		}
	})

	// 1. ace-ctl status without auth fails with 401.
	var out bytes.Buffer
	if err := ctlStatus([]string{"--addr", ts.URL}, &out); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 without auth, got err=%v", err)
	}

	// 2. ace-ctl status --config-dir auto-reads auth_token_file and succeeds!
	out.Reset()
	if err := ctlStatus([]string{"--addr", ts.URL, "--config-dir", cfgDir}, &out); err != nil {
		t.Fatalf("ctlStatus auto-auth: %v", err)
	}
	if !strings.Contains(out.String(), `"latest_seq"`) {
		t.Fatalf("unexpected ctlStatus output: %s", out.String())
	}

	// 3. ace-ctl gc --config-dir --addr authenticates and runs POST /api/v1/ops/gc.
	out.Reset()
	if err := ctlGC([]string{"--addr", ts.URL, "--config-dir", cfgDir}, &out); err != nil {
		t.Fatalf("ctlGC online: %v", err)
	}
	var gcRes struct {
		BlobsDeleted int  `json:"blobs_deleted"`
		FTSRebuilt   bool `json:"fts_rebuilt"`
	}
	if jerr := json.Unmarshal(out.Bytes(), &gcRes); jerr != nil {
		t.Fatalf("unmarshal ctlGC output %q: %v", out.String(), jerr)
	}
	if gcRes.BlobsDeleted != 1 || !gcRes.FTSRebuilt {
		t.Fatalf("unexpected online gc result: %+v", gcRes)
	}

	// 4. Offline ace-ctl gc --data-dir deletes aged unreferenced blobs + rebuilds FTS5.
	offData := filepath.Join(tmp, "offline-data")
	offBlobs, err := blobs.NewStore(filepath.Join(offData, "blobs"))
	if err != nil {
		t.Fatalf("offline blobs: %v", err)
	}
	offStore, err := db.Open(ctx, filepath.Join(offData, "db", "core.db"), offBlobs)
	if err != nil {
		t.Fatalf("offline db.Open: %v", err)
	}
	offRec, err := offBlobs.PutBytes(ctx, []byte("aged-offline-gc-blob"), "text/plain")
	if err != nil {
		t.Fatalf("offline PutBytes: %v", err)
	}
	if err := offStore.RecordAttachment(ctx, offRec, oldTS); err != nil {
		t.Fatalf("offline RecordAttachment: %v", err)
	}
	if cerr := offStore.Close(); cerr != nil {
		t.Fatalf("offline store.Close: %v", cerr)
	}

	out.Reset()
	if err := ctlGC([]string{"--data-dir", offData}, &out); err != nil {
		t.Fatalf("ctlGC offline: %v", err)
	}
	var offRes struct {
		BlobsDeleted int  `json:"blobs_deleted"`
		FTSRebuilt   bool `json:"fts_rebuilt"`
	}
	if jerr := json.Unmarshal(out.Bytes(), &offRes); jerr != nil {
		t.Fatalf("unmarshal offline ctlGC output %q: %v", out.String(), jerr)
	}
	if offRes.BlobsDeleted != 1 || !offRes.FTSRebuilt {
		t.Fatalf("unexpected offline gc result: %+v", offRes)
	}
	if _, serr := offBlobs.Get(offRec.StorageRelPath, offRec.Compression); serr == nil {
		t.Fatal("aged offline blob should have been deleted")
	}
}

func TestPhase0AttodaoProfileCheckConfigStandaloneAndWithPlugins(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("abs repoRoot: %v", err)
	}
	profileDir := filepath.Join(repoRoot, "profiles", "attodao")
	baseModelsDir := filepath.Join(repoRoot, "examples", "models")
	extPluginsDir := filepath.Join(profileDir, "ext-plugins")

	// 1. Standalone profiles/attodao passes check-config.
	var out, errOut bytes.Buffer
	if err := cmdCheckConfig([]string{"--config-dir", profileDir, "--base-models-dir", baseModelsDir}, &out, &errOut); err != nil {
		t.Fatalf("check-config standalone failed: %v\nstderr: %s", err, errOut.String())
	}
	if !strings.Contains(out.String(), "OK:") {
		t.Fatalf("unexpected check-config standalone output: %s", out.String())
	}

	// 2. profiles/attodao + --plugin-dir ext-plugins passes check-config.
	out.Reset()
	errOut.Reset()
	if err := cmdCheckConfig([]string{"--config-dir", profileDir, "--base-models-dir", baseModelsDir, "--plugin-dir", extPluginsDir}, &out, &errOut); err != nil {
		t.Fatalf("check-config with ext-plugins failed: %v\nstderr: %s", err, errOut.String())
	}
	if !strings.Contains(out.String(), "4 plugin(s)") {
		t.Fatalf("expected 4 plugins loaded, got: %s", out.String())
	}

	// 3. Verify strata helper scripts exist and are executable.
	for _, scriptName := range []string{"ensure-strata.sh", "plamo-bridge.sh"} {
		sp := filepath.Join(extPluginsDir, "strata", "scripts", scriptName)
		info, serr := os.Stat(sp)
		if serr != nil {
			t.Fatalf("stat %s: %v", sp, serr)
		}
		if info.Mode()&0o111 == 0 {
			t.Fatalf("script %s is not executable (mode %v)", sp, info.Mode())
		}
	}
}
