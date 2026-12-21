package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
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

type shadowRetryRepo struct {
	AccountRepository
	mu         sync.Mutex
	current    *Account
	shadow     *Account
	applied    int
	beforeRead func(string)
}

func (s *shadowRetryRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	if s.beforeRead != nil && id == s.current.ID {
		pc, _, _, _ := runtime.Caller(2)
		s.beforeRead(runtime.FuncForPC(pc).Name())
	}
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
func (s *shadowRetryRepo) UpdateCredentials(_ context.Context, id int64, cred map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current.Credentials = shallowCopyMap(cred)
	s.applied++
	return nil
}
func (s *shadowRetryRepo) UpdateOpenAIOAuthCredentialsIfUnchanged(_ context.Context, id int64, expected map[string]any, pid *int64, next map[string]any) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !reflect.DeepEqual(expected, s.current.Credentials) || !reflect.DeepEqual(pid, s.current.ProxyID) {
		return false, nil
	}
	s.current.Credentials = shallowCopyMap(next)
	s.applied++
	return true, nil
}

type shadowRetryReply struct {
	io.Reader
	onClose func()
}

func (r *shadowRetryReply) Close() error { r.onClose(); return nil }

type shadowRetryUpstream struct {
	*httpUpstreamRecorder
	t *testing.T
}

func (u *shadowRetryUpstream) Do(request *http.Request, proxy string, id int64, limit int) (*http.Response, error) {
	response, err := u.httpUpstreamRecorder.Do(request, proxy, id, limit)
	if len(u.requests) == 2 && decodeAgentAssertionTask(u.t, request.Header.Get("Authorization")) == "task-old" {
		response.StatusCode = http.StatusUnauthorized
		response.Body = io.NopCloser(strings.NewReader(`{"error":{"code":"invalid_task_id"}}`))
	}
	return response, err
}
func (u *shadowRetryUpstream) DoWithTLS(request *http.Request, proxy string, id int64, limit int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(request, proxy, id, limit)
}

