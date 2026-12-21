package service

import (
	"context"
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
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type shadowRecoveryRepo struct {
	AccountRepository
	mu      sync.Mutex
	current *Account
	shadow  *Account
	applied int
}

func (s *shadowRecoveryRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shadow != nil && id == s.shadow.ID {
		return cloneAgentIdentityTestAccount(s.shadow), nil
	}
	if id != s.current.ID {
		return nil, ErrAccountNotFound
	}
	return cloneAgentIdentityTestAccount(s.current), nil
}
func (s *shadowRecoveryRepo) UpdateCredentials(_ context.Context, id int64, cred map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current.Credentials = shallowCopyMap(cred)
	s.applied++
	return nil
}
func (s *shadowRecoveryRepo) UpdateOpenAIOAuthCredentialsIfUnchanged(_ context.Context, id int64, expected map[string]any, pid *int64, next map[string]any) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !reflect.DeepEqual(expected, s.current.Credentials) || !reflect.DeepEqual(pid, s.current.ProxyID) {
		return false, nil
	}
	s.current.Credentials = shallowCopyMap(next)
	s.applied++
	return true, nil
}

type shadowRecoveryReply struct {
	io.Reader
	onClose func()
}

func (r *shadowRecoveryReply) Close() error { r.onClose(); return nil }

type shadowRecoveryUpstream struct {
	*httpUpstreamRecorder
	t *testing.T
}

func (u *shadowRecoveryUpstream) Do(request *http.Request, proxy string, id int64, limit int) (*http.Response, error) {
	response, err := u.httpUpstreamRecorder.Do(request, proxy, id, limit)
	if len(u.requests) == 2 && decodeAgentAssertionTask(u.t, request.Header.Get("Authorization")) == "task-old" {
		response.StatusCode = http.StatusUnauthorized
		response.Body = io.NopCloser(strings.NewReader(`{"error":{"code":"invalid_task_id"}}`))
	}
	return response, err
}
func (u *shadowRecoveryUpstream) DoWithTLS(request *http.Request, proxy string, id int64, limit int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(request, proxy, id, limit)
}

