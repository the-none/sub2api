package service

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type resetRebindRepo struct {
	*autoResetTestAccountRepo
	hook func(string)
}

func (r *resetRebindRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	pc, _, _, _ := runtime.Caller(1)
	if r.hook != nil {
		r.hook(runtime.FuncForPC(pc).Name())
	}
	return r.autoResetTestAccountRepo.GetByID(ctx, id)
}

type resetRebindQuota struct {
	*autoResetTestQuota
	real *OpenAIQuotaService
}

func (q *resetRebindQuota) ResetCreditTargeted(ctx context.Context, id int64, credit, request string) (*OpenAIQuotaResetResult, error) {
	return q.real.ResetCreditTargeted(ctx, id, credit, request)
}

func TestResetRebindAndExpiryBoundaries(t *testing.T) {
	for _, mode := range []string{"manual-stable", "manual-org", "manual-empty", "manual-swap", "empty-to-reserved", "auto-before-lease", "expiry-manual", "expiry-auto", "expiry-early"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			s, rows, base, stub := reservationFixture(t)
			repo := &resetRebindRepo{autoResetTestAccountRepo: base}
			s.accounts = repo
			s.now = time.Now
			now := time.Now().UTC()
			resetAt := now.Add(time.Hour).Unix()
			expiry := strings.HasPrefix(mode, "expiry-")
			if expiry {
				resetAt = now.Unix() + 2
			}
			isAuto := mode == "expiry-auto" || mode == "auto-before-lease"
			early := mode == "expiry-early"
			a := repo.account
			a.Schedulable = isAuto || early
			a.Extra = map[string]any{
				OpenAIAutoResetCreditEnabledExtraKey:     isAuto || early,
				OpenAIAutoResetCredit7dThresholdExtraKey: 0.9,
				"codex_7d_used_percent":                  95.0,
				"codex_usage_updated_at":                 now.Format(time.RFC3339),
				"codex_7d_reset_at":                      now.Add(time.Hour).Format(time.RFC3339),
			}
			sample := stub.usage.RateLimit.PrimaryWindow
			sample.UsedPercent = 95
			sample.ResetAt = resetAt
			sample.ResetAfterSeconds = resetAt - now.Unix()
			if early {
				_, err := s.Create(ctx, 12, 20)
				require.NoError(t, err)
			}
			if mode == "manual-org" {
				a.Credentials = map[string]any{"organization_id": "  subscription-a  "}
			}
			if mode == "manual-empty" || mode == "empty-to-reserved" {
				a.Credentials = map[string]any{}
			}
			keyB := shortOpenAIAutoResetHash("subscription-b")
			if mode == "empty-to-reserved" {
				rows.record = &OpenAIResetReservation{ID: "alias", AccountID: 13, IdentityHash: keyB, Status: "pending", ExpiresAt: now.Add(time.Hour)}
			}
			changed := false
			swap := func() {
				next, err := base.GetByID(ctx, 12)
				require.NoError(t, err)
				next.Credentials = map[string]any{"chatgpt_account_id": "subscription-b"}
				require.NoError(t, base.Update(ctx, next))
				changed = true
			}
			if mode == "auto-before-lease" {
				stub.onQueryUsage = swap
			}
			prepared := false
			repo.hook = func(caller string) {
				if changed {
					return
				}
				if (mode == "empty-to-reserved" || mode == "manual-swap") && strings.HasSuffix(caller, ".prepareUpstreamCall") {
					swap()
				}
				if expiry && prepared && strings.HasSuffix(caller, ".resetCredit") {
					require.Less(t, time.Now().Unix(), resetAt)
					time.Sleep(time.Until(time.Unix(resetAt, 0)) + 20*time.Millisecond)
					require.False(t, openAIResetUsageEligible(stub.usage, time.Now()))
					changed = true
				}
			}
			var posts atomic.Int32
			var target atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost:
					posts.Add(1)
					target.Store(r.Header.Get("chatgpt-account-id"))
					_, _ = io.WriteString(w, `{"code":"ok","windows_reset":1}`)
				case strings.HasSuffix(r.URL.Path, "/usage"):
					_, _ = fmt.Fprintf(w, `{"account_id":%q,"rate_limit":{"primary_window":{"used_percent":95,"limit_window_seconds":604800,"reset_at":%d}}}`, r.Header.Get("chatgpt-account-id"), resetAt)
				default:
					_, _ = io.WriteString(w, `{"available_count":1,"credits":[{"id":"card","expires_at":"2099-01-01T00:00:00Z"}]}`)
				}
			}))
			defer srv.Close()
			factory := func(proxy string) (*req.Client, error) {
				prepared = true
				return newQuotaRedirectingFactory(srv)(proxy)
			}
			cache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(a): "fake-token"}}
			real := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, cache, nil), factory, nil)
			real.reservations = s
			q := &resetRebindQuota{autoResetTestQuota: stub, real: real}
			s.quota = q
			var err error
			if isAuto || early {
				auto := NewOpenAIQuotaAutoResetService(repo, q, s.recoverer, s.idempotency, nil, nil, nil)
				auto.reservations = s
				err = auto.evaluateAccount(ctx, 12)
			} else {
				_, err = real.ResetCredit(ctx, 12)
			}
			locks, ok := s.locks.(*fakeLeaderLockCache)
			require.True(t, ok)
			coolA := locks.heldBy("openai:reset:cooldown:"+shortOpenAIAutoResetHash("subscription-a")) != ""
			coolB := locks.heldBy("openai:reset:cooldown:"+keyB) != ""
			t.Logf("%s trigger=%v posts=%d target=%v cooldownA=%v B=%v reason=%s", mode, changed, posts.Load(), target.Load(), coolA, coolB, infraerrors.Reason(err))
			if mode == "manual-stable" || mode == "manual-org" {
				require.NoError(t, err)
				require.EqualValues(t, 1, posts.Load())
				require.True(t, coolA)
				return
			}
			if mode != "manual-empty" {
				require.True(t, changed)
			}
			require.Zero(t, posts.Load())
			require.False(t, coolA || coolB)
		})
	}
}

