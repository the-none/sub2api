package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type recoveryOwnerRepo struct {
	AccountRepository
	mu      sync.Mutex
	current *Account
	applied int
}

func (s *recoveryOwnerRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneAgentIdentityTestAccount(s.current), nil
}
func (s *recoveryOwnerRepo) UpdateCredentials(_ context.Context, id int64, cred map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current.Credentials = shallowCopyMap(cred)
	s.applied++
	return nil
}
func (s *recoveryOwnerRepo) UpdateOpenAIOAuthCredentialsIfUnchanged(_ context.Context, id int64, expected map[string]any, pid *int64, next map[string]any) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !reflect.DeepEqual(expected, s.current.Credentials) || !reflect.DeepEqual(pid, s.current.ProxyID) {
		return false, nil
	}
	s.current.Credentials = shallowCopyMap(next)
	s.applied++
	return true, nil
}

type recoveryOwnerReply struct {
	io.Reader
	onClose func()
}

func (r *recoveryOwnerReply) Close() error { r.onClose(); return nil }
func TestAgentTaskRecoveryRefusesOwnerChange(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, m := range []string{"stable", "before-recovery", "before-disabled", "during-registration", "same-owner", "unrelated", "changed-key", "changed-runtime", "changed-proxy"} {
		t.Run(m, func(t *testing.T) {
			key, pk := newTestAgentIdentityKey(t)
			_, otherPK := newTestAgentIdentityKey(t)
			account := &Account{ID: 23, Name: "agent", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{
				"auth_mode": OpenAIAuthModeAgentIdentity, "agent_runtime_id": key.runtimeID, "agent_private_key": pk,
				"task_id": "task-old", "chatgpt_account_id": "account-A"}}
			repo := &recoveryOwnerRepo{current: cloneAgentIdentityTestAccount(account)}
			var registered atomic.Int32
			change := func() {
				repo.mu.Lock()
				defer repo.mu.Unlock()
				c := repo.current.Credentials
				switch m {
				case "before-recovery", "before-disabled", "during-registration":
					c["agent_runtime_id"] = "runtime-b"
					c["agent_private_key"] = otherPK
					c["task_id"] = "task-b"
					c["chatgpt_account_id"] = "account-B"
					if m == "before-disabled" {
						repo.current.Status = StatusDisabled
						repo.current.Schedulable = false
					}
				case "same-owner":
					c["task_id"] = "task-other"
				case "unrelated":
					c["label"] = "edited"
				case "changed-key":
					c["agent_private_key"] = otherPK
				case "changed-runtime":
					c["agent_runtime_id"] = "another-runtime"
				case "changed-proxy":
					proxy := int64(33)
					repo.current.ProxyID = &proxy
				}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				registered.Add(1)
				change()
				_, _ = io.WriteString(w, `{"task_id":"task-new"}`)
			}))
			defer srv.Close()
			old := openAIAgentIdentityAuthAPIBaseURL
			openAIAgentIdentityAuthAPIBaseURL = srv.URL
			defer func() { openAIAgentIdentityAuthAPIBaseURL = old }()
			first := &recoveryOwnerReply{Reader: strings.NewReader(`{"error":{"code":"invalid_task_id"}}`), onClose: func() {
				if strings.HasPrefix(m, "before-") {
					change()
				}
			}}
			result := `{"id":"resp-1","object":"response","model":"gpt-5.4","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				{StatusCode: 401, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: first},
				{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(result))},
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: upstream}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			body := `{"model":"gpt-5.4","instructions":"Reply OK","input":[],"stream":false}`
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			_, err := svc.Forward(t.Context(), c, account, []byte(body))
			stored, _ := repo.GetByID(t.Context(), 23)
			var owners, tasks []string
			for _, req := range upstream.requests {
				owners = append(owners, req.Header.Get("Chatgpt-Account-Id"))
				tasks = append(tasks, decodeAgentAssertionTask(t, req.Header.Get("Authorization")))
			}
			t.Logf("%s registered=%d updates=%d owners=%v tasks=%v stored=%s active=%v fail=%v", m, registered.Load(), repo.applied, owners, tasks, stored.GetCredential("chatgpt_account_id"), stored.IsActive(), err != nil)
			switch m {
			case "before-recovery", "before-disabled", "during-registration", "changed-key", "changed-runtime":
				require.Len(t, upstream.requests, 1)
				require.Error(t, err)
				require.Zero(t, repo.applied)
			case "same-owner":
				require.NoError(t, err)
				require.Equal(t, "task-other", tasks[1])
				require.Zero(t, repo.applied)
			default:
				require.NoError(t, err)
				require.Equal(t, "task-new", tasks[1])
				require.Equal(t, 1, repo.applied)
				if m == "unrelated" {
					require.Equal(t, "edited", stored.GetCredential("label"))
				}
			}
		})
	}
}

func TestResetUsageIdentityAcrossOrgFallback(t *testing.T) {
	for _, mode := range []string{"stable", "org-manual", "org-auto", "org-reservation", "org-reservation-same", "org-reservation-due", "org-missing", "ordinary-contradiction", "ordinary-missing", "rebind", "retry-rebind", "retry-same-cycle", "retry-stale"} {
		t.Run(mode, func(t *testing.T) {
			s, _, base, _ := reservationFixture(t)
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Second)
			a := base.account
			a.Schedulable = true
			a.Extra = map[string]any{
				OpenAIAutoResetCreditEnabledExtraKey:     true,
				OpenAIAutoResetCredit7dThresholdExtraKey: 0.9,
				"codex_7d_used_percent":                  92.0,
				"codex_usage_updated_at":                 now.Format(time.RFC3339),
				"codex_7d_reset_at":                      now.Add(24 * time.Hour).Format(time.RFC3339),
			}
			if strings.HasPrefix(mode, "org-") {
				a.Credentials = map[string]any{"organization_id": " org-1 "}
			}
			var queries, posts atomic.Int32
			var target atomic.Value
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				id := r.Header.Get("chatgpt-account-id")
				switch {
				case r.Method == http.MethodPost:
					posts.Add(1)
					target.Store(id)
					_, _ = io.WriteString(w, `{"code":"ok","windows_reset":1}`)
				case strings.HasSuffix(r.URL.Path, "/usage"):
					num := queries.Add(1)
					reported := id
					if id == "org-1" && mode != "org-reservation-same" && (mode != "org-reservation-due" || num > 1) {
						reported = "canonical-account-id"
					}
					if mode == "ordinary-contradiction" {
						reported = "subscription-b"
					}
					if strings.HasSuffix(mode, "-missing") {
						reported = ""
					}
					if (mode == "rebind" || strings.HasPrefix(mode, "retry-")) && num == 1 {
						base.mu.Lock()
						base.account.Credentials = map[string]any{"chatgpt_account_id": "subscription-b"}
						if mode == "retry-stale" {
							base.account.Extra["codex_7d_used_percent"] = 15.0
						}
						base.mu.Unlock()
					}
					_, _ = fmt.Fprintf(w, `{"account_id":%q,"rate_limit":{"allowed":true,"primary_window":{"used_percent":95,"limit_window_seconds":604800,"reset_at":%d}},"rate_limit_reset_credits":{"available_count":1}}`, reported, now.Add(24*time.Hour).Unix())
				default:
					_, _ = fmt.Fprintf(w, `{"available_count":1,"credits":[{"id":"card-%s","expires_at":%q}]}`, id, now.Add(time.Hour).Format(time.RFC3339))
				}
			}))
			defer server.Close()
			cache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(a): "fake-token"}}
			q := NewOpenAIQuotaService(base, nil, NewOpenAITokenProvider(base, cache, nil), newQuotaRedirectingFactory(server), nil)
			q.reservations = s
			s.quota = q
			auto := NewOpenAIQuotaAutoResetService(base, q, s.recoverer, s.idempotency, nil, nil, nil)
			auto.reservations = s
			if mode == "retry-same-cycle" {
				seed := &OpenAIQuotaUsage{RateLimit: &OpenAIRateLimit{PrimaryWindow: &OpenAIRateLimitWindow{LimitWindowSeconds: 604800, ResetAt: now.Add(24 * time.Hour).Unix()}}}
				base.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, &OpenAIAutoResetCreditState{Status: OpenAIAutoResetStatusFailed, AttemptCreditHash: shortOpenAIAutoResetHash("card-subscription-a"), AttemptCycleHash: shortOpenAIAutoResetHash(openAIAutoResetCycleSeed(seed)), AttemptUnconfirmed: true})
			}
			var err error
			switch {
			case mode == "org-manual":
				_, err = q.ResetCredit(ctx, 12)
			case strings.HasPrefix(mode, "org-reservation"):
				view, e := s.Create(ctx, 12, 20)
				err = e
				if mode == "org-reservation-due" && err == nil {
					s.now = func() time.Time { return view.ExecuteAt }
					_, err = s.Process(ctx, 12)
					row, _ := s.repo.Get(ctx, 12)
					t.Logf("org-due status=%s reason=%s posts=%d", row.Status, row.ErrorCode, posts.Load())
					require.EqualValues(t, 1, posts.Load())
				}
			default:
				err = auto.evaluateAccount(ctx, 12)
			}
			logState := func(label string) {
				st := base.stateForTest()
				status, reason := "", ""
				if st != nil {
					status = st.Status
					reason = st.ErrorCode
				}
				a, _ := base.GetByID(ctx, 12)
				t.Logf("%s %s reads=%d posts=%d target=%v status=%s code=%s err=%s pct=%.0f", mode, label, queries.Load(), posts.Load(), target.Load(), status, reason, infraerrors.Reason(err), readOpenAIQuotaUsedPercent(a.Extra, "7d"))
			}
			logState("first")
			if mode == "rebind" || strings.HasPrefix(mode, "retry-") {
				if strings.HasPrefix(mode, "retry-") {
					err = auto.evaluateAccount(ctx, 12)
					logState("next")
					if mode == "retry-stale" {
						base.setExtraForTest("codex_usage_updated_at", now.Add(-11*time.Minute).Format(time.RFC3339))
						err = auto.evaluateAccount(ctx, 12)
						logState("after TTL")
						require.EqualValues(t, 1, posts.Load())
						return
					}
				}
				if mode == "retry-rebind" {
					require.EqualValues(t, 1, posts.Load())
					require.Equal(t, "subscription-b", target.Load())
					return
				}
				if mode == "rebind" {
					require.Zero(t, posts.Load())
				}
			} else if mode == "ordinary-contradiction" {
				t.Log("conflicting account_id supplied in mock usage response")
			} else {
				require.NoError(t, err)
				if !strings.HasPrefix(mode, "org-reservation") {
					require.EqualValues(t, 1, posts.Load())
				}
			}
		})
	}
}
