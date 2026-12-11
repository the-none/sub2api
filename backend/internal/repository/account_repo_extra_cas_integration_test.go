//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// TestAccountRepositoryCompareAndSwapExtraKey covers the single-statement
// conditional JSONB update that backs the OpenAI auto-reset state transitions:
// a stale expectation must never overwrite the row another worker has written.
func TestAccountRepositoryCompareAndSwapExtraKey(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
	key := service.OpenAIAutoResetCreditStateExtraKey

	acct := mustCreateAccount(t, tx.Client(), &service.Account{
		Name: "extra-cas", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Extra: map[string]any{"keep_me": "untouched"},
	})
	readState := func() *service.OpenAIAutoResetCreditState {
		t.Helper()
		cur, err := repo.GetByID(ctx, acct.ID)
		require.NoError(t, err)
		require.Equal(t, "untouched", cur.Extra["keep_me"], "other extra keys must be preserved")
		raw, ok := cur.Extra[key]
		if !ok || raw == nil {
			return nil
		}
		state := &service.OpenAIAutoResetCreditState{}
		encoded, ok := raw.(map[string]any)
		require.True(t, ok)
		state.Status, _ = encoded["status"].(string)
		state.AttemptCreditHash, _ = encoded["attempt_credit_hash"].(string)
		state.AttemptUnconfirmed, _ = encoded["attempt_unconfirmed"].(bool)
		return state
	}

	checking := &service.OpenAIAutoResetCreditState{Status: service.OpenAIAutoResetStatusChecking, AvailableCount: 1, CheckedAt: "2026-12-11T00:00:00Z"}
	// nil expected matches a missing key.
	swapped, err := repo.CompareAndSwapExtraKey(ctx, acct.ID, key, nil, checking)
	require.NoError(t, err)
	require.True(t, swapped)
	require.Equal(t, service.OpenAIAutoResetStatusChecking, readState().Status)

	// nil expected no longer matches once the key holds a value.
	swapped, err = repo.CompareAndSwapExtraKey(ctx, acct.ID, key, nil, &service.OpenAIAutoResetCreditState{Status: service.OpenAIAutoResetStatusFailed})
	require.NoError(t, err)
	require.False(t, swapped)
	require.Equal(t, service.OpenAIAutoResetStatusChecking, readState().Status)

	// Matching expected (struct) swaps.
	resetting := &service.OpenAIAutoResetCreditState{
		Status: service.OpenAIAutoResetStatusResetting, AvailableCount: 1, CheckedAt: "2026-12-11T00:00:01Z",
		AttemptCreditHash: "credit-a", AttemptCycleHash: "cycle-a", AttemptUnconfirmed: true,
	}
	swapped, err = repo.CompareAndSwapExtraKey(ctx, acct.ID, key, checking, resetting)
	require.NoError(t, err)
	require.True(t, swapped)
	require.Equal(t, service.OpenAIAutoResetStatusResetting, readState().Status)

	// Stale expected returns (false, nil) and leaves the winner untouched.
	swapped, err = repo.CompareAndSwapExtraKey(ctx, acct.ID, key, checking, &service.OpenAIAutoResetCreditState{Status: service.OpenAIAutoResetStatusAvailable})
	require.NoError(t, err)
	require.False(t, swapped)
	winner := readState()
	require.Equal(t, service.OpenAIAutoResetStatusResetting, winner.Status)
	require.Equal(t, "credit-a", winner.AttemptCreditHash)
	require.True(t, winner.AttemptUnconfirmed)

	// Equality is canonical JSONB: a differently ordered map with integral floats matches.
	reordered := map[string]any{
		"attempt_unconfirmed": true, "attempt_cycle_hash": "cycle-a", "attempt_credit_hash": "credit-a",
		"checked_at": "2026-12-11T00:00:01Z", "available_count": 1.0, "status": "resetting",
	}
	available := &service.OpenAIAutoResetCreditState{Status: service.OpenAIAutoResetStatusAvailable, AvailableCount: 1}
	swapped, err = repo.CompareAndSwapExtraKey(ctx, acct.ID, key, reordered, available)
	require.NoError(t, err)
	require.True(t, swapped)
	require.Equal(t, service.OpenAIAutoResetStatusAvailable, readState().Status)

	// nil expected also matches an explicit JSON null.
	require.NoError(t, repo.UpdateExtra(ctx, acct.ID, map[string]any{key: nil}))
	require.Nil(t, readState())
	swapped, err = repo.CompareAndSwapExtraKey(ctx, acct.ID, key, nil, checking)
	require.NoError(t, err)
	require.True(t, swapped)
	require.Equal(t, service.OpenAIAutoResetStatusChecking, readState().Status)

	// Missing account: no write, no error.
	swapped, err = repo.CompareAndSwapExtraKey(ctx, acct.ID+1_000_000, key, nil, checking)
	require.NoError(t, err)
	require.False(t, swapped)
}
