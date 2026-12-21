package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type wsIdentityProbeConn struct {
	mu     sync.Mutex
	bodies []string
	wait   <-chan struct{}
	ready  chan struct{}
	owner  string
}

func (c *wsIdentityProbeConn) WriteJSON(ctx context.Context, v any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.bodies = append(c.bodies, string(body))
	if len(c.bodies) == 1 && c.ready != nil {
		close(c.ready)
	}
	return nil
}
func (c *wsIdentityProbeConn) ReadMessage(ctx context.Context) ([]byte, error) {
	if c.wait != nil {
		select {
		case <-c.wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%s_%d","model":"gpt-5.3-codex-spark","output":[],"usage":{"input_tokens":3,"output_tokens":1}}}`, c.owner, len(c.bodies))), nil
}
func (c *wsIdentityProbeConn) Ping(context.Context) error { return nil }
func (c *wsIdentityProbeConn) Close() error               { return nil }
func (c *wsIdentityProbeConn) received(marker string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range c.bodies {
		if strings.Contains(b, marker) {
			return true
		}
	}
	return false
}

type wsIdentityRetryDialer struct {
	mu           sync.Mutex
	owners       []string
	headers      []http.Header
	prior, fresh *wsIdentityProbeConn
}

func (d *wsIdentityRetryDialer) Dial(ctx context.Context, url string, h http.Header, proxy string) (openAIWSClientConn, int, http.Header, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.owners = append(d.owners, h.Get("Chatgpt-Account-Id"))
	d.headers = append(d.headers, h.Clone())
	switch len(d.owners) {
	case 1:
		return d.prior, 101, nil, nil
	case 2:
		return nil, 401, nil, &openAIWSHandshakeError{Body: []byte(`{"error":{"code":"invalid_task_id"}}`)}
	default:
		return d.fresh, 101, nil, nil
	}
}

func TestOpenAIWSRetryNeverReusesOtherSubscriptionConn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{"off", "strict", "strict-previous"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			cfg := &config.Config{}
			w := &cfg.Gateway.OpenAIWS
			w.Enabled = true
			w.OAuthEnabled = true
			w.ResponsesWebsocketsV2 = true
			w.MaxConnsPerAccount = 3
			w.MaxIdlePerAccount = 3
			w.MinIdlePerAccount = 0
			w.ReadTimeoutSeconds = 6
			w.DialTimeoutSeconds = 3
			w.WriteTimeoutSeconds = 3
			w.StoreDisabledConnMode = strings.Split(mode, "-")[0]
			makeParent := func(owner string) *Account {
				key, pk := newTestAgentIdentityKey(t)
				return &Account{ID: 23, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 3,
					Credentials: map[string]any{"auth_mode": OpenAIAuthModeAgentIdentity, "agent_runtime_id": key.runtimeID, "agent_private_key": pk, "task_id": "task-" + owner, "chatgpt_account_id": owner}}
			}
			a, b := makeParent("A"), makeParent("B")
			shadow := &Account{ID: 24, ParentAccountID: &a.ID, Platform: PlatformOpenAI, Type: AccountTypeOAuth, QuotaDimension: QuotaDimensionSpark, Status: StatusActive, Schedulable: true, Concurrency: 3, Credentials: map[string]any{"model_mapping": defaultSparkShadowModelMapping()}, Extra: map[string]any{"responses_websockets_v2_enabled": true}}
			repo := &shadowRecoveryRepo{current: b, shadow: shadow}
			ready, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			prior := &wsIdentityProbeConn{owner: "B", ready: ready, wait: release}
			fresh := &wsIdentityProbeConn{owner: "A"}
			d := &wsIdentityRetryDialer{prior: prior, fresh: fresh}
			pool := newOpenAIWSConnPool(cfg)
			defer pool.Close()
			pool.setClientDialerForTest(d)
			svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, openaiWSPool: pool, httpUpstream: &httpUpstreamRecorder{}, cache: &stubGatewayCache{}, openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), toolCorrector: NewCodexToolCorrector()}
			var regs atomic.Int32
			reg := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				regs.Add(1)
				unblock()
				select {
				case <-done:
				case <-ctx.Done():
					return
				}
				_, _ = io.WriteString(rw, `{"task_id":"task-A-new"}`)
			}))
			defer reg.Close()
			old := openAIAgentIdentityAuthAPIBaseURL
			openAIAgentIdentityAuthAPIBaseURL = reg.URL
			defer func() { openAIAgentIdentityAuthAPIBaseURL = old }()
			forward := func(marker string) error {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				SetOpenAIClientTransport(c, OpenAIClientTransportWS)
				previous := ""
				if mode == "strict-previous" {
					previous = `"previous_response_id":"resp_existing",`
				}
				body := fmt.Sprintf(`{"model":"gpt-5.3-codex-spark","stream":false,%s"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}]}`, previous, marker)
				c.Request = httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(body))
				c.Request.Header.Set("User-Agent", "codex_cli_rs/0.98.0")
				c.Request.Header.Set("session_id", "review-session")
				_, err := svc.Forward(ctx, c, cloneAgentIdentityTestAccount(shadow), []byte(body))
				return err
			}
			var oldErr error
			go func() { defer close(done); oldErr = forward("busy-B") }()
			defer func() { unblock(); <-done }()
			select {
			case <-ready:
			case <-done:
				t.Fatalf("first request exited: %v", oldErr)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			repo.mu.Lock()
			repo.current = a
			repo.mu.Unlock()
			err := forward("only-for-A")
			unblock()
			<-done
			require.NoError(t, oldErr)
			d.mu.Lock()
			defer d.mu.Unlock()
			var tasks []string
			for _, h := range d.headers {
				tasks = append(tasks, decodeAgentAssertionTask(t, h.Get("Authorization")))
			}
			t.Logf("mode=%s dials=%v tasks=%v registration=%d BgotA=%v freshA=%v err=%v", mode, d.owners, tasks, regs.Load(), prior.received("only-for-A"), fresh.received("only-for-A"), err)
			require.NoError(t, err)
			require.EqualValues(t, 1, regs.Load())
			require.False(t, prior.received("only-for-A"))
			require.True(t, fresh.received("only-for-A"))
		})
	}
}