// UpdateCredentials models the production whole-document update.
func (r *resetRebindRepo) UpdateCredentials(ctx context.Context, id int64, c map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.account.Credentials = shallowCopyMap(c)
	return nil
}

// conditionalRebindRepo models the production conditional credential write.
type conditionalRebindRepo struct {
	*resetRebindRepo
	applied atomic.Int32
}

func (r *conditionalRebindRepo) UpdateOpenAIOAuthCredentialsIfUnchanged(_ context.Context, id int64, expected map[string]any, proxyID *int64, next map[string]any) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.account.ID != id || !reflect.DeepEqual(r.account.Credentials, expected) || !reflect.DeepEqual(r.account.ProxyID, proxyID) {
		return false, nil
	}
	r.account.Credentials = shallowCopyMap(next)
	r.applied.Add(1)
	return true, nil
}

func TestResetAgentTaskRecoveryKeepsRebinding(t *testing.T) {
	for _, conditional := range []bool{false, true} {
		for _, mode := range []string{"stable", "changed-during-registration", "changed-before-retry", "same-owner-task", "unrelated-edit"} {
			t.Run(fmt.Sprintf("%s/conditional=%t", mode, conditional), func(t *testing.T) {
				testResetAgentTaskRecovery(t, mode, conditional)
			})
		}
	}
}

