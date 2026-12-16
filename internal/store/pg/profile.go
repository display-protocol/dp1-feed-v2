package pg

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// Profiles live in two tables. `profiles` (000010, one row per subject DID) is the legacy table: nothing
// writes it any more and GetLegacyProfile only reads it, so the bodies published before profiles were
// addressed by id keep their old URLs. `profiles_by_id` (000011, one row per (id, signer)) is where every
// write goes.

const legacyProfileColumns = `subject_key, signer_trust, signer_kid, body, created_at, updated_at`

const profileColumns = `id_norm, COALESCE(subject_key, ''), signer_trust, signer_kid, body, created_at, updated_at`

// profileOrder is the default-read order: a publisher-trust row first, then the earliest stored, with the
// kid as a deterministic tiebreak.
const profileOrder = `ORDER BY (signer_trust = 'publisher') DESC, created_at ASC, signer_kid ASC`

func scanProfile(row pgx.Row) (*store.ProfileRecord, error) {
	var (
		rec   store.ProfileRecord
		trust string
		body  []byte
	)
	if err := row.Scan(&rec.ID, &rec.SubjectKey, &trust, &rec.SignerKid, &body, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
		return nil, err
	}
	rec.Trust = store.ProfileTrust(trust)
	rec.Raw = body
	return &rec, nil
}

// GetLegacyProfile implements store.Store.
func (s *Store) GetLegacyProfile(ctx context.Context, subjectKey string) (*store.ProfileRecord, error) {
	var (
		rec   store.ProfileRecord
		trust string
		body  []byte
	)
	err := s.pool.QueryRow(ctx, `SELECT `+legacyProfileColumns+` FROM profiles WHERE subject_key = $1`, subjectKey).
		Scan(&rec.SubjectKey, &trust, &rec.SignerKid, &body, &rec.CreatedAt, &rec.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("profile %q: %w", subjectKey, store.ErrNotFound)
		}
		return nil, fmt.Errorf("get legacy profile: %w", err)
	}
	rec.Trust = store.ProfileTrust(trust)
	rec.Raw = body
	return &rec, nil
}

// GetProfile implements store.Store.
func (s *Store) GetProfile(ctx context.Context, id, signerKid string) (*store.ProfileRecord, error) {
	rec, err := scanProfile(s.pool.QueryRow(ctx,
		`SELECT `+profileColumns+` FROM profiles_by_id WHERE id_norm = $1 AND signer_kid = $2`, id, signerKid))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("profile %q signed by %q: %w", id, signerKid, store.ErrNotFound)
		}
		return nil, fmt.Errorf("get profile: %w", err)
	}
	return rec, nil
}

// ListProfiles implements store.Store.
func (s *Store) ListProfiles(ctx context.Context, id string) ([]store.ProfileRecord, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+profileColumns+` FROM profiles_by_id WHERE id_norm = $1 `+profileOrder, id)
	if err != nil {
		return nil, fmt.Errorf("list profiles: %w", err)
	}
	defer rows.Close()
	var out []store.ProfileRecord
	for rows.Next() {
		rec, err := scanProfile(rows)
		if err != nil {
			return nil, fmt.Errorf("scan profile: %w", err)
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list profiles: %w", err)
	}
	return out, nil
}

// ListProfileIDsBySubject implements store.Store.
//
// It matches signer_kid, not subject_key: on a subject-trust row the two name the same key, but rows
// backfilled by 000011 carry subject_key as the body spelled it, while signer_kid is in the normal form
// on every row. (id_norm, signer_kid) is the primary key, so an id appears once. Served by
// idx_profiles_by_id_subject_signer (000013).
func (s *Store) ListProfileIDsBySubject(ctx context.Context, kid string, limit int) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT id_norm FROM profiles_by_id
WHERE signer_kid = $1 AND signer_trust = 'subject' ORDER BY created_at ASC, id_norm ASC LIMIT $2`, kid, limit)
	if err != nil {
		return nil, fmt.Errorf("list profiles by subject: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list profiles by subject: %w", err)
	}
	return ids, nil
}

// PutProfile implements store.Store.
//
// An update is one statement guarded by updated_at, so the executor's read-decide-write is safe without
// holding a lock across it. An insert runs in a short transaction that first takes a per-id advisory lock
// so the signer-cap count and the insert cannot interleave with another insert for the same id; the
// primary key still guards the same (id, signer) racing. A writer that loses either race gets
// ErrConcurrentModification and the client retries against the row that won.
func (s *Store) PutProfile(ctx context.Context, rec *store.ProfileRecord, expectedUpdatedAt *time.Time, maxSubjectSigners int) (*store.ProfileRecord, error) {
	if rec == nil || len(rec.Raw) == 0 || rec.ID == "" || rec.SignerKid == "" {
		return nil, fmt.Errorf("incomplete profile record")
	}
	subjectKey := &rec.SubjectKey
	if rec.SubjectKey == "" {
		subjectKey = nil
	}
	if expectedUpdatedAt == nil {
		return s.insertProfile(ctx, rec, subjectKey, maxSubjectSigners)
	}

	const update = `UPDATE profiles_by_id SET signer_trust = $3, subject_key = $4, body = $5
WHERE id_norm = $1 AND signer_kid = $2 AND updated_at = $6 RETURNING ` + profileColumns
	out, err := scanProfile(s.pool.QueryRow(ctx, update, rec.ID, rec.SignerKid, string(rec.Trust), subjectKey, []byte(rec.Raw), *expectedUpdatedAt))
	if err == nil {
		return out, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("update profile: %w", err)
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM profiles_by_id WHERE id_norm = $1 AND signer_kid = $2)`, rec.ID, rec.SignerKid).Scan(&exists); err != nil {
		return nil, fmt.Errorf("classify profile write: %w", err)
	}
	if exists {
		return nil, store.ErrConcurrentModification
	}
	return nil, fmt.Errorf("profile %q signed by %q: %w", rec.ID, rec.SignerKid, store.ErrNotFound)
}

func (s *Store) insertProfile(ctx context.Context, rec *store.ProfileRecord, subjectKey *string, maxSubjectSigners int) (*store.ProfileRecord, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin profile insert: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if rec.Trust == store.ProfileTrustSubject && maxSubjectSigners > 0 {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "profiles_by_id:"+rec.ID); err != nil {
			return nil, fmt.Errorf("lock profile id: %w", err)
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM profiles_by_id WHERE id_norm = $1 AND signer_trust = 'subject'`, rec.ID).Scan(&n); err != nil {
			return nil, fmt.Errorf("count profile signers: %w", err)
		}
		if n >= maxSubjectSigners {
			return nil, store.ErrProfileSignerLimit
		}
	}
	const insert = `INSERT INTO profiles_by_id (id_norm, signer_kid, signer_trust, subject_key, body)
VALUES ($1, $2, $3, $4, $5) RETURNING ` + profileColumns
	out, err := scanProfile(tx.QueryRow(ctx, insert, rec.ID, rec.SignerKid, string(rec.Trust), subjectKey, []byte(rec.Raw)))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == uniqueViolationCode {
			return nil, store.ErrConcurrentModification
		}
		return nil, fmt.Errorf("insert profile: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit profile insert: %w", err)
	}
	return out, nil
}
