//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestClaudeResetReservationRepository(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	accounts := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
	repo := &claudeResetReservationRepository{sql: tx}
	a := mustCreateAccount(t, tx.Client(), &service.Account{
		Name: "reservation", Platform: service.PlatformAnthropic, Type: service.AccountTypeOAuth,
	})
	b := mustCreateAccount(t, tx.Client(), &service.Account{
		Name: "alias", Platform: service.PlatformAnthropic, Type: service.AccountTypeOAuth,
	})
	r := &service.ClaudeResetReservation{
		AccountID: a.ID, IdentityHash: "organization", GrantHash: "grant", TargetResetsLeft: 2,
		Version: 1, ClaudeResetReservationView: service.ClaudeResetReservationView{ID: uuid.NewString(), Status: "pending", ExpiresAt: time.Now().Add(time.Hour), ExecuteAt: time.Now()},
	}
	nextCheck := time.Now().UTC().Add(10 * time.Minute).Truncate(time.Microsecond)
	r.NextCheckAt = nextCheck
	ok, err := repo.CompareAndSwap(ctx, r, 0)
	require.NoError(t, err)
	require.True(t, ok)
	alias := *r
	alias.ID, alias.AccountID = uuid.NewString(), b.ID
	ok, err = repo.CompareAndSwap(ctx, &alias, 0)
	require.Equal(t, "CLAUDE_RESET_RESERVED", infraerrors.Reason(err))
	require.False(t, ok)
	replacement := *r
	replacement.ID, replacement.Version = uuid.NewString(), 2
	ok, err = repo.CompareAndSwap(ctx, &replacement, 1)
	require.NoError(t, err)
	require.False(t, ok, "a different reservation cannot replace an active operation")
	// Unrelated account edits cannot resurrect or overwrite reservation state.
	a.Extra = map[string]any{"claude_reset_reservations": "untrusted"}
	require.NoError(t, accounts.Update(ctx, a))
	got, err := repo.Get(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, r.ID, got.ID)
	require.True(t, nextCheck.Equal(got.NextCheckAt))
	r.Status, r.Version = "cancelled", 2
	ok, err = repo.CompareAndSwap(ctx, r, 1)
	require.NoError(t, err)
	require.True(t, ok)
	stale := *r
	stale.Status = "resetting"
	ok, err = repo.CompareAndSwap(ctx, &stale, 1)
	require.NoError(t, err)
	require.False(t, ok, "stale worker cannot resurrect cancelled reservation")
	ok, err = repo.CompareAndSwap(ctx, &alias, 0)
	require.NoError(t, err)
	require.True(t, ok, "cancellation releases the organization reservation")
	ids, err := repo.ListRunnable(ctx, 0, 100)
	require.NoError(t, err)
	require.Contains(t, ids, b.ID)
	require.NotContains(t, ids, a.ID)

	direct, err := repo.GetByAccountIDs(ctx, []int64{a.ID, b.ID})
	require.NoError(t, err)
	require.Equal(t, r.ID, direct[a.ID].ID)
	require.Equal(t, alias.ID, direct[b.ID].ID)
	shared, err := repo.GetActiveByIdentities(ctx, []string{r.IdentityHash})
	require.NoError(t, err)
	require.Equal(t, b.ID, shared[r.IdentityHash].AccountID)
	ids, err = repo.ListRunnable(ctx, b.ID, 1)
	require.NoError(t, err)
	require.NotContains(t, ids, b.ID)
	_, err = tx.ExecContext(ctx, "DELETE FROM accounts WHERE id=$1", b.ID)
	require.NoError(t, err)
	got, err = repo.Get(ctx, b.ID)
	require.NoError(t, err)
	require.Nil(t, got)
	ok, err = repo.CompareAndSwap(ctx, &alias, 0)
	require.NoError(t, err)
	require.False(t, ok)
	c := mustCreateAccount(t, tx.Client(), &service.Account{Name: "deleted", Platform: service.PlatformAnthropic, Type: service.AccountTypeOAuth})
	_, err = tx.ExecContext(ctx, "UPDATE accounts SET deleted_at=NOW() WHERE id=$1", c.ID)
	require.NoError(t, err)
	alias.AccountID = c.ID
	ok, err = repo.CompareAndSwap(ctx, &alias, 0)
	require.NoError(t, err)
	require.False(t, ok)
}