func testResetAgentTaskRecovery(t *testing.T, mode string, conditional bool) {
	ctx := t.Context()
	s, rows, base, stub := reservationFixture(t)
	rebind := &resetRebindRepo{autoResetTestAccountRepo: base}
	var repo AccountRepository = rebind
	var cas *conditionalRebindRepo
	if conditional {
		cas = &conditionalRebindRepo{resetRebindRepo: rebind}
		repo = cas
	}
	s.accounts = repo
	_, pk, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(pk)
	require.NoError(t, err)
	a := base.account
	a.Credentials["auth_mode"] = OpenAIAuthModeAgentIdentity
	a.Credentials["agent_runtime_id"] = "runtime-a"
	a.Credentials["agent_private_key"] = base64.StdEncoding.EncodeToString(der)
	a.Credentials["task_id"] = "task-a"
	replacement := shallowCopyMap(a.Credentials)
	replacement["chatgpt_account_id"] = "subscription-b"
	replacement["agent_runtime_id"] = "runtime-b"
	replacement["task_id"] = "task-b"
	view, err := s.Create(ctx, 12, 20)
	require.NoError(t, err)
	s.now = func() time.Time { return view.ExecuteAt }
	var posts, registrations atomic.Int32
	var changed atomic.Bool
	var lastTarget atomic.Value
	swap := func() {
		base.mu.Lock()
		base.account.Credentials = shallowCopyMap(replacement)
		base.mu.Unlock()
		changed.Store(true)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/task/register") {
			registrations.Add(1)
			switch mode {
			case "changed-during-registration":
				swap()
			case "same-owner-task", "unrelated-edit":
				// Another worker recovers the same owner's task, or an
				// administrator edits an unrelated setting, meanwhile.
				base.mu.Lock()
				next := shallowCopyMap(base.account.Credentials)
				if mode == "same-owner-task" {
					next["task_id"] = "task-a-other"
				} else {
					next["model_mapping"] = map[string]any{"gpt-x": "gpt-y"}
				}
				base.account.Credentials = next
				base.mu.Unlock()
			}
			_, _ = io.WriteString(w, `{"task_id":"task-a-recovered"}`)
			return
		}
		lastTarget.Store(r.Header.Get("chatgpt-account-id"))
		if posts.Add(1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":"invalid_task_id"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":"ok","windows_reset":1}`)
	}))
	defer srv.Close()
	old := openAIAgentIdentityAuthAPIBaseURL
	openAIAgentIdentityAuthAPIBaseURL = srv.URL
	defer func() { openAIAgentIdentityAuthAPIBaseURL = old }()
	rebind.hook = func(caller string) {
		if mode == "changed-before-retry" && registrations.Load() == 1 && !changed.Load() && strings.HasSuffix(caller, ".resetCredit") {
			swap()
		}
	}
	real := NewOpenAIQuotaService(repo, nil, nil, newQuotaRedirectingFactory(srv), nil)
	real.reservations = s
	s.quota = &resetRebindQuota{autoResetTestQuota: stub, real: real}
	_, err = s.Process(ctx, 12)
	require.NoError(t, err)
	final, err := base.GetByID(ctx, 12)
	require.NoError(t, err)
	r, _ := rows.Get(ctx, 12)
	t.Logf("agent=%s changed=%t register=%d posts=%d dest=%v stored=%s status=%s reason=%s", mode, changed.Load(), registrations.Load(), posts.Load(), lastTarget.Load(), final.GetCredential("chatgpt_account_id"), r.Status, r.ErrorCode)
	switch mode {
	case "stable", "same-owner-task", "unrelated-edit":
		require.EqualValues(t, 1, registrations.Load())
		require.EqualValues(t, 2, posts.Load())
		require.Equal(t, "completed", r.Status)
		require.Equal(t, "subscription-a", final.GetCredential("chatgpt_account_id"))
		wantTask := map[string]string{"stable": "task-a-recovered", "same-owner-task": "task-a-other", "unrelated-edit": "task-a-recovered"}[mode]
		require.Equal(t, wantTask, final.GetCredential("task_id"))
		if mode == "unrelated-edit" {
			require.NotNil(t, final.Credentials["model_mapping"], "an unrelated edit must survive the task write-back")
		}
		if cas != nil && mode != "same-owner-task" {
			require.EqualValues(t, 1, cas.applied.Load())
		}
		return
	}
	require.True(t, changed.Load())
	require.Equal(t, "subscription-b", final.GetCredential("chatgpt_account_id"))
	require.EqualValues(t, 1, posts.Load())
}
