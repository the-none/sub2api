package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type wsOwnerProbeConn struct {
	mu     sync.Mutex
	bodies []string
	owner  string
}

func (c *wsOwnerProbeConn) WriteJSON(_ context.Context, v any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.bodies = append(c.bodies, string(body))
	return nil
}
func (c *wsOwnerProbeConn) ReadMessage(_ context.Context) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%s_%d","model":"gpt-5.3-codex-spark","output":[],"usage":{"input_tokens":3,"output_tokens":1}}}`, c.owner, len(c.bodies))), nil
}
func (c *wsOwnerProbeConn) Ping(context.Context) error { return nil }
func (c *wsOwnerProbeConn) Close() error               { return nil }
func (c *wsOwnerProbeConn) received(marker string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range c.bodies {
		if strings.Contains(b, marker) {
			return true
		}
	}
	return false
}

type wsOwnerIngressDialer struct {
	mu     sync.Mutex
	owners []string
	urls   []string
	conns  []*wsOwnerProbeConn
}

func (d *wsOwnerIngressDialer) Dial(_ context.Context, url string, h http.Header, _ string) (openAIWSClientConn, int, http.Header, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	owner := "other"
	switch h.Get("Authorization") {
	case "Bearer fake-A":
		owner = "A"
	case "Bearer fake-B":
		owner = "B"
	case "Bearer fake-B-renewed":
		owner = "B-renewed"
	}
	conn := &wsOwnerProbeConn{owner: owner}
	d.owners = append(d.owners, owner)
	d.urls = append(d.urls, url)
	d.conns = append(d.conns, conn)
	return conn, 101, nil, nil
}
func TestOpenAIWSIngressBindsConnToCredentialOwnerAndTarget(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{"explicit-change", "explicit-refresh", "org-shadow", "org-direct", "org-refresh", "key-change", "key-url-only", "same-sub-user"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			cfg := &config.Config{}
			w := &cfg.Gateway.OpenAIWS
			w.Enabled = true
			w.OAuthEnabled = true
			w.APIKeyEnabled = true
			cfg.Security.URLAllowlist.Enabled = false
			w.ResponsesWebsocketsV2 = true
			w.MaxConnsPerAccount = 3
			w.MaxIdlePerAccount = 3
			w.MinIdlePerAccount = 0
			w.DialTimeoutSeconds = 3
			w.ReadTimeoutSeconds = 4
			w.WriteTimeoutSeconds = 3
			w.StoreDisabledConnMode = "off"
			makeOwner := func(owner string) *Account {
				a := &Account{ID: 23, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 3, Credentials: map[string]any{"access_token": "fake-" + owner, "chatgpt_account_id": owner}, Extra: map[string]any{"responses_websockets_v2_enabled": true}}
				switch mode {
				case "org-shadow", "org-direct", "org-refresh":
					delete(a.Credentials, "chatgpt_account_id")
					a.Credentials["organization_id"] = "org-" + owner
				case "key-change", "key-url-only":
					a.Type = AccountTypeAPIKey
					a.Credentials = map[string]any{"base_url": "https://api.openai.com", "api_key": "fake-" + owner}
					if mode == "key-url-only" {
						a.Credentials["api_key"] = "fake-B"
						a.Credentials["base_url"] = "https://" + strings.ToLower(owner) + ".example.com/v1"
					}
				case "same-sub-user":
					a.Credentials["chatgpt_account_id"] = "shared"
					a.Credentials["chatgpt_user_id"] = "user-" + owner
				}
				return a
			}
			parent := makeOwner("B")
			shadow := &Account{ID: 24, ParentAccountID: &parent.ID, Platform: PlatformOpenAI, Type: AccountTypeOAuth, QuotaDimension: QuotaDimensionSpark,
				Status: StatusActive, Schedulable: true, Concurrency: 3, Credentials: map[string]any{"model_mapping": defaultSparkShadowModelMapping()}, Extra: map[string]any{"openai_oauth_responses_websockets_v2_enabled": true}}
			repo := &shadowRecoveryRepo{current: parent, shadow: shadow}
			d := &wsOwnerIngressDialer{}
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
					expectedToken := "fake-B"
					switch marker {
					case "only-for-A":
						if mode != "key-url-only" {
							expectedToken = "fake-A"
						}
					case "again-B":
						expectedToken = "fake-B-renewed"
					}
					if err == nil && token != expectedToken {
						done <- fmt.Errorf("unexpected selected credential")
						return
					}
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
			direct := mode == "org-direct" || strings.HasPrefix(mode, "key-")
			selected := shadow
			if direct {
				selected = parent
			}
			require.NoError(t, call(selected, "first-B"))
			next := makeOwner("A")
			marker := "only-for-A"
			refresh := strings.HasSuffix(mode, "refresh")
			if refresh {
				next = makeOwner("B")
				next.Credentials["access_token"] = "fake-B-renewed"
				marker = "again-B"
			}
			repo.mu.Lock()
			repo.current = next
			repo.mu.Unlock()
			if direct {
				selected = next
			}
			if mode == "key-url-only" {
				nextURL, err := svc.buildOpenAIResponsesWSURL(selected)
				require.NoError(t, err)
				require.Contains(t, nextURL, "a.example.com")
				t.Logf("second target=%s", nextURL)
			}
			err := call(selected, marker)
			d.mu.Lock()
			defer d.mu.Unlock()
			require.NotEmpty(t, d.conns)
			t.Logf("mode=%s dials=%v urls=%v firstReceivedSecond=%t err=%v", mode, d.owners, d.urls, d.conns[0].received(marker), err)
			require.NoError(t, err)
			if refresh {
				require.True(t, d.conns[0].received(marker))
				return
			}
			require.False(t, d.conns[0].received(marker))
			if mode == "key-url-only" {
				require.Len(t, d.urls, 2)
				require.Contains(t, d.urls[0], "b.example.com")
				require.Contains(t, d.urls[1], "a.example.com")
				return
			}
			require.Equal(t, []string{"B", "A"}, d.owners)
		})
	}
}

