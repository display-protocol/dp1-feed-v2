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

const profileColumns = `subject_key, signer_trust, signer_kid, body, created_at, updated_at`

func scanProfile(row pgx.Row) (*store.ProfileRecord, error) {
	var (
		rec   store.ProfileRecord
		trust string
		body  []byte
	)
	if err := row.Scan(&rec.SubjectKey, &trust, &rec.SignerKid, &body, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
		return nil, err
	}
	rec.Trust = store.ProfileTrust(trust)
	rec.Raw = body
	return &rec, nil
}

// GetProfile implements store.Store.
func (s *Store) GetProfile(ctx context.Context, subjectKey string) (*store.ProfileRecord, error) {
	rec, err := scanProfile(s.pool.QueryRow(ctx, `SELECT `+profileColumns+` FROM profiles WHERE subject_key = $1`, subjectKey))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("profile %q: %w", subjectKey, store.ErrNotFound)
		}
		return nil, fmt.Errorf("get profile: %w", err)
	}
	return rec, nil
}

// PutProfile implements store.Store.
//
// One statement per branch, no explicit transaction: the insert is guarded by the primary key and the
// update by updated_at, so the executor's read-decide-write is safe without holding a lock across it.
// A writer that loses either race gets ErrConcurrentModification and the client retries against the
// row that won — whose "updated" it must then beat.
func (s *Store) PutProfile(ctx context.Context, rec *store.ProfileRecord, expectedUpdatedAt *time.Time) (*store.ProfileRecord, error) {
	if rec == nil || len(rec.Raw) == 0 {
		return nil, fmt.Errorf("nil profile body")
	}
	if expectedUpdatedAt == nil {
		const insert = `INSERT INTO profiles (subject_key, signer_trust, signer_kid, body)
VALUES ($1, $2, $3, $4) RETURNING ` + profileColumns
		out, err := scanProfile(s.pool.QueryRow(ctx, insert, rec.SubjectKey, string(rec.Trust), rec.SignerKid, []byte(rec.Raw)))
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == uniqueViolationCode {
				return nil, store.ErrConcurrentModification
			}
			return nil, fmt.Errorf("insert profile: %w", err)
		}
		return out, nil
	}

	const update = `UPDATE profiles SET signer_trust = $2, signer_kid = $3, body = $4
WHERE subject_key = $1 AND updated_at = $5 RETURNING ` + profileColumns
	out, err := scanProfile(s.pool.QueryRow(ctx, update, rec.SubjectKey, string(rec.Trust), rec.SignerKid, []byte(rec.Raw), *expectedUpdatedAt))
	if err == nil {
		return out, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("update profile: %w", err)
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM profiles WHERE subject_key = $1)`, rec.SubjectKey).Scan(&exists); err != nil {
		return nil, fmt.Errorf("classify profile write: %w", err)
	}
	if exists {
		return nil, store.ErrConcurrentModification
	}
	return nil, fmt.Errorf("profile %q: %w", rec.SubjectKey, store.ErrNotFound)
}
