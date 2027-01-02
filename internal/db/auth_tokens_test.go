package db

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
)

func TestSchemaV15MigrationIdempotencyAndIndexes(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	dbPath := filepath.Join(base, "core.db")
	blobStore, err := blobs.NewStore(filepath.Join(base, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	clk := config.NewFakeClock(time.Unix(1700000000, 0))
	store, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}

	if CurrentSchemaVersion < 15 {
		t.Fatalf("CurrentSchemaVersion = %d, want >= 15", CurrentSchemaVersion)
	}
	var maxVer, migCount, v15Count int
	if err := store.Reader().QueryRowContext(ctx, `SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&maxVer, &migCount); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 15;`).Scan(&v15Count); err != nil {
		t.Fatalf("query v15 count: %v", err)
	}
	if maxVer != CurrentSchemaVersion || migCount != CurrentSchemaVersion || v15Count != 1 {
		t.Fatalf("schema_migrations = (max=%d, count=%d, v15=%d), want (%d, %d, 1)", maxVer, migCount, v15Count, CurrentSchemaVersion, CurrentSchemaVersion)
	}

	for _, idx := range []string{"idx_api_tokens_hash_revoked", "idx_share_links_session_id"} {
		var name string
		if err := store.Reader().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?;`, idx).Scan(&name); err != nil {
			t.Fatalf("expected index %s to exist: %v", idx, err)
		}
	}

	// Simulate idempotent replay of migration v15 by deleting the v15 marker and reopening.
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 15;`); err != nil {
		t.Fatalf("delete v15 marker: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	reopened, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("reopen idempotent v15: %v", err)
	}
	defer func() {
		if cerr := reopened.Close(); cerr != nil {
			t.Errorf("reopened.Close: %v", cerr)
		}
	}()
	if err := reopened.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 15;`).Scan(&v15Count); err != nil {
		t.Fatalf("reopened v15 count: %v", err)
	}
	if v15Count != 1 {
		t.Fatalf("reopened v15 count = %d, want 1", v15Count)
	}
}

func TestAPITokensCRUDAndValidation(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	// Negative / S9 validation: invalid inputs must fail and leave 0 rows in api_tokens.
	for _, bad := range []APITokenRecord{
		{Name: "", TokenHash: "h1", Scopes: []string{"session:read"}},
		{Name: "no-hash", TokenHash: "", Scopes: []string{"session:read"}},
		{Name: "no-scopes", TokenHash: "h2", Scopes: nil},
		{Name: "blank-scope", TokenHash: "h3", Scopes: []string{"  "}},
	} {
		if _, err := store.CreateAPIToken(ctx, bad); !errors.Is(err, ErrInvalidAPIToken) {
			t.Fatalf("CreateAPIToken(%+v) err = %v, want ErrInvalidAPIToken", bad, err)
		}
	}
	list, err := store.ListAPITokens(ctx)
	if err != nil {
		t.Fatalf("ListAPITokens after invalid attempts: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("S9 violation: invalid CreateAPIToken calls wrote %d rows, want 0", len(list))
	}

	// Positive create with deduplicated scopes, optional session_id & expires_at.
	exp := clk.Now().Unix() + 3600
	sid := "sess-1"
	rec1, err := store.CreateAPIToken(ctx, APITokenRecord{
		Name:      "mobile-viewer",
		TokenHash: "sha256-hash-1",
		Scopes:    []string{"session:read", "session:unlock", "session:read"},
		SessionID: &sid,
		ExpiresAt: &exp,
	})
	if err != nil {
		t.Fatalf("CreateAPIToken rec1: %v", err)
	}
	if rec1.ID == "" || rec1.CreatedAt != 1700000000 {
		t.Fatalf("unexpected rec1 metadata: %+v", rec1)
	}
	if !slices.Equal(rec1.Scopes, []string{"session:read", "session:unlock"}) {
		t.Fatalf("rec1.Scopes = %v, want [session:read session:unlock]", rec1.Scopes)
	}

	// Duplicate token_hash rejected by UNIQUE constraint without mutating row count.
	if _, err := store.CreateAPIToken(ctx, APITokenRecord{
		Name:      "dup-hash",
		TokenHash: "sha256-hash-1",
		Scopes:    []string{"session:read"},
	}); err == nil {
		t.Fatal("expected UNIQUE violation on duplicate token_hash")
	}

	// Lookup by hash + JSON redaction check (TokenHash must never serialize).
	got, found, err := store.LookupAPITokenByHash(ctx, "sha256-hash-1")
	if err != nil || !found {
		t.Fatalf("LookupAPITokenByHash found=%v err=%v", found, err)
	}
	if got.ID != rec1.ID || got.SessionID == nil || *got.SessionID != "sess-1" || got.ExpiresAt == nil || *got.ExpiresAt != exp {
		t.Fatalf("LookupAPITokenByHash mismatch: %+v", got)
	}
	rawJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal APITokenRecord: %v", err)
	}
	if strings.Contains(string(rawJSON), "sha256-hash-1") {
		t.Fatalf("APITokenRecord JSON leaked token_hash: %s", string(rawJSON))
	}

	// TouchAPITokenLastUsed + RevokeAPIToken idempotency + not-found sentinel.
	clk.Advance(45 * time.Second)
	if err := store.TouchAPITokenLastUsed(ctx, rec1.ID, clk.Now().Unix()); err != nil {
		t.Fatalf("TouchAPITokenLastUsed: %v", err)
	}
	if err := store.TouchAPITokenLastUsed(ctx, "nonexistent", clk.Now().Unix()); !errors.Is(err, ErrAPITokenNotFound) {
		t.Fatalf("TouchAPITokenLastUsed unknown err = %v, want ErrAPITokenNotFound", err)
	}

	clk.Advance(15 * time.Second)
	revokedAt1 := clk.Now().Unix()
	if err := store.RevokeAPIToken(ctx, rec1.ID); err != nil {
		t.Fatalf("RevokeAPIToken: %v", err)
	}
	clk.Advance(60 * time.Second)
	if err := store.RevokeAPIToken(ctx, rec1.ID); err != nil {
		t.Fatalf("RevokeAPIToken second call: %v", err)
	}
	if err := store.RevokeAPIToken(ctx, "nonexistent"); !errors.Is(err, ErrAPITokenNotFound) {
		t.Fatalf("RevokeAPIToken unknown err = %v, want ErrAPITokenNotFound", err)
	}

	got2, found, err := store.LookupAPITokenByHash(ctx, "sha256-hash-1")
	if err != nil || !found {
		t.Fatalf("LookupAPITokenByHash after revoke found=%v err=%v", found, err)
	}
	if got2.LastUsedAt == nil || *got2.LastUsedAt != 1700000045 {
		t.Fatalf("LastUsedAt = %v, want 1700000045", got2.LastUsedAt)
	}
	if got2.RevokedAt == nil || *got2.RevokedAt != revokedAt1 {
		t.Fatalf("RevokedAt = %v, want preserved %d", got2.RevokedAt, revokedAt1)
	}
}

func TestShareLinksCRUDFKAndCascadeDelete(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	// FK enforcement: creating a share link for a nonexistent session must fail with 0 rows written.
	if _, err := store.CreateShareLink(ctx, ShareLinkRecord{
		SessionID:  "missing-session",
		SecretHash: "sec-hash-missing",
		Label:      "orphan",
	}); err == nil {
		t.Fatal("expected FK failure creating share_link for nonexistent session")
	}
	var cnt int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM share_links;`).Scan(&cnt); err != nil {
		t.Fatalf("count share_links: %v", err)
	}
	if cnt != 0 {
		t.Fatalf("S9 violation: share_links count = %d after FK failure, want 0", cnt)
	}

	seedSession(t, store, "s-share-1", nil, "Shared Session", "idle")
	seedSession(t, store, "s-share-2", nil, "Other Session", "idle")

	exp := clk.Now().Unix() + 7200
	link1, err := store.CreateShareLink(ctx, ShareLinkRecord{
		SessionID:  "s-share-1",
		SecretHash: "secret-hash-1",
		Label:      "QA Demo",
		ExpiresAt:  &exp,
	})
	if err != nil {
		t.Fatalf("CreateShareLink link1: %v", err)
	}
	link2, err := store.CreateShareLink(ctx, ShareLinkRecord{
		SessionID:  "s-share-2",
		SecretHash: "secret-hash-2",
		Label:      "Other Demo",
	})
	if err != nil {
		t.Fatalf("CreateShareLink link2: %v", err)
	}

	// SecretHash must never leak in JSON.
	rawJSON, err := json.Marshal(link1)
	if err != nil {
		t.Fatalf("marshal ShareLinkRecord: %v", err)
	}
	if strings.Contains(string(rawJSON), "secret-hash-1") {
		t.Fatalf("ShareLinkRecord JSON leaked secret_hash: %s", string(rawJSON))
	}

	// Cross-session RevokeShareLink must fail with ErrShareLinkNotFound and leave link1 unrevoked.
	if err := store.RevokeShareLink(ctx, "s-share-2", link1.ID); !errors.Is(err, ErrShareLinkNotFound) {
		t.Fatalf("cross-session RevokeShareLink err = %v, want ErrShareLinkNotFound", err)
	}
	got1, found, err := store.GetShareLink(ctx, link1.ID)
	if err != nil || !found || got1.RevokedAt != nil {
		t.Fatalf("link1 after rejected cross-session revoke = (%+v, found=%v, err=%v)", got1, found, err)
	}

	// Valid revoke sets revoked_at.
	clk.Advance(30 * time.Second)
	if err := store.RevokeShareLink(ctx, "s-share-1", link1.ID); err != nil {
		t.Fatalf("RevokeShareLink: %v", err)
	}
	got1, found, err = store.GetShareLink(ctx, link1.ID)
	if err != nil || !found || got1.RevokedAt == nil || *got1.RevokedAt != 1700000030 {
		t.Fatalf("link1 after revoke = (%+v, found=%v, err=%v)", got1, found, err)
	}

	// Deleting session s-share-1 must CASCADE delete link1 while keeping link2 intact.
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM sessions WHERE id = 's-share-1';`); err != nil {
		t.Fatalf("delete session s-share-1: %v", err)
	}
	if _, found, err := store.GetShareLink(ctx, link1.ID); err != nil || found {
		t.Fatalf("expected link1 CASCADE deleted, got found=%v err=%v", found, err)
	}
	if got2, found, err := store.GetShareLink(ctx, link2.ID); err != nil || !found || got2.SessionID != "s-share-2" {
		t.Fatalf("expected link2 preserved, got (%+v, found=%v, err=%v)", got2, found, err)
	}
}