func TestOpenAIWSBearerCredentialKeyFollowsStableIdentity(t *testing.T) {
	svc := &OpenAIGatewayService{}
	bearer := func(token string) http.Header {
		h := http.Header{}
		h.Set("Authorization", "Bearer "+token)
		return h
	}
	oauth := func(token string, creds map[string]any) *Account {
		merged := map[string]any{"access_token": token}
		for k, v := range creds {
			merged[k] = v
		}
		return &Account{ID: 23, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Credentials: merged}
	}
	ctx := t.Context()
	subB := map[string]any{"chatgpt_account_id": "B", "chatgpt_user_id": "user-B"}

	stable := svc.openAIWSBearerCredentialKey(ctx, oauth("tok-1", subB), bearer("tok-1"))
	require.True(t, strings.HasPrefix(stable, "oauth:"), stable)
	require.Equal(t, stable, svc.openAIWSBearerCredentialKey(ctx, oauth("tok-2", subB), bearer("tok-2")), "refresh keeps the identity")
	require.NotEqual(t, stable, svc.openAIWSBearerCredentialKey(ctx, oauth("tok-1", map[string]any{"chatgpt_account_id": "B", "chatgpt_user_id": "user-A"}), bearer("tok-1")), "another user")
	require.NotEqual(t, stable, svc.openAIWSBearerCredentialKey(ctx, oauth("tok-1", map[string]any{"organization_id": "org-B"}), bearer("tok-1")), "another subscription")

	// The token in the headers is not the snapshot's current token: name the
	// token itself instead of trusting the snapshot's identity.
	raced := svc.openAIWSBearerCredentialKey(ctx, oauth("tok-A", subB), bearer("tok-B"))
	require.True(t, strings.HasPrefix(raced, "token:"), raced)
	require.NotContains(t, raced, "tok-B")

	// No stable upstream identity: the token digest is used.
	bare := svc.openAIWSBearerCredentialKey(ctx, oauth("tok-1", nil), bearer("tok-1"))
	require.True(t, strings.HasPrefix(bare, "token:"), bare)

	// Static credentials are named by their digest.
	key := func(apiKey string) *Account {
		return &Account{ID: 23, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Credentials: map[string]any{"api_key": apiKey}}
	}
	keyB := svc.openAIWSBearerCredentialKey(ctx, key("sk-B"), bearer("sk-B"))
	require.True(t, strings.HasPrefix(keyB, "token:"), keyB)
	require.NotContains(t, keyB, "sk-B")
	require.NotEqual(t, keyB, svc.openAIWSBearerCredentialKey(ctx, key("sk-A"), bearer("sk-A")))
	require.Equal(t, "none", svc.openAIWSBearerCredentialKey(ctx, key("sk-B"), http.Header{}))

	// The pool binds the owner to the dial target.
	req := openAIWSAcquireRequest{CredentialOwner: "account=23;" + keyB, WSURL: "wss://b.example.com/v1/responses"}
	other := req
	other.WSURL = "wss://a.example.com/v1/responses"
	require.NotEqual(t, openAIWSCredentialOwnerBinding(req), openAIWSCredentialOwnerBinding(other))
	require.Empty(t, openAIWSCredentialOwnerBinding(openAIWSAcquireRequest{WSURL: req.WSURL}))
}
