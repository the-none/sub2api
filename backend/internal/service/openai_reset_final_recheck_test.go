package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type finalRecheckRepository struct {
	*autoResetTestAccountRepo
	onRead func(string)
}

func (r *finalRecheckRepository) GetByID(ctx context.Context, id int64) (*Account, error) {
	if r.onRead != nil {
		pc, _, _, _ := runtime.Caller(1)
		r.onRead(runtime.FuncForPC(pc).Name())
	}
	return r.autoResetTestAccountRepo.GetByID(ctx, id)
}

type finalRecheckQuota struct {
	*autoResetTestQuota
	real *OpenAIQuotaService
}

func (q *finalRecheckQuota) ResetCreditTargeted(ctx context.Context, id int64, creditID, requestID string) (*OpenAIQuotaResetResult, error) {
	return q.real.ResetCreditTargeted(ctx, id, creditID, requestID)
}

// Boundaries of the single account read right before the POST: a subscription
// swap, a raised threshold or withdrawn opt-in at that read, a weekly window that
// reset during preparation, and an idempotency backoff left by a local refusal.
func TestResetFinalRecheckBoundaries(t *testing.T) {
	for _, mode := range []string{"swap", "raise", "withdraw", "expired-auto", "expired-early", "backoff", "backoff-control"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			s, rows, base, stub := reservationFixture(t)
			repo := &finalRecheckRepository{autoResetTestAccountRepo: base}
			s.accounts = repo
			s.now = time.Now
			now := time.Now().UTC()
			account := repo.account
			account.Schedulable = true
			account.Extra = map[string]any{
				OpenAIAutoResetCreditEnabledExtraKey:     true,
				OpenAIAutoResetCredit7dThresholdExtraKey: 0.9,
				"codex_7d_used_percent":                  95.0,
				"codex_usage_updated_at":                 now.Format(time.RFC3339),
				"codex_7d_reset_at":                      now.Add(time.Hour).Format(time.RFC3339),
			}
			sample := stub.usage.RateLimit.PrimaryWindow
			sample.UsedPercent = 95
			sample.ResetAt = now.Add(24 * time.Hour).Unix()
			expiry := strings.HasPrefix(mode, "expired-")
			if expiry {
				sample.ResetAt = now.Unix() + 2
				sample.ResetAfterSeconds = 2
			}
			backoff := strings.HasPrefix(mode, "backoff")
			if backoff {
				s.idempotency.cfg.FailedRetryBackoff = 5 * time.Second
				stub.usage.autoResetCandidates[1].ExpiresAt = now.Add(20*time.Minute + 2*time.Second).Format(time.RFC3339)
			}
			autoPath := mode == "raise" || mode == "expired-auto"
			var view *OpenAIResetReservationView
			if !autoPath {
				var err error
				view, err = s.Create(ctx, 12, 20)
				require.NoError(t, err)
			}
			keyA := "openai:reset:cooldown:" + openAIResetIdentity(account)
			keyB := "openai:reset:cooldown:" + shortOpenAIAutoResetHash("subscription-b")
			locks, ok := s.locks.(*fakeLeaderLockCache)
			require.True(t, ok)
			if mode == "swap" {
				require.NoError(t, s.claimConsumptionInterval(ctx, openAIResetIdentity(account)))
				require.NotEmpty(t, locks.heldBy(keyA))
			}
			changed := false
			var prepared atomic.Bool
			withdraw := func() {
				changed = true
				repo.setExtraForTest(OpenAIAutoResetCreditEnabledExtraKey, false)
			}
			repo.onRead = func(caller string) {
				if changed {
					return
				}
				if mode == "backoff-control" {
					row, _ := rows.Get(ctx, 12)
					if row != nil && row.Status == "resetting" {
						withdraw()
					}
				}
				if !prepared.Load() || !strings.HasSuffix(caller, ".resetCredit") {
					return
				}
				switch mode {
				case "swap":
					next, err := base.GetByID(ctx, 12)
					require.NoError(t, err)
					next.Credentials = map[string]any{"chatgpt_account_id": "subscription-b"}
					require.NoError(t, base.Update(ctx, next))
					changed = true
				case "raise":
					repo.setExtraForTest(OpenAIAutoResetCredit7dThresholdExtraKey, 1.0)
					changed = true
				case "withdraw":
					withdraw()
				}
			}
			cache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): "fake-token"}}
			var posts atomic.Int32
			var target atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
					target.Store(r.Header.Get("chatgpt-account-id"))
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"code":"ok","windows_reset":1}`)
			}))
			defer srv.Close()
			factory := func(proxy string) (*req.Client, error) {
				if expiry {
					time.Sleep(time.Until(time.Unix(sample.ResetAt, 0)) + 20*time.Millisecond)
					require.False(t, openAIResetUsageEligible(stub.usage, time.Now()))
					changed = true
				}
				if mode == "backoff" && !changed {
					withdraw()
				}
				prepared.Store(true)
				return newQuotaRedirectingFactory(srv)(proxy)
			}
			real := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, cache, nil), factory, nil)
			real.reservations = s
			q := &finalRecheckQuota{autoResetTestQuota: stub, real: real}
			s.quota = q
			auto := NewOpenAIQuotaAutoResetService(repo, q, s.recoverer, s.idempotency, nil, nil, nil)
			auto.reservations = s
			err := auto.evaluateAccount(ctx, 12)
			t.Logf("%s changed=%t posts=%d target=%v cooldownA=%t cooldownB=%t err=%v", mode, changed, posts.Load(), target.Load(), locks.heldBy(keyA) != "", locks.heldBy(keyB) != "", err)
			require.True(t, changed)
			require.Zero(t, posts.Load())
			require.Empty(t, locks.heldBy(keyB), "a swapped-in subscription's cooldown stays untouched")
			if mode != "swap" {
				require.Empty(t, locks.heldBy(keyA), "nothing was sent, so the cooldown stays free")
			}
			if backoff {
				r, _ := rows.Get(ctx, 12)
				require.Equal(t, "pending", r.Status)
				require.Nil(t, r.AttemptedAt)
				require.True(t, time.Now().Before(view.ExecuteAt))
				time.Sleep(time.Until(view.ExecuteAt) + 20*time.Millisecond)
				_, err = s.Process(ctx, 12)
				require.NoError(t, err)
				r, _ = rows.Get(ctx, 12)
				if r.Status == "completed" {
					require.EqualValues(t, 1, posts.Load())
					return
				}
				if mode == "backoff" {
					// Once the backoff ends the due appointment redeems exactly once,
					// although the automatic opt-in was withdrawn.
					require.NotNil(t, r.NextCheckAt)
					time.Sleep(time.Until(*r.NextCheckAt) + 20*time.Millisecond)
					_, err = s.Process(ctx, 12)
					require.NoError(t, err)
					r, _ = rows.Get(ctx, 12)
					require.EqualValues(t, 1, posts.Load())
					require.Contains(t, []string{"consumed", "completed"}, r.Status)
					return
				}
				_, cancelErr := s.Cancel(ctx, 12, r.ID)
				t.Logf("at due posts=%d status=%s code=%s attempted=%t cancel=%s retry=%s", posts.Load(), r.Status, r.ErrorCode, r.AttemptedAt != nil, infraerrors.Reason(cancelErr), time.Until(*r.NextCheckAt).Round(time.Second))
				require.Nil(t, r.AttemptedAt)
				require.NoError(t, cancelErr)
			}
		})
	}
}
