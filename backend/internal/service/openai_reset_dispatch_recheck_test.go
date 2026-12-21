package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type dispatchRecheckQuota struct {
	*autoResetTestQuota
	real   *OpenAIQuotaService
	leases []bool
	reason string
}

func (q *dispatchRecheckQuota) ResetCreditTargeted(ctx context.Context, id int64, credit, request string) (*OpenAIQuotaResetResult, error) {
	lease, ok := ctx.Value(openAIResetReservationLeaseKey{}).(openAIResetReservationLease)
	q.leases = append(q.leases, ok && lease.accountID == id)
	result, err := q.real.ResetCreditTargeted(ctx, id, credit, request)
	q.reason = infraerrors.Reason(err)
	return result, err
}

// The administrator may change the account while credentials, the client and
// headers are prepared, i.e. after the executor's own checks. The real quota
// service must reread the account right before the POST. Mutations happen in
// the client factory, after every earlier check has already passed.
func TestResetDispatchRecheckedAfterPreparation(t *testing.T) {
	for _, tc := range []struct {
		mode, reason, reservation string
		posts                     int32
	}{
		{mode: "waiting", reason: "OPENAI_RESET_RESERVED", reservation: "pending"},
		{mode: "due", reservation: "completed", posts: 1},
		{mode: "threshold-revoke", reason: "OPENAI_AUTO_RESET_DISABLED", reservation: "none"},
		{mode: "threshold-raise", reason: openAIAutoResetThresholdNotReachedReason, reservation: "none"},
		{mode: "early-revoke", reason: openAIResetEarlyCancelledReason, reservation: "pending"},
		{mode: "early-raise", reason: openAIResetEarlyCancelledReason, reservation: "pending"},
		{mode: "due-deactivate", reason: "OPENAI_RESET_ACCOUNT_CHANGED", reservation: "pending"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			mode := tc.mode
			s, repo, accounts, stub := reservationFixture(t)
			now := s.now()
			accounts.account.Schedulable = mode != "due"
			accounts.account.Extra = map[string]any{
				OpenAIAutoResetCreditEnabledExtraKey:     mode != "due",
				OpenAIAutoResetCredit7dThresholdExtraKey: 0.9,
				"codex_7d_used_percent":                  100.0,
				"codex_usage_updated_at":                 now.Format(time.RFC3339),
				"codex_7d_reset_at":                      now.Add(time.Hour).Format(time.RFC3339),
			}
			if mode == "waiting" {
				delete(accounts.account.Extra, "codex_7d_used_percent")
				delete(accounts.account.Extra, "codex_usage_updated_at")
			}
			stub.usage.RateLimit.PrimaryWindow.UsedPercent = 100
			if strings.HasSuffix(mode, "-raise") {
				stub.usage.RateLimit.PrimaryWindow.UsedPercent = 95
			}
			if !strings.HasPrefix(mode, "threshold-") {
				view, err := s.Create(t.Context(), 12, 20)
				require.NoError(t, err)
				require.Equal(t, 40*time.Minute, view.ExecuteAt.Sub(now))
				if strings.HasPrefix(mode, "due") {
					s.now = func() time.Time { return view.ExecuteAt }
				}
			}
			cache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(accounts.account): "fake-token"}}
			var posts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"code":"ok","windows_reset":1}`)
			}))
			defer srv.Close()
			factory := func(proxy string) (*req.Client, error) {
				if strings.HasSuffix(mode, "-raise") {
					accounts.setExtraForTest(OpenAIAutoResetCredit7dThresholdExtraKey, 1.0)
				}
				if strings.HasSuffix(mode, "-revoke") {
					accounts.setExtraForTest(OpenAIAutoResetCreditEnabledExtraKey, false)
				}
				if mode == "due-deactivate" {
					accounts.mu.Lock()
					accounts.account.Status = StatusDisabled
					accounts.mu.Unlock()
				}
				return newQuotaRedirectingFactory(srv)(proxy)
			}
			real := NewOpenAIQuotaService(accounts, nil, NewOpenAITokenProvider(accounts, cache, nil), factory, nil)
			real.reservations = s
			q := &dispatchRecheckQuota{autoResetTestQuota: stub, real: real}
			s.quota = q
			auto := NewOpenAIQuotaAutoResetService(accounts, q, s.recoverer, s.idempotency, nil, nil, nil)
			auto.reservations = s
			err := auto.evaluateAccount(t.Context(), 12)
			if mode == "threshold-revoke" {
				// Upstream records a withdrawn opt-in as a failed (unsent) attempt.
				require.Equal(t, "OPENAI_AUTO_RESET_DISABLED", infraerrors.Reason(err))
			} else {
				require.NoError(t, err)
			}

			require.Len(t, q.leases, 1)
			require.Equal(t, strings.HasPrefix(mode, "due") || strings.HasPrefix(mode, "early-"), q.leases[0])
			require.Equal(t, tc.posts, posts.Load())
			require.Equal(t, tc.reason, q.reason)
			r, err := repo.Get(t.Context(), 12)
			require.NoError(t, err)
			status := "none"
			if r != nil {
				status = r.Status
			}
			require.Equal(t, tc.reservation, status)
			if status == "pending" {
				// Rejected before dispatch: back to waiting without attempt evidence.
				require.Nil(t, r.AttemptedAt)
				if strings.HasPrefix(mode, "early-") {
					require.Nil(t, r.LastAttemptAt)
					require.Empty(t, r.ErrorCode)
				}
			}
			if tc.posts == 0 && mode != "waiting" {
				// Nothing was sent, so the shared consumption interval stays free.
				require.NoError(t, s.claimConsumptionInterval(t.Context(), openAIResetIdentity(accounts.account)))
			}
		})
	}
}

// A shadow is rejected before the reservation guard and any upstream query, so
// the parent's credentials are never used and the reason does not depend on the
// parent's usage.
func TestResetCreditShadowRejectedBeforeUpstreamQuery(t *testing.T) {
	for _, used := range []float64{10, 95} {
		owner := &Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Credentials: map[string]any{"chatgpt_account_id": "fake-acct"}}
		shadow := &Account{ID: 43, ParentAccountID: &owner.ID, Platform: PlatformOpenAI, Type: AccountTypeOAuth, QuotaDimension: QuotaDimensionSpark, Status: StatusActive, Schedulable: true}
		repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{42: owner, 43: shadow}}
		tokens := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(owner): "fake-token"}}
		var reads, posts atomic.Int32
		body := fmt.Sprintf(`{"rate_limit":{"secondary_window":{"used_percent":%g,"limit_window_seconds":604800}}}`, used)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				reads.Add(1)
			case http.MethodPost:
				posts.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		}))
		q := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, tokens, nil), newQuotaRedirectingFactory(srv), nil)
		ProvideOpenAIResetReservationService(&reservationTestRepo{}, repo, q, &fakeLeaderLockCache{}, nil, nil)
		_, err := q.ResetCredit(t.Context(), 43)
		srv.Close()
		require.ErrorIs(t, err, ErrSparkShadowResetNotSupported)
		require.Zero(t, reads.Load())
		require.Zero(t, posts.Load())
	}
}
