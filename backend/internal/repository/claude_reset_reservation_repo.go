package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type claudeResetReservationRepository struct{ sql sqlExecutor }

func NewClaudeResetReservationRepository(db *sql.DB) service.ClaudeResetReservationRepository {
	return &claudeResetReservationRepository{sql: db}
}

func (r *claudeResetReservationRepository) read(ctx context.Context, query string, args ...any) (*service.ClaudeResetReservation, error) {
	var payload []byte
	if err := scanSingleRow(ctx, r.sql, query, args, &payload); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	var record service.ClaudeResetReservation
	if err := json.Unmarshal(payload, &record); err != nil {
		return nil, err
	}
	return &record, nil
}

func (r *claudeResetReservationRepository) Get(ctx context.Context, accountID int64) (*service.ClaudeResetReservation, error) {
	return r.read(ctx, `SELECT payload FROM claude_reset_reservations WHERE account_id = $1`, accountID)
}

func (r *claudeResetReservationRepository) GetByReservationID(ctx context.Context, orgHash, reservationID string) (*service.ClaudeResetReservation, error) {
	return r.read(ctx, `SELECT payload FROM claude_reset_reservations WHERE identity_hash=$1 AND id=$2`, orgHash, reservationID)
}

func (r *claudeResetReservationRepository) GetActiveByIdentity(ctx context.Context, identity string) (*service.ClaudeResetReservation, error) {
	return r.read(ctx, `SELECT payload FROM claude_reset_reservations WHERE identity_hash = $1
		AND status IN ('pending', 'resetting', 'unknown', 'consumed')`, identity)
}

func (r *claudeResetReservationRepository) GetByAccountIDs(ctx context.Context, accountIDs []int64) (map[int64]*service.ClaudeResetReservation, error) {
	out := make(map[int64]*service.ClaudeResetReservation, len(accountIDs))
	if len(accountIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(accountIDs))
	args := make([]any, len(accountIDs))
	for i, id := range accountIDs {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}
	query := fmt.Sprintf(`SELECT payload FROM claude_reset_reservations WHERE account_id IN (%s)`, strings.Join(placeholders, ","))
	rows, err := r.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		var record service.ClaudeResetReservation
		if err := json.Unmarshal(payload, &record); err != nil {
			return nil, err
		}
		out[record.AccountID] = &record
	}
	return out, rows.Err()
}

func (r *claudeResetReservationRepository) GetActiveByIdentities(ctx context.Context, identities []string) (map[string]*service.ClaudeResetReservation, error) {
	out := make(map[string]*service.ClaudeResetReservation, len(identities))
	if len(identities) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(identities))
	args := make([]any, len(identities))
	for i, identity := range identities {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = identity
	}
	query := fmt.Sprintf(`SELECT payload FROM claude_reset_reservations WHERE identity_hash IN (%s)
		AND status IN ('pending', 'resetting', 'unknown', 'consumed')`, strings.Join(placeholders, ","))
	rows, err := r.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		var record service.ClaudeResetReservation
		if err := json.Unmarshal(payload, &record); err != nil {
			return nil, err
		}
		out[record.IdentityHash] = &record
	}
	return out, rows.Err()
}

func (r *claudeResetReservationRepository) CompareAndSwap(ctx context.Context, record *service.ClaudeResetReservation, expected int64) (bool, error) {
	if record.Version != expected+1 {
		return false, nil
	}
	payload, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	var result sql.Result
	if expected == 0 {
		result, err = r.sql.ExecContext(ctx, `INSERT INTO claude_reset_reservations
			(account_id, id, identity_hash, status, version, payload)
			SELECT $1, $2, $3, $4, $5, $6::jsonb
			WHERE EXISTS (SELECT 1 FROM accounts WHERE id = $1 AND deleted_at IS NULL)
			ON CONFLICT DO NOTHING`, record.AccountID, record.ID, record.IdentityHash, record.Status, record.Version, string(payload))
	} else {
		result, err = r.sql.ExecContext(ctx, `UPDATE claude_reset_reservations
			SET id=$2, identity_hash=$3, status=$4, version=$5, payload=$6::jsonb, updated_at=NOW()
			WHERE account_id=$1 AND version=$7
			AND (id=$2 OR status IN ('completed', 'cancelled', 'expired', 'unavailable', 'invalidated', 'unconfirmed'))`,
			record.AccountID, record.ID, record.IdentityHash, record.Status, record.Version, string(payload), expected)
	}
	if err != nil {
		if isUniqueViolation(err) {
			return false, infraerrors.Conflict("CLAUDE_RESET_RESERVED", "this organization already has a reservation")
		}
		return false, err
	}
	count, err := result.RowsAffected()
	if err == nil && expected == 0 && count == 0 {
		shared, readErr := r.GetActiveByIdentity(ctx, record.IdentityHash)
		if readErr != nil {
			return false, readErr
		}
		if shared != nil && shared.AccountID != record.AccountID {
			return false, infraerrors.Conflict("CLAUDE_RESET_RESERVED", "this organization already has a reservation")
		}
	}
	return count == 1, err
}

func (r *claudeResetReservationRepository) ListRunnable(ctx context.Context, after int64, limit int) ([]int64, error) {
	rows, err := r.sql.QueryContext(ctx, `SELECT account_id FROM claude_reset_reservations
		WHERE account_id > $1 AND status IN ('pending', 'resetting', 'unknown', 'consumed')
		ORDER BY account_id LIMIT $2`, after, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