type wsIdentityIngressDialer struct {
	mu     sync.Mutex
	owners []string
	conns  []*wsIdentityProbeConn
}

func (d *wsIdentityIngressDialer) Dial(ctx context.Context, url string, h http.Header, proxy string) (openAIWSClientConn, int, http.Header, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	owner := h.Get("chatgpt-account-id")
	conn := &wsIdentityProbeConn{owner: owner}
	d.owners = append(d.owners, owner)
	d.conns = append(d.conns, conn)
	return conn, 101, nil, nil
}
func TestOpenAIWSIngressBindsConnToCredentialIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{"agent-shadow", "agent-direct", "oauth-swap", "agent-swap", "oauth-same", "agent-shadow-same"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			cfg := &config.Config{}
			w := &cfg.Gateway.OpenAIWS
			w.Enabled = true
			w.OAuthEnabled = true
			w.ResponsesWebsocketsV2 = true
			w.MaxConnsPerAccount = 3
			w.MaxIdlePerAccount = 3
			w.MinIdlePerAccount = 0
			w.DialTimeoutSeconds = 3
			w.ReadTimeoutSeconds = 4
			w.WriteTimeoutSeconds = 3
			w.StoreDisabledConnMode = "off"
			makeOwner := func(owner string, agent bool) *Account {
				key, pk := newTestAgentIdentityKey(t)
				creds := map[string]any{"access_token": "fake-" + owner, "chatgpt_account_id": owner}
				if agent {
					creds = map[string]any{"auth_mode": OpenAIAuthModeAgentIdentity, "agent_runtime_id": key.runtimeID, "agent_private_key": pk, "task_id": "task-" + owner, "chatgpt_account_id": owner}
				}
				return &Account{ID: 23, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 3,
					Credentials: creds, Extra: map[string]any{"openai_oauth_responses_websockets_v2_enabled": true}}
			}
			agent := !strings.HasPrefix(mode, "oauth")
			parent := makeOwner("B", agent)
			shadow := &Account{ID: 24, ParentAccountID: &parent.ID, Platform: PlatformOpenAI, Type: AccountTypeOAuth, QuotaDimension: QuotaDimensionSpark,
				Status: StatusActive, Schedulable: true, Concurrency: 3, Credentials: map[string]any{"model_mapping": defaultSparkShadowModelMapping()}, Extra: map[string]any{"openai_oauth_responses_websockets_v2_enabled": true}}
			repo := &shadowRecoveryRepo{current: parent, shadow: shadow}
			d := &wsIdentityIngressDialer{}
			pool := newOpenAIWSConnPool(cfg)
			defer pool.Close()
			pool.setClientDialerForTest(d)
			svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, openaiWSPool: pool, httpUpstream: &httpUpstreamRecorder{}, cache: &stubGatewayCache{}, openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), toolCorrector: NewCodexToolCorrector()}
			call := func(selected *Account, marker string) error {
				done := make(chan error, 1)
				server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, request *http.Request) {
					conn, err := coderws.Accept(rw, request, nil)
					if err != nil {
						done <- err
						return
					}
					defer func() { _ = conn.CloseNow() }()
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					c.Request = request
					SetOpenAIClientTransport(c, OpenAIClientTransportWS)
					_, msg, err := conn.Read(ctx)
					if err != nil {
						done <- err
						return
					}
					token, _, err := svc.GetRequestCredential(ctx, c, selected)
					if err != nil {
						done <- err
						return
					}
					done <- svc.ProxyResponsesWebSocketFromClient(ctx, c, conn, selected, token, msg, nil)
				}))
				defer server.Close()
				client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
				if err != nil {
					return err
				}
				defer func() { _ = client.CloseNow() }()
				payload := fmt.Sprintf(`{"type":"response.create","model":"gpt-5.3-codex-spark","stream":true,"store":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}]}`, marker)
				if err = client.Write(ctx, coderws.MessageText, []byte(payload)); err != nil {
					return err
				}
				_, _, readErr := client.Read(ctx)
				if readErr == nil {
					_ = client.Close(coderws.StatusNormalClosure, "done")
				}
				select {
				case proxyErr := <-done:
					if proxyErr != nil {
						return proxyErr
					}
					return readErr
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			selected := shadow
			if mode == "agent-direct" {
				selected = parent
			}
			err := call(selected, "first-B")
			t.Logf("%s first err=%v", mode, err)
			require.NoError(t, err)
			if strings.HasSuffix(mode, "swap") {
				next := makeOwner("A", agent)
				repo.mu.Lock()
				repo.current = next
				repo.mu.Unlock()
				err = call(shadow, "only-for-A")
				d.mu.Lock()
				defer d.mu.Unlock()
				t.Logf("mode=%s dials=%v BgotA=%v err=%v", mode, d.owners, d.conns[0].received("only-for-A"), err)
				require.NoError(t, err)
				require.False(t, d.conns[0].received("only-for-A"))
				require.Equal(t, []string{"B", "A"}, d.owners)
			}
			if strings.HasSuffix(mode, "same") {
				// Same subscription and credential: the idle connection is reused.
				require.NoError(t, call(shadow, "again-B"))
				d.mu.Lock()
				defer d.mu.Unlock()
				require.Equal(t, []string{"B"}, d.owners)
				require.True(t, d.conns[0].received("again-B"))
			}
		})
	}
}

