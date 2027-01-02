package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/oklog/ulid/v2"
)

// APITokenRecord represents one scoped API token stored in api_tokens.
// TokenHash is never serialized into JSON responses.
type APITokenRecord struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	TokenHash  string   `json:"-"`
	Scopes     []string `json:"scopes"`
	SessionID  *string  `json:"session_id,omitempty"`
	ExpiresAt  *int64   `json:"expires_at,omitempty"`
	RevokedAt  *int64   `json:"revoked_at,omitempty"`
	CreatedAt  int64    `json:"created_at"`
	LastUsedAt *int64   `json:"last_used_at,omitempty"`
}

// ShareLinkRecord represents one signed read-only guest share link stored in share_links.
// SecretHash is never serialized into JSON responses.
type ShareLinkRecord struct {
	ID         string `json:"id"`
	SessionID  string `json:"session_id"`
	SecretHash string `json:"-"`
	Label      string `json:"label"`
	ExpiresAt  *int64 `json:"expires_at,omitempty"`
	RevokedAt  *int64 `json:"revoked_at,omitempty"`
	CreatedAt  int64  `json:"created_at"`
}

// CreateAPIToken persists a new scoped API token row into api_tokens.
func (s *Store) CreateAPIToken(ctx context.Context, rec APITokenRecord) (APITokenRecord, error) {
	rec.Name = strings.TrimSpace(rec.Name)
	rec.TokenHash = strings.TrimSpace(rec.TokenHash)
	if rec.Name == "" {
		return APITokenRecord{}, fmt.Errorf("%w: name is required", ErrInvalidAPIToken)
	}
	if rec.TokenHash == "" {
		return APITokenRecord{}, fmt.Errorf("%w: token_hash is required", ErrInvalidAPIToken)
	}
	if len(rec.Scopes) == 0 {
		return APITokenRecord{}, fmt.Errorf("%w: scopes must be non-empty", ErrInvalidAPIToken)
	}
	cleanedScopes := make([]string, 0, len(rec.Scopes))
	seen := make(map[string]struct{}, len(rec.Scopes))
	for _, sc := range rec.Scopes {
		sc = strings.TrimSpace(sc)
		if sc == "" {
			return APITokenRecord{}, fmt.Errorf("%w: empty scope entry", ErrInvalidAPIToken)
		}
		if _, dup := seen[sc]; dup {
			continue
		}
		seen[sc] = struct{}{}
		cleanedScopes = append(cleanedScopes, sc)
	}
	rec.Scopes = cleanedScopes
	if rec.ID == "" {
		rec.ID = ulid.Make().String()
	}
	if rec.CreatedAt <= 0 {
		rec.CreatedAt = s.clock.Now().Unix()
	}
	scopesBytes, err := json.Marshal(rec.Scopes)
	if err != nil {
		return APITokenRecord{}, fmt.Errorf("db: marshal api_token scopes: %w", err)
	}
	var sessionID sql.NullString
	if rec.SessionID != nil {
		if trimmed := strings.TrimSpace(*rec.SessionID); trimmed != "" {
			sessionID = sql.NullString{String: trimmed, Valid: true}
			rec.SessionID = &trimmed
		} else {
			rec.SessionID = nil
		}
	}
	var expiresAt, revokedAt, lastUsedAt sql.NullInt64
	if rec.ExpiresAt != nil {
		expiresAt = sql.NullInt64{Int64: *rec.ExpiresAt, Valid: true}
	}
	if rec.RevokedAt != nil {
		revokedAt = sql.NullInt64{Int64: *rec.RevokedAt, Valid: true}
	}
	if rec.LastUsedAt != nil {
		lastUsedAt = sql.NullInt64{Int64: *rec.LastUsedAt, Valid: true}
	}
	if _, err := s.Writer().ExecContext(ctx, `
		INSERT INTO api_tokens (
			id, name, token_hash, scopes_json, session_id, expires_at, revoked_at, created_at, last_used_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		rec.ID, rec.Name, rec.TokenHash, string(scopesBytes), sessionID, expiresAt, revokedAt, rec.CreatedAt, lastUsedAt,
	); err != nil {
		return APITokenRecord{}, fmt.Errorf("db: insert api_token %s: %w", rec.ID, err)
	}
	return rec, nil
}

func scanAPITokenRow(scanner interface{ Scan(dest ...any) error }) (APITokenRecord, error) {
	var (
		rec        APITokenRecord
		scopesJSON string
		sessionID  sql.NullString
		expiresAt  sql.NullInt64
		revokedAt  sql.NullInt64
		lastUsedAt sql.NullInt64
	)
	if err := scanner.Scan(&rec.ID, &rec.Name, &rec.TokenHash, &scopesJSON, &sessionID, &expiresAt, &revokedAt, &rec.CreatedAt, &lastUsedAt); err != nil {
		return APITokenRecord{}, err
	}
	if err := json.Unmarshal([]byte(scopesJSON), &rec.Scopes); err != nil {
		return APITokenRecord{}, fmt.Errorf("db: decode api_token %s scopes_json: %w", rec.ID, err)
	}
	if rec.Scopes == nil {
		rec.Scopes = []string{}
	}
	if sessionID.Valid {
		v := sessionID.String
		rec.SessionID = &v
	}
	if expiresAt.Valid {
		v := expiresAt.Int64
		rec.ExpiresAt = &v
	}
	if revokedAt.Valid {
		v := revokedAt.Int64
		rec.RevokedAt = &v
	}
	if lastUsedAt.Valid {
		v := lastUsedAt.Int64
		rec.LastUsedAt = &v
	}
	return rec, nil
}

// LookupAPITokenByHash retrieves an API token record by its SHA-256 hex digest.
func (s *Store) LookupAPITokenByHash(ctx context.Context, tokenHash string) (APITokenRecord, bool, error) {
	tokenHash = strings.TrimSpace(tokenHash)
	if tokenHash == "" {
		return APITokenRecord{}, false, nil
	}
	row := s.Reader().QueryRowContext(ctx, `
		SELECT id, name, token_hash, scopes_json, session_id, expires_at, revoked_at, created_at, last_used_at
		FROM api_tokens
		WHERE token_hash = ?;`, tokenHash)
	rec, err := scanAPITokenRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return APITokenRecord{}, false, nil
	}
	if err != nil {
		return APITokenRecord{}, false, fmt.Errorf("db: lookup api_token by hash: %w", err)
	}
	return rec, true, nil
}

// ListAPITokens returns all API token metadata ordered newest first.
func (s *Store) ListAPITokens(ctx context.Context) ([]APITokenRecord, error) {
	rows, err := s.Reader().QueryContext(ctx, `
		SELECT id, name, token_hash, scopes_json, session_id, expires_at, revoked_at, created_at, last_used_at
		FROM api_tokens
		ORDER BY created_at DESC, id DESC;`)
	if err != nil {
		return nil, fmt.Errorf("db: list api_tokens: %w", err)
	}
	out := make([]APITokenRecord, 0)
	for rows.Next() {
		rec, serr := scanAPITokenRow(rows)
		if serr != nil {
			if cerr := rows.Close(); cerr != nil {
				return nil, errors.Join(fmt.Errorf("db: scan api_token: %w", serr), cerr)
			}
			return nil, fmt.Errorf("db: scan api_token: %w", serr)
		}
		out = append(out, rec)
	}
	if rerr := rows.Err(); rerr != nil {
		if cerr := rows.Close(); cerr != nil {
			return nil, errors.Join(fmt.Errorf("db: iterate api_tokens: %w", rerr), cerr)
		}
		return nil, fmt.Errorf("db: iterate api_tokens: %w", rerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close api_tokens rows: %w", cerr)
	}
	return out, nil
}

// RevokeAPIToken marks an API token as revoked (idempotent; preserves original revoked_at).
func (s *Store) RevokeAPIToken(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrAPITokenNotFound
	}
	res, err := s.Writer().ExecContext(ctx, `UPDATE api_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?;`, s.clock.Now().Unix(), id)
	if err != nil {
		return fmt.Errorf("db: revoke api_token %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: revoke api_token %s rows affected: %w", id, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s", ErrAPITokenNotFound, id)
	}
	return nil
}

// TouchAPITokenLastUsed updates last_used_at for the given token ID.
func (s *Store) TouchAPITokenLastUsed(ctx context.Context, id string, nowUnix int64) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrAPITokenNotFound
	}
	if nowUnix <= 0 {
		nowUnix = s.clock.Now().Unix()
	}
	res, err := s.Writer().ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE id = ?;`, nowUnix, id)
	if err != nil {
		return fmt.Errorf("db: touch api_token %s last_used_at: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: touch api_token %s rows affected: %w", id, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s", ErrAPITokenNotFound, id)
	}
	return nil
}

// CreateShareLink inserts a new read-only guest share link row for an existing session.
func (s *Store) CreateShareLink(ctx context.Context, rec ShareLinkRecord) (ShareLinkRecord, error) {
	rec.SessionID = strings.TrimSpace(rec.SessionID)
	rec.SecretHash = strings.TrimSpace(rec.SecretHash)
	rec.Label = strings.TrimSpace(rec.Label)
	if rec.SessionID == "" {
		return ShareLinkRecord{}, fmt.Errorf("%w: session_id is required", ErrInvalidShareLink)
	}
	if rec.SecretHash == "" {
		return ShareLinkRecord{}, fmt.Errorf("%w: secret_hash is required", ErrInvalidShareLink)
	}
	if rec.ID == "" {
		rec.ID = ulid.Make().String()
	}
	if rec.CreatedAt <= 0 {
		rec.CreatedAt = s.clock.Now().Unix()
	}
	var expiresAt, revokedAt sql.NullInt64
	if rec.ExpiresAt != nil {
		expiresAt = sql.NullInt64{Int64: *rec.ExpiresAt, Valid: true}
	}
	if rec.RevokedAt != nil {
		revokedAt = sql.NullInt64{Int64: *rec.RevokedAt, Valid: true}
	}
	if _, err := s.Writer().ExecContext(ctx, `
		INSERT INTO share_links (
			id, session_id, secret_hash, label, expires_at, revoked_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?);`,
		rec.ID, rec.SessionID, rec.SecretHash, rec.Label, expiresAt, revokedAt, rec.CreatedAt,
	); err != nil {
		return ShareLinkRecord{}, fmt.Errorf("db: insert share_link %s: %w", rec.ID, err)
	}
	return rec, nil
}

func scanShareLinkRow(scanner interface{ Scan(dest ...any) error }) (ShareLinkRecord, error) {
	var (
		rec       ShareLinkRecord
		expiresAt sql.NullInt64
		revokedAt sql.NullInt64
	)
	if err := scanner.Scan(&rec.ID, &rec.SessionID, &rec.SecretHash, &rec.Label, &expiresAt, &revokedAt, &rec.CreatedAt); err != nil {
		return ShareLinkRecord{}, err
	}
	if expiresAt.Valid {
		v := expiresAt.Int64
		rec.ExpiresAt = &v
	}
	if revokedAt.Valid {
		v := revokedAt.Int64
		rec.RevokedAt = &v
	}
	return rec, nil
}

// GetShareLink retrieves a share link record by ID.
func (s *Store) GetShareLink(ctx context.Context, id string) (ShareLinkRecord, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return ShareLinkRecord{}, false, nil
	}
	row := s.Reader().QueryRowContext(ctx, `
		SELECT id, session_id, secret_hash, label, expires_at, revoked_at, created_at
		FROM share_links
		WHERE id = ?;`, id)
	rec, err := scanShareLinkRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ShareLinkRecord{}, false, nil
	}
	if err != nil {
		return ShareLinkRecord{}, false, fmt.Errorf("db: get share_link %s: %w", id, err)
	}
	return rec, true, nil
}