func TestShadowAgentTaskRetryStaysWithVerifiedSigner(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, m := range []string{"stable", "before-recovery", "during-registration", "during-disable", "during-cooldown", "after-swap", "after-disabled", "after-disable-only", "after-same-owner"} {
		t.Run(m, func(t *testing.T) {
			key, pk := newTestAgentIdentityKey(t)
			_, otherPK := newTestAgentIdentityKey(t)
			account := &Account{ID: 23, Name: "agent", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{
				"auth_mode": OpenAIAuthModeAgentIdentity, "agent_runtime_id": key.runtimeID, "agent_private_key": pk,
				"task_id": "task-old", "chatgpt_account_id": "account-A"}}
			repo := &shadowRetryRepo{current: cloneAgentIdentityTestAccount(account)}
			shadow := &Account{ID: 24, ParentAccountID: &account.ID, QuotaDimension: QuotaDimensionSpark,
				Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 1,
				Credentials: map[string]any{"model_mapping": defaultSparkShadowModelMapping()}}
			repo.shadow = shadow
			require.True(t, parentHealthyForShadow(shadow, func(id int64) *Account { return account }))
			var registered atomic.Int32
			var firstFailed, changed atomic.Bool
			change := func() {
				repo.mu.Lock()
				defer repo.mu.Unlock()
				c := repo.current.Credentials
				switch m {
				case "before-recovery", "during-registration", "after-swap", "after-disabled":
					c["agent_runtime_id"] = "runtime-b"
					c["agent_private_key"] = otherPK
					c["task_id"] = "task-b"
					c["chatgpt_account_id"] = "account-B"
					if m == "after-disabled" {
						repo.current.Status = StatusDisabled
						repo.current.Schedulable = false
					}
				case "after-same-owner":
					c["task_id"] = "task-other"
				case "during-disable", "after-disable-only":
					repo.current.Status = StatusDisabled
				case "during-cooldown":
					until := time.Now().Add(time.Hour)
					repo.current.TempUnschedulableUntil = &until
				}
				changed.Store(true)
			}
			repo.beforeRead = func(caller string) {
				if firstFailed.Load() && !changed.Load() && strings.HasPrefix(m, "after-") && strings.HasSuffix(caller, ".buildOpenAIAuthenticationHeaders") {
					change()
				}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				registered.Add(1)
				if strings.HasPrefix(m, "during-") {
					change()
				}
				_, _ = io.WriteString(w, `{"task_id":"task-new"}`)
			}))
			defer srv.Close()
			old := openAIAgentIdentityAuthAPIBaseURL
			openAIAgentIdentityAuthAPIBaseURL = srv.URL
			defer func() { openAIAgentIdentityAuthAPIBaseURL = old }()
			first := &shadowRetryReply{Reader: strings.NewReader(`{"error":{"code":"invalid_task_id"}}`), onClose: func() {
				firstFailed.Store(true)
				if strings.HasPrefix(m, "before-") {
					change()
				}
			}}
			result := `{"id":"resp-1","object":"response","model":"gpt-5.3-codex-spark","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				{StatusCode: 401, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: first},
				{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(result))},
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: &shadowRetryUpstream{httpUpstreamRecorder: upstream, t: t}}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			body := `{"model":"gpt-5.3-codex-spark","instructions":"Reply OK","input":[],"stream":false}`
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			_, err := svc.Forward(t.Context(), c, shadow, []byte(body))
			stored, _ := repo.GetByID(t.Context(), 23)
			var owners, tasks []string
			for _, req := range upstream.requests {
				owners = append(owners, req.Header.Get("Chatgpt-Account-Id"))
				tasks = append(tasks, decodeAgentAssertionTask(t, req.Header.Get("Authorization")))
			}
			t.Logf("%s registered=%d updates=%d owners=%v tasks=%v stored=%s active=%v fail=%v", m, registered.Load(), repo.applied, owners, tasks, stored.GetCredential("chatgpt_account_id"), stored.IsActive(), err != nil)
			eligible := parentHealthyForShadow(shadow, func(id int64) *Account { return stored })
			t.Logf("eligible=%v changed=%v", eligible, changed.Load())
			if m != "stable" {
				require.True(t, changed.Load())
			}
			if len(upstream.bodies) == 2 {
				require.Equal(t, string(upstream.bodies[0]), string(upstream.bodies[1]))
			}
			switch m {
			case "before-recovery", "during-registration", "during-disable", "during-cooldown", "after-swap", "after-disabled", "after-disable-only":
				require.Len(t, upstream.requests, 1)
				require.Error(t, err)
			case "after-same-owner":
				require.NoError(t, err)
				require.Equal(t, []string{"task-old", "task-other"}, tasks)
				require.Equal(t, 1, repo.applied)
			default:
				require.NoError(t, err)
				require.Equal(t, []string{"task-old", "task-new"}, tasks)
				require.EqualValues(t, 1, registered.Load())
				require.Equal(t, 1, repo.applied)
			}
		})
	}
}

// Use a real connection pool with a scripted dialer. Dial 1 is a successful
// ingress acquire. Dials 2 and 4 are pool prewarms. Dial 3 is the failed
// foreground reconnect of that same ingress session.
type shadowRetryDialer struct {
	n             atomic.Int32
	staged        chan struct{}
	release       chan struct{}
	finished      chan struct{}
	repo          *shadowRetryRepo
	failedHeaders http.Header
}

func (d *shadowRetryDialer) Dial(ctx context.Context, url string, headers http.Header, proxy string) (openAIWSClientConn, int, http.Header, error) {
	switch d.n.Add(1) {
	case 2:
		close(d.staged)
		select {
		case <-d.release:
		case <-ctx.Done():
			return nil, 0, nil, ctx.Err()
		}
	case 3:
		d.failedHeaders = cloneHeader(headers)
		d.repo.mu.Lock()
		next := shallowCopyMap(d.repo.current.Credentials)
		next["task_id"] = "task-other"
		d.repo.current.Credentials = next
		d.repo.mu.Unlock()
		close(d.release)
		select {
		case <-d.finished:
		case <-ctx.Done():
			return nil, 0, nil, ctx.Err()
		}
		return nil, 401, nil, &openAIWSHandshakeError{Body: []byte(`{"error":{"code":"invalid_task_id"}}`)}
	case 4:
		close(d.finished)
	}
	return &openAIWSFakeConn{}, 101, nil, nil
}

func TestShadowAgentTaskRecoveryUsesFailedDialSigner(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 5
	cfg.Gateway.OpenAIWS.MinIdlePerAccount = 3
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 4
	cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 2
	key, pk := newTestAgentIdentityKey(t)
	parent := &Account{ID: 23, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Credentials: map[string]any{
		"auth_mode": OpenAIAuthModeAgentIdentity, "agent_runtime_id": key.runtimeID, "agent_private_key": pk,
		"task_id": "task-old", "chatgpt_account_id": "account-A"}}
	shadow := &Account{ID: 24, ParentAccountID: &parent.ID, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 5, QuotaDimension: QuotaDimensionSpark, Credentials: map[string]any{"model_mapping": defaultSparkShadowModelMapping()}}
	repo := &shadowRetryRepo{current: parent, shadow: shadow}
	service := &OpenAIGatewayService{cfg: cfg, accountRepo: repo}
	pool := newOpenAIWSConnPool(cfg)
	defer pool.Close()
	d := &shadowRetryDialer{staged: make(chan struct{}), release: make(chan struct{}), finished: make(chan struct{}), repo: repo}
	pool.setClientDialerForTest(d)
	// Same factory lifetime as ProxyResponsesWebSocketFromClient: prewarms
	// reuse it, so only the dial error can name the failed dial's signer.
	req := openAIWSAcquireRequest{
		Account: shadow, WSURL: "wss://example.com/v1/responses", Headers: http.Header{"Chatgpt-Account-Id": {"account-A"}},
		HeadersFactory: func(factoryCtx context.Context, headers http.Header) (http.Header, error) {
			return service.refreshOpenAIAgentIdentityHeaders(factoryCtx, shadow, headers)
		},
	}
	first, err := pool.Acquire(ctx, req)
	require.NoError(t, err)
	select {
	case <-d.staged:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	first.MarkBroken()
	first.Release()
	retry := cloneOpenAIWSAcquireRequest(req)
	retry.ForceNewConn = true
	_, err = pool.Acquire(ctx, retry)
	var dialErr *openAIWSDialError
	require.ErrorAs(t, err, &dialErr)
	require.True(t, isAgentIdentityTaskInvalidWSDialError(dialErr))
	captured := dialErr.requestHeaders
	actualTask := decodeAgentAssertionTask(t, d.failedHeaders.Get("Authorization"))
	capturedTask := decodeAgentAssertionTask(t, captured.Get("Authorization"))
	var registered atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		registered.Add(1)
		_, _ = io.WriteString(w, `{"task_id":"task-replaced"}`)
	}))
	defer srv.Close()
	old := openAIAgentIdentityAuthAPIBaseURL
	openAIAgentIdentityAuthAPIBaseURL = srv.URL
	defer func() { openAIAgentIdentityAuthAPIBaseURL = old }()
	_, err = service.recoverAgentIdentityTaskForRequest(ctx, shadow, captured)
	require.NoError(t, err)
	saved, _ := repo.GetByID(ctx, 23)
	t.Logf("dials=%d failed=%s captured=%s registrations=%d stored=%s", d.n.Load(), actualTask, capturedTask, registered.Load(), saved.GetCredential("task_id"))
	require.Equal(t, actualTask, capturedTask)
	require.Zero(t, registered.Load())
	require.Equal(t, "task-other", saved.GetCredential("task_id"))
}