func TestOpenAIWSCredentialIdentityFromHeaders(t *testing.T) {
	key, pk := newTestAgentIdentityKey(t)
	parent := &Account{ID: 31, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
		Credentials: map[string]any{"auth_mode": OpenAIAuthModeAgentIdentity, "agent_runtime_id": key.runtimeID, "agent_private_key": pk, "task_id": "task-B", "chatgpt_account_id": "B"}}
	signed, err := buildAgentIdentityAuthenticationHeaders(t.Context(), nil, nil, nil, parent)
	require.NoError(t, err)
	assertion := signed.Get("Authorization")
	require.True(t, strings.HasPrefix(assertion, "AgentAssertion "))
	headers := func(account, authorization string) http.Header {
		h := http.Header{}
		if account != "" {
			h.Set("chatgpt-account-id", account)
		}
		if authorization != "" {
			h.Set("Authorization", authorization)
		}
		return h
	}
	agentB := openAIWSCredentialIdentityFromHeaders(headers("B", assertion))
	require.Equal(t, openAIWSCredentialIdentity("B", openAIWSAgentCredential(key.runtimeID)), agentB)
	require.NotContains(t, agentB, "secret-token")
	bearerB := openAIWSCredentialIdentityFromHeaders(headers("B", "Bearer secret-token"))
	require.NotContains(t, bearerB, "secret-token")
	// A refreshed access token keeps the identity; the owner is tracked apart.
	require.Equal(t, bearerB, openAIWSCredentialIdentityFromHeaders(headers("B", "bearer  refreshed-token")))
	for name, other := range map[string]string{
		"other subscription": openAIWSCredentialIdentityFromHeaders(headers("A", "Bearer secret-token")),
		"agent":              agentB,
		"no credential":      openAIWSCredentialIdentityFromHeaders(headers("B", "Bearer ")),
		"nothing":            openAIWSCredentialIdentityFromHeaders(nil),
	} {
		require.NotEqual(t, bearerB, other, name)
	}
}