// ListShareLinks returns all share links for sessionID ordered newest first.
func (s *Store) ListShareLinks(ctx context.Context, sessionID string) ([]ShareLinkRecord, error) {
	rows, err := s.Reader().QueryContext(ctx, `
		SELECT id, session_id, secret_hash, label, expires_at, revoked_at, created_at
		FROM share_links
		WHERE session_id = ?
		ORDER BY created_at DESC, id DESC;`, strings.TrimSpace(sessionID))
	if err != nil {
		return nil, fmt.Errorf("db: list share_links for session %s: %w", sessionID, err)
	}
	out := make([]ShareLinkRecord, 0)
	for rows.Next() {
		rec, serr := scanShareLinkRow(rows)
		if serr != nil {
			if cerr := rows.Close(); cerr != nil {
				return nil, errors.Join(fmt.Errorf("db: scan share_link: %w", serr), cerr)
			}
			return nil, fmt.Errorf("db: scan share_link: %w", serr)
		}
		out = append(out, rec)
	}
	if rerr := rows.Err(); rerr != nil {
		if cerr := rows.Close(); cerr != nil {
			return nil, errors.Join(fmt.Errorf("db: iterate share_links: %w", rerr), cerr)
		}
		return nil, fmt.Errorf("db: iterate share_links: %w", rerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close share_links rows: %w", cerr)
	}
	return out, nil
}

// RevokeShareLink marks a share link as revoked (idempotent; preserves original revoked_at).
// When sessionID is non-empty, both id and session_id must match.
func (s *Store) RevokeShareLink(ctx context.Context, sessionID, linkID string) error {
	linkID = strings.TrimSpace(linkID)
	sessionID = strings.TrimSpace(sessionID)
	if linkID == "" {
		return ErrShareLinkNotFound
	}
	nowUnix := s.clock.Now().Unix()
	var (
		res sql.Result
		err error
	)
	if sessionID != "" {
		res, err = s.Writer().ExecContext(ctx, `
			UPDATE share_links
			SET revoked_at = COALESCE(revoked_at, ?)
			WHERE id = ? AND session_id = ?;`, nowUnix, linkID, sessionID)
	} else {
		res, err = s.Writer().ExecContext(ctx, `
			UPDATE share_links
			SET revoked_at = COALESCE(revoked_at, ?)
			WHERE id = ?;`, nowUnix, linkID)
	}
	if err != nil {
		return fmt.Errorf("db: revoke share_link %s: %w", linkID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: revoke share_link %s rows affected: %w", linkID, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s", ErrShareLinkNotFound, linkID)
	}
	return nil
}