func TestShadowAgentTaskRecoveryFollowsSigningOwner(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, m := range []string{"stable", "before-recovery", "before-disabled", "before-same-owner", "before-runtime", "before-key", "during-registration", "parent-stable", "parent-rebind"} {
		t.Run(m, func(t *testing.T) {
			key, pk := newTestAgentIdentityKey(t)
			_, otherPK := newTestAgentIdentityKey(t)
			account := &Account{ID: 23, Name: "agent", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{
				"auth_mode": OpenAIAuthModeAgentIdentity, "agent_runtime_id": key.runtimeID, "agent_private_key": pk,
				"task_id": "task-old", "chatgpt_account_id": "account-A"}}
			repo := &shadowRecoveryRepo{current: cloneAgentIdentityTestAccount(account)}
			shadow := &Account{ID: 24, ParentAccountID: &account.ID, QuotaDimension: QuotaDimensionSpark,
				Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 1,
				Credentials: map[string]any{"model_mapping": defaultSparkShadowModelMapping()}}
			repo.shadow = shadow
			require.True(t, parentHealthyForShadow(shadow, func(id int64) *Account { return account }))
			var registered atomic.Int32
			change := func() {
				repo.mu.Lock()
				defer repo.mu.Unlock()
				c := repo.current.Credentials
				switch m {
				case "before-recovery", "before-disabled", "during-registration", "parent-rebind":
					c["agent_runtime_id"] = "runtime-b"
					c["agent_private_key"] = otherPK
					c["task_id"] = "task-b"
					c["chatgpt_account_id"] = "account-B"
					if m == "before-disabled" {
						repo.current.Status = StatusDisabled
						repo.current.Schedulable = false
					}
				case "before-same-owner":
					c["task_id"] = "task-other"
				case "unrelated":
					c["label"] = "edited"
				case "before-key":
					c["agent_private_key"] = otherPK
				case "before-runtime":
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
			first := &shadowRecoveryReply{Reader: strings.NewReader(`{"error":{"code":"invalid_task_id"}}`), onClose: func() {
				if strings.HasPrefix(m, "before-") || m == "parent-rebind" {
					change()
				}
			}}
			result := `{"id":"resp-1","object":"response","model":"gpt-5.3-codex-spark","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				{StatusCode: 401, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: first},
				{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(result))},
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: &shadowRecoveryUpstream{httpUpstreamRecorder: upstream, t: t}}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			body := `{"model":"gpt-5.3-codex-spark","instructions":"Reply OK","input":[],"stream":false}`
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			selected := shadow
			if strings.HasPrefix(m, "parent-") {
				selected = account
			}
			_, err := svc.Forward(t.Context(), c, selected, []byte(body))
			stored, _ := repo.GetByID(t.Context(), 23)
			var owners, tasks []string
			for _, req := range upstream.requests {
				owners = append(owners, req.Header.Get("Chatgpt-Account-Id"))
				tasks = append(tasks, decodeAgentAssertionTask(t, req.Header.Get("Authorization")))
			}
			t.Logf("%s registered=%d updates=%d owners=%v tasks=%v stored=%s active=%v fail=%v", m, registered.Load(), repo.applied, owners, tasks, stored.GetCredential("chatgpt_account_id"), stored.IsActive(), err != nil)
			eligible := parentHealthyForShadow(shadow, func(id int64) *Account { return stored })
			t.Logf("eligible=%v", eligible)
			if len(upstream.bodies) == 2 {
				require.Equal(t, string(upstream.bodies[0]), string(upstream.bodies[1]))
			}
			switch m {
			case "before-recovery", "before-disabled", "before-key", "before-runtime", "during-registration", "parent-rebind":
				require.Len(t, upstream.requests, 1)
				require.Error(t, err)
			case "before-same-owner":
				require.NoError(t, err)
				require.Equal(t, []string{"task-old", "task-other"}, tasks)
				require.Zero(t, repo.applied)
			default:
				require.NoError(t, err)
				require.Equal(t, []string{"task-old", "task-new"}, tasks)
				require.EqualValues(t, 1, registered.Load())
				require.Equal(t, 1, repo.applied)
			}
		})
	}
}

// Raw lowercase header keys, as WS header maps may carry them (variables keep
// staticcheck from canonicalizing them away).
var (
	rawAuthorizationHeader = "authorization"
	rawAccountHeader       = "chatgpt-account-id"
)

func TestShadowAgentTaskRecoveryEvidenceBoundaries(t *testing.T) {
	key, pk := newTestAgentIdentityKey(t)
	_, otherPK := newTestAgentIdentityKey(t)
	parentID := int64(23)
	newParent := func() *Account {
		return &Account{ID: parentID, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true,
			Credentials: map[string]any{"auth_mode": OpenAIAuthModeAgentIdentity, "agent_runtime_id": key.runtimeID,
				"agent_private_key": pk, "task_id": "task-old", "chatgpt_account_id": "account-A"}}
	}
	shadow := &Account{ID: 24, ParentAccountID: &parentID, QuotaDimension: QuotaDimensionSpark, Platform: PlatformOpenAI,
		Type: AccountTypeOAuth, Status: StatusActive, Credentials: map[string]any{"model_mapping": defaultSparkShadowModelMapping()}}
	signed := func(t *testing.T) http.Header {
		signer, err := agentIdentityKeyFromAccount(newParent())
		require.NoError(t, err)
		assertion, err := buildAgentAssertion(signer, time.Now())
		require.NoError(t, err)
		// Lowercase keys, as raw WS header maps may carry them.
		return http.Header{rawAuthorizationHeader: {assertion}, rawAccountHeader: {"account-A"}}
	}

	for _, tc := range []struct {
		name    string
		mutate  func(*Account)
		headers func(*testing.T) http.Header
		wantErr error
	}{
		{name: "no-evidence", headers: func(*testing.T) http.Header { return nil }, wantErr: errAgentIdentityShadowRecoveryUnverified},
		{name: "bearer-only", headers: func(*testing.T) http.Header { return http.Header{"Authorization": {"Bearer token"}} }, wantErr: errAgentIdentityShadowRecoveryUnverified},
		{name: "malformed-assertion", headers: func(*testing.T) http.Header {
			return http.Header{"Authorization": {"AgentAssertion !!!"}}
		}, wantErr: errAgentIdentityShadowRecoveryUnverified},
		{name: "forged-signature", headers: func(t *testing.T) http.Header {
			h := signed(t)
			forger, err := agentIdentityKeyFromAccount(&Account{Credentials: map[string]any{"agent_runtime_id": key.runtimeID, "agent_private_key": otherPK, "task_id": "task-old"}})
			require.NoError(t, err)
			assertion, err := buildAgentAssertion(forger, time.Now())
			require.NoError(t, err)
			h[rawAuthorizationHeader] = []string{assertion}
			return h
		}, wantErr: errAgentIdentityChangedDuringTaskRecovery},
		{name: "other-subscription-header", headers: func(t *testing.T) http.Header {
			h := signed(t)
			h[rawAccountHeader] = []string{"account-B"}
			return h
		}, wantErr: errAgentIdentityChangedDuringTaskRecovery},
		{name: "same-owner-disabled", mutate: func(a *Account) { a.Status = StatusDisabled }, headers: signed, wantErr: errAgentIdentityChangedDuringTaskRecovery},
		{name: "same-owner-cooling-down", mutate: func(a *Account) {
			until := time.Now().Add(time.Minute)
			a.TempUnschedulableUntil = &until
		}, headers: signed, wantErr: errAgentIdentityChangedDuringTaskRecovery},
		{name: "same-owner-task-already-replaced", mutate: func(a *Account) { a.Credentials["task_id"] = "task-other" }, headers: signed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := newParent()
			if tc.mutate != nil {
				tc.mutate(parent)
			}
			repo := &shadowRecoveryRepo{current: parent, shadow: shadow}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo}
			retryCtx, err := svc.recoverAgentIdentityTaskForRequest(t.Context(), shadow, tc.headers(t))
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Nil(t, retryCtx.Value(agentIdentityShadowSignerContextKey{}))
			} else {
				require.NoError(t, err)
				require.NotNil(t, retryCtx.Value(agentIdentityShadowSignerContextKey{}))
			}
			require.Zero(t, repo.applied)
		})
	}

	t.Run("snapshot-entry-refuses-shadow", func(t *testing.T) {
		repo := &shadowRecoveryRepo{current: newParent(), shadow: shadow}
		svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo}
		require.ErrorIs(t, svc.recoverAgentIdentityTask(t.Context(), shadow, "task-old"), errAgentIdentityShadowRecoveryUnverified)
		require.ErrorIs(t, ensureAgentIdentityTaskForAccount(t.Context(), repo, nil, &sync.Mutex{}, shadow, "task-old"), errAgentIdentityShadowRecoveryUnverified)
	})

	t.Run("retry-bound-to-verified-signer", func(t *testing.T) {
		// Another worker already stored a new task for the same owner, so the
		// recovery reuses it without registering.
		refreshed := newParent()
		refreshed.Credentials["task_id"] = "task-other"
		repo := &shadowRecoveryRepo{current: refreshed, shadow: shadow}
		svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo}
		sent := signed(t)
		evidence := agentIdentitySigningEvidenceFromHeaders(sent)
		require.NotNil(t, evidence)
		require.True(t, agentIdentityShadowParentMatches(newParent(), evidence))
		retryCtx, err := svc.recoverAgentIdentityTaskForRequest(t.Context(), shadow, sent)
		require.NoError(t, err)

		// Same owner with a newer task: headers build.
		_, err = svc.buildOpenAIAuthenticationHeaders(retryCtx, shadow, "")
		require.NoError(t, err)
		require.NoError(t, resolveAndSetOpenAIChatGPTAccountHeaders(retryCtx, repo, http.Header{}, shadow))
		// Without the binding nothing is checked (first attempts).
		require.NoError(t, checkAgentIdentityShadowSigner(t.Context(), shadow, &Account{}))
		// Non-shadow accounts are never bound.
		require.NoError(t, checkAgentIdentityShadowSigner(retryCtx, newParent(), &Account{}))

		for name, mutate := range map[string]func(*Account){
			"other-key":     func(a *Account) { a.Credentials["agent_private_key"] = otherPK },
			"other-runtime": func(a *Account) { a.Credentials["agent_runtime_id"] = "runtime-b" },
			"other-account": func(a *Account) { a.Credentials["chatgpt_account_id"] = "account-B" },
			"disabled":      func(a *Account) { a.Status = StatusDisabled },
			"not-agent":     func(a *Account) { delete(a.Credentials, "auth_mode") },
		} {
			t.Run(name, func(t *testing.T) {
				parent := newParent()
				mutate(parent)
				repo.mu.Lock()
				repo.current = parent
				repo.mu.Unlock()
				_, err := svc.buildOpenAIAuthenticationHeaders(retryCtx, shadow, "token")
				require.ErrorIs(t, err, errAgentIdentityChangedDuringTaskRecovery)
				_, err = svc.refreshOpenAIAgentIdentityHeaders(retryCtx, shadow, http.Header{})
				require.ErrorIs(t, err, errAgentIdentityChangedDuringTaskRecovery)
				require.ErrorIs(t, resolveAndSetOpenAIChatGPTAccountHeaders(retryCtx, repo, http.Header{}, shadow), errAgentIdentityChangedDuringTaskRecovery)
			})
		}
	})

	t.Run("recovered-error-retry-context", func(t *testing.T) {
		var nilErr *agentIdentityTaskRecoveredError
		require.Equal(t, t.Context(), nilErr.retryContext(t.Context()))
		require.Equal(t, t.Context(), (&agentIdentityTaskRecoveredError{}).retryContext(t.Context()))
		evidence := agentIdentitySigningEvidenceFromHeaders(signed(t))
		bound := (&agentIdentityTaskRecoveredError{signer: evidence}).retryContext(t.Context())
		require.Same(t, evidence, bound.Value(agentIdentityShadowSignerContextKey{}))
	})
}