func TestOpenAIWSDialRefusesConnForOtherCredentialIdentity(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 2
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 2
	cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
	d := &wsIdentityIngressDialer{}
	pool := newOpenAIWSConnPool(cfg)
	defer pool.Close()
	pool.setClientDialerForTest(d)
	account := &Account{ID: 41, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 2}
	base := http.Header{}
	base.Set("chatgpt-account-id", "A")
	allowed := openAIWSCredentialIdentity("A", "bearer")
	req := openAIWSAcquireRequest{Account: account, WSURL: "wss://example.invalid/ws", Headers: base, CredentialIdentity: allowed, CredentialOwner: "account=7;token:x",
		HeadersFactory: func(_ context.Context, h http.Header) (http.Header, error) {
			h = h.Clone()
			h.Set("chatgpt-account-id", "B")
			h.Set("Authorization", "Bearer token-B")
			return h, nil
		}}
	_, err := pool.Acquire(t.Context(), req)
	require.ErrorIs(t, err, errOpenAIWSCredentialIdentityChanged)
	ap, ok := pool.getAccountPool(account.ID)
	require.True(t, ok)
	ap.mu.Lock()
	require.Empty(t, ap.conns)
	ap.mu.Unlock()

	req.HeadersFactory = func(_ context.Context, h http.Header) (http.Header, error) {
		h = h.Clone()
		h.Set("Authorization", "Bearer token-A")
		return h, nil
	}
	lease, err := pool.Acquire(t.Context(), req)
	require.NoError(t, err)
	lease.Release()
	reused, err := pool.Acquire(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, lease.ConnID(), reused.ConnID())
	reused.Release()

	// Same subscription but another owner: never reused.
	req.CredentialOwner = "account=8;token:x"
	other, err := pool.Acquire(t.Context(), req)
	require.NoError(t, err)
	require.NotEqual(t, lease.ConnID(), other.ConnID())
	other.Release()
	d.mu.Lock()
	require.Equal(t, []string{"B", "A", "A"}, d.owners)
	d.mu.Unlock()
}
