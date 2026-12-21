package service

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/nacl/box"
)

const (
	OpenAIAuthModeAgentIdentity          = "agentIdentity"
	agentIdentityAuthAPIBaseURL          = "https://auth.openai.com/api/accounts"
	agentIdentityTaskRegistrationTimeout = 30 * time.Second
)

var openAIAgentIdentityAuthAPIBaseURL = agentIdentityAuthAPIBaseURL

var agentIdentityTaskLocks sync.Map // map[int64]*sync.Mutex

type agentIdentityWSConnectionInvalidator interface {
	InvalidateAgentIdentityWSConnections(accountID int64)
}

type agentIdentityKey struct {
	runtimeID  string
	privateKey ed25519.PrivateKey
	taskID     string
}

type agentIdentityTaskRegistrationResponse struct {
	TaskID               string `json:"task_id"`
	TaskIDCamel          string `json:"taskId"`
	EncryptedTaskID      string `json:"encrypted_task_id"`
	EncryptedTaskIDCamel string `json:"encryptedTaskId"`
}

// agentIdentityTaskRecoveredError asks the caller to retry after a task
// recovery. For a shadow it carries the verified signer the retry is bound to.
type agentIdentityTaskRecoveredError struct {
	signer *agentIdentitySigningEvidence
}

// retryContext binds ctx to the signer verified by the recovery, if any.
func (e *agentIdentityTaskRecoveredError) retryContext(ctx context.Context) context.Context {
	if e == nil || e.signer == nil {
		return ctx
	}
	return withAgentIdentityShadowSigner(ctx, e.signer)
}

func (e *agentIdentityTaskRecoveredError) Error() string {
	return "agent identity task recovered"
}

func (a *Account) IsOpenAIAgentIdentity() bool {
	if a == nil || !a.IsOpenAIOAuth() {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.GetCredential(openAIAuthModeCredentialKey)), OpenAIAuthModeAgentIdentity)
}

func agentIdentityPrivateKey(account *Account) (ed25519.PrivateKey, error) {
	if account == nil {
		return nil, errors.New("agent identity account is nil")
	}
	raw := strings.TrimSpace(account.GetCredential("agent_private_key"))
	if raw == "" {
		return nil, errors.New("agent identity private key is missing")
	}
	der, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, errors.New("agent identity private key is not valid base64")
	}
	key, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, errors.New("agent identity private key is not valid PKCS#8")
	}
	privateKey, ok := key.(ed25519.PrivateKey)
	if !ok || len(privateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("agent identity private key is not Ed25519")
	}
	return privateKey, nil
}

// ValidateOpenAIAgentIdentityPrivateKey validates the stored PKCS#8 Ed25519
// form without returning or logging the key material.
func ValidateOpenAIAgentIdentityPrivateKey(encoded string) error {
	account := &Account{Credentials: map[string]any{"agent_private_key": encoded}}
	_, err := agentIdentityPrivateKey(account)
	return err
}

func agentIdentityKeyFromAccount(account *Account) (agentIdentityKey, error) {
	privateKey, err := agentIdentityPrivateKey(account)
	if err != nil {
		return agentIdentityKey{}, err
	}
	runtimeID := strings.TrimSpace(account.GetCredential("agent_runtime_id"))
	if runtimeID == "" {
		return agentIdentityKey{}, errors.New("agent identity runtime id is missing")
	}
	return agentIdentityKey{
		runtimeID:  runtimeID,
		privateKey: privateKey,
		taskID:     strings.TrimSpace(account.GetCredential("task_id")),
	}, nil
}

func buildAgentAssertion(key agentIdentityKey, now time.Time) (string, error) {
	if key.runtimeID == "" || key.taskID == "" {
		return "", errors.New("agent identity runtime or task id is missing")
	}
	timestamp := now.UTC().Format(time.RFC3339)
	payload := []byte(key.runtimeID + ":" + key.taskID + ":" + timestamp)
	signature, err := key.privateKey.Sign(nil, payload, crypto.Hash(0))
	if err != nil {
		return "", errors.New("failed to sign agent assertion")
	}
	envelope := map[string]string{
		"agent_runtime_id": key.runtimeID,
		"task_id":          key.taskID,
		"timestamp":        timestamp,
		"signature":        base64.StdEncoding.EncodeToString(signature),
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return "", errors.New("failed to serialize agent assertion")
	}
	return "AgentAssertion " + base64.RawURLEncoding.EncodeToString(encoded), nil
}

func signAgentTaskRegistration(key agentIdentityKey, timestamp time.Time) (string, string, error) {
	if key.runtimeID == "" {
		return "", "", errors.New("agent identity runtime id is missing")
	}
	formatted := timestamp.UTC().Format(time.RFC3339)
	signature, err := key.privateKey.Sign(nil, []byte(key.runtimeID+":"+formatted), crypto.Hash(0))
	if err != nil {
		return "", "", errors.New("failed to sign agent task registration")
	}
	return formatted, base64.StdEncoding.EncodeToString(signature), nil
}

func decryptAgentTaskID(key agentIdentityKey, encoded string) (string, error) {
	ciphertext, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return "", errors.New("encrypted agent task id is not valid base64")
	}
	seed := key.privateKey.Seed()
	digest := sha512.Sum512(seed)
	var curvePrivate [32]byte
	copy(curvePrivate[:], digest[:32])
	curvePrivate[0] &= 248
	curvePrivate[31] &= 127
	curvePrivate[31] |= 64
	curvePublicBytes, err := curve25519.X25519(curvePrivate[:], curve25519.Basepoint)
	if err != nil {
		return "", errors.New("failed to derive agent identity decryption key")
	}
	var curvePublic [32]byte
	copy(curvePublic[:], curvePublicBytes)
	plaintext, ok := box.OpenAnonymous(nil, ciphertext, &curvePublic, &curvePrivate)
	if !ok {
		return "", errors.New("failed to decrypt encrypted agent task id")
	}
	taskID := strings.TrimSpace(string(plaintext))
	if taskID == "" {
		return "", errors.New("decrypted agent task id is empty")
	}
	return taskID, nil
}

func registerAgentIdentityTask(ctx context.Context, account *Account) (string, error) {
	key, err := agentIdentityKeyFromAccount(account)
	if err != nil {
		return "", err
	}
	timestamp, signature, err := signAgentTaskRegistration(key, time.Now())
	if err != nil {
		return "", err
	}
	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	client, err := httpclient.GetClient(httpclient.Options{
		ProxyURL:              proxyURL,
		Timeout:               agentIdentityTaskRegistrationTimeout,
		ResponseHeaderTimeout: 15 * time.Second,
	})
	if err != nil {
		return "", errors.New("invalid proxy configuration for agent task registration")
	}
	body, err := json.Marshal(map[string]string{
		"timestamp": timestamp,
		"signature": signature,
	})
	if err != nil {
		return "", errors.New("failed to serialize agent task registration")
	}
	url := strings.TrimRight(strings.TrimSpace(openAIAgentIdentityAuthAPIBaseURL), "/") + "/v1/agent/" + key.runtimeID + "/task/register"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return "", errors.New("failed to build agent task registration request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("agent task registration request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("agent task registration returned status %d", resp.StatusCode)
	}
	var result agentIdentityTaskRegistrationResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&result); err != nil {
		return "", errors.New("agent task registration response is invalid")
	}
	if taskID := strings.TrimSpace(result.TaskID); taskID != "" {
		return taskID, nil
	}
	if taskID := strings.TrimSpace(result.TaskIDCamel); taskID != "" {
		return taskID, nil
	}
	encrypted := strings.TrimSpace(result.EncryptedTaskID)
	if encrypted == "" {
		encrypted = strings.TrimSpace(result.EncryptedTaskIDCamel)
	}
	if encrypted == "" {
		return "", errors.New("agent task registration response omitted task id")
	}
	return decryptAgentTaskID(key, encrypted)
}

func ensureAgentIdentityTaskForAccount(ctx context.Context, repo AccountRepository, wsInvalidator agentIdentityWSConnectionInvalidator, taskMu *sync.Mutex, account *Account, expectedTaskID string) error {
	return ensureAgentIdentityTaskWithEvidence(ctx, repo, wsInvalidator, taskMu, account, expectedTaskID, nil)
}

// ensureAgentIdentityTaskWithEvidence recovers the task of the owner that
// signed the failed request. A non-shadow caller passes its own snapshot,
// which is that owner. A shadow row stores no credentials, so the parent it
// borrows from can only be tied to the failed request by evidence taken from
// the headers actually sent; without it the recovery is refused rather than
// retried under whatever the parent holds now.
func ensureAgentIdentityTaskWithEvidence(ctx context.Context, repo AccountRepository, wsInvalidator agentIdentityWSConnectionInvalidator, taskMu *sync.Mutex, account *Account, expectedTaskID string, evidence *agentIdentitySigningEvidence) error {
	if account == nil {
		return nil
	}
	credAccount := account
	shadow := account.IsShadow()
	if shadow {
		if evidence == nil {
			return errAgentIdentityShadowRecoveryUnverified
		}
		resolved, err := resolveCredentialAccount(ctx, repo, account)
		if err != nil {
			return err
		}
		if !agentIdentityShadowParentMatches(resolved, evidence) {
			return errAgentIdentityChangedDuringTaskRecovery
		}
		credAccount = resolved
		expectedTaskID = evidence.taskID
	} else if !account.IsOpenAIAgentIdentity() {
		return nil
	}
	if credAccount == nil || !credAccount.IsOpenAIAgentIdentity() {
		return errors.New("agent identity credentials are unavailable")
	}
	currentTaskID := strings.TrimSpace(credAccount.GetCredential("task_id"))
	if currentTaskID != "" && (expectedTaskID == "" || currentTaskID != expectedTaskID) {
		return nil
	}
	// The owner whose task failed: the caller's snapshot that signed the request
	// (for a shadow, the parent verified against the signed request).
	requestOwner := agentIdentityTaskOwner(credAccount)
	if taskMu == nil {
		return errors.New("agent identity task lock is unavailable")
	}
	sharedTaskMu := taskMu
	if credAccount.ID > 0 {
		candidate := &sync.Mutex{}
		actual, _ := agentIdentityTaskLocks.LoadOrStore(credAccount.ID, candidate)
		loadedTaskMu, ok := actual.(*sync.Mutex)
		if !ok {
			return errors.New("agent identity task lock has invalid type")
		}
		sharedTaskMu = loadedTaskMu
	}
	sharedTaskMu.Lock()
	defer sharedTaskMu.Unlock()
	// Re-read inside the shared lock. Different request paths often receive
	// independent repository snapshots; checking only the caller's snapshot
	// would allow sequential duplicate registrations after the first writer
	// has already persisted a new task.
	if repo != nil && credAccount.ID > 0 {
		if refreshed, refreshErr := repo.GetByID(ctx, credAccount.ID); refreshErr == nil && refreshed != nil {
			if refreshed.IsShadow() {
				if resolved, resolveErr := resolveCredentialAccount(ctx, repo, refreshed); resolveErr == nil && resolved != nil {
					refreshed = resolved
				}
			}
			// A rebinding to another subscription, runtime or key since the
			// failed request ends this recovery: its retry would resend the
			// request under an owner that scheduling never selected. Only a new
			// task stored for the same owner may be reused. A shadow also stops
			// once its parent may no longer lend credentials.
			if !refreshed.IsOpenAIAgentIdentity() || agentIdentityTaskOwner(refreshed) != requestOwner ||
				(shadow && (refreshed.IsShadow() || !refreshed.IsCredentialUsableForShadow())) {
				return errAgentIdentityChangedDuringTaskRecovery
			}
			credAccount = refreshed
			if !shadow {
				account.Credentials = shallowCopyMap(credAccount.Credentials)
			}
		}
	}
	currentTaskID = strings.TrimSpace(credAccount.GetCredential("task_id"))
	if currentTaskID != "" && (expectedTaskID == "" || currentTaskID != expectedTaskID) {
		return nil
	}
	// Registration is a network call; an administrator may rebind the account
	// meanwhile. Snapshot what the new task belongs to so the write-back cannot
	// restore the old subscription over newer credentials.
	expected := &Account{ID: credAccount.ID, Platform: credAccount.Platform, Type: credAccount.Type,
		ParentAccountID: credAccount.ParentAccountID, ProxyID: credAccount.ProxyID,
		Credentials: shallowCopyMap(credAccount.Credentials)}
	newTaskID, err := registerAgentIdentityTask(ctx, credAccount)
	if err != nil {
		return err
	}
	if err := persistAgentIdentityTask(ctx, repo, credAccount, expected, newTaskID); err != nil {
		return err
	}
	if !shadow && account != credAccount {
		account.Credentials = shallowCopyMap(credAccount.Credentials)
	}
	if wsInvalidator != nil {
		wsInvalidator.InvalidateAgentIdentityWSConnections(credAccount.ID)
	}
	return nil
}

var (
	errAgentIdentityChangedDuringTaskRecovery = errors.New("agent identity credentials changed during task recovery")
	errAgentIdentityShadowRecoveryUnverified  = errors.New("agent identity task recovery for a credential shadow requires the signed request")
)

// agentIdentitySigningEvidence is what a sent request proves about the owner
// that signed it: the assertion fields and signature, plus the subscription
// header sent beside it. It holds no private key material.
type agentIdentitySigningEvidence struct {
	runtimeID        string
	taskID           string
	timestamp        string
	signature        []byte
	chatGPTAccountID string
}

func agentIdentityHeaderValue(headers http.Header, name string) string {
	if value := strings.TrimSpace(headers.Get(name)); value != "" {
		return value
	}
	for key, values := range headers {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return strings.TrimSpace(values[0])
		}
	}
	return ""
}

// agentIdentitySigningEvidenceFromHeaders reads the AgentAssertion and the
// ChatGPT account header of a request that was sent. It returns nil when the
// headers do not carry a well-formed assertion.
func agentIdentitySigningEvidenceFromHeaders(headers http.Header) *agentIdentitySigningEvidence {
	if headers == nil {
		return nil
	}
	const prefix = "AgentAssertion "
	authorization := agentIdentityHeaderValue(headers, "Authorization")
	if !strings.HasPrefix(authorization, prefix) {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(strings.TrimPrefix(authorization, prefix)))
	if err != nil {
		return nil
	}
	var envelope map[string]string
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil
	}
	signature, err := base64.StdEncoding.DecodeString(envelope["signature"])
	if err != nil || len(signature) != ed25519.SignatureSize {
		return nil
	}
	evidence := &agentIdentitySigningEvidence{
		runtimeID:        envelope["agent_runtime_id"],
		taskID:           envelope["task_id"],
		timestamp:        envelope["timestamp"],
		signature:        signature,
		chatGPTAccountID: agentIdentityHeaderValue(headers, "chatgpt-account-id"),
	}
	if evidence.runtimeID == "" || evidence.taskID == "" || evidence.timestamp == "" {
		return nil
	}
	return evidence
}

// agentIdentityShadowParentMatches reports whether parent is still the owner
// that signed the request described by evidence and may still lend its
// credentials to a shadow: same runtime, same subscription header and a
// signature that verifies under the parent's current key.
func agentIdentityShadowParentMatches(parent *Account, evidence *agentIdentitySigningEvidence) bool {
	if parent == nil || evidence == nil || parent.IsShadow() || !parent.IsOpenAIAgentIdentity() || !parent.IsCredentialUsableForShadow() {
		return false
	}
	if strings.TrimSpace(parent.GetCredential("agent_runtime_id")) != evidence.runtimeID ||
		parent.GetChatGPTAccountID() != evidence.chatGPTAccountID {
		return false
	}
	privateKey, err := agentIdentityPrivateKey(parent)
	if err != nil {
		return false
	}
	publicKey, ok := privateKey.Public().(ed25519.PublicKey)
	if !ok {
		return false
	}
	payload := []byte(evidence.runtimeID + ":" + evidence.taskID + ":" + evidence.timestamp)
	return ed25519.Verify(publicKey, payload, evidence.signature)
}

type agentIdentityShadowSignerContextKey struct{}

// withAgentIdentityShadowSigner binds the rest of a shadow request to the
// owner whose signature a task recovery verified: every later header build
// for that request must resolve to the same signer.
func withAgentIdentityShadowSigner(ctx context.Context, signer *agentIdentitySigningEvidence) context.Context {
	if ctx == nil || signer == nil {
		return ctx
	}
	return context.WithValue(ctx, agentIdentityShadowSignerContextKey{}, signer)
}

// checkAgentIdentityShadowSigner refuses a header build for a shadow whose
// request was already recovered once when the parent it resolved to is no
// longer the verified signer or may no longer lend credentials.
func checkAgentIdentityShadowSigner(ctx context.Context, account, parent *Account) error {
	if ctx == nil || account == nil || !account.IsShadow() {
		return nil
	}
	signer, _ := ctx.Value(agentIdentityShadowSignerContextKey{}).(*agentIdentitySigningEvidence)
	if signer == nil || agentIdentityShadowParentMatches(parent, signer) {
		return nil
	}
	return errAgentIdentityChangedDuringTaskRecovery
}

// agentIdentityTaskOwner names the subscription and runtime a task is bound to.
func agentIdentityTaskOwner(account *Account) string {
	if account == nil {
		return ""
	}
	return strings.Join([]string{
		openAIResetIdentity(account),
		strings.TrimSpace(account.GetCredential("agent_runtime_id")),
		strings.TrimSpace(account.GetCredential("agent_private_key")),
	}, "\x00")
}

// persistAgentIdentityTask stores a newly registered task only while the
// account still holds the credentials it was registered for. A rebinding to
// another subscription or runtime wins and stops the recovery; a task stored
// meanwhile by another worker for the same owner is reused; unrelated edits
// are kept by reapplying only the new task ID.
func persistAgentIdentityTask(ctx context.Context, repo AccountRepository, credAccount, expected *Account, taskID string) error {
	owner := agentIdentityTaskOwner(expected)
	withTask := func(credentials map[string]any) map[string]any {
		next := shallowCopyMap(credentials)
		if next == nil {
			next = map[string]any{}
		}
		next["task_id"] = taskID
		return next
	}
	if repo == nil || expected.ID <= 0 {
		return persistAccountCredentials(ctx, repo, credAccount, withTask(expected.Credentials))
	}
	conditional, ok := repo.(OpenAIOAuthRefreshSuccessRepository)
	for attempt := 0; attempt < 3; attempt++ {
		if ok {
			applied, err := conditional.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, expected.ID, expected.Credentials, expected.ProxyID, withTask(expected.Credentials))
			if err != nil {
				return err
			}
			if applied {
				credAccount.Credentials = withTask(expected.Credentials)
				return nil
			}
		}
		current, err := repo.GetByID(ctx, expected.ID)
		if err != nil {
			return err
		}
		if current == nil || current.IsCredentialShadow() || !current.IsOpenAIAgentIdentity() || agentIdentityTaskOwner(current) != owner {
			return errAgentIdentityChangedDuringTaskRecovery
		}
		if task := strings.TrimSpace(current.GetCredential("task_id")); task != "" && task != strings.TrimSpace(expected.GetCredential("task_id")) {
			// Another worker already recovered this owner's task.
			credAccount.Credentials = shallowCopyMap(current.Credentials)
			return nil
		}
		if !ok {
			// Repositories without a conditional write: the reread above is the
			// best available check, and only the task ID is reapplied.
			return persistAccountCredentials(ctx, repo, credAccount, withTask(current.Credentials))
		}
		expected = current
	}
	return errAgentIdentityChangedDuringTaskRecovery
}

func (s *OpenAIGatewayService) ensureAgentIdentityTask(ctx context.Context, account *Account, expectedTaskID string) error {
	if s == nil {
		return errors.New("openai gateway service is nil")
	}
	return ensureAgentIdentityTaskForAccount(ctx, s.accountRepo, s, &s.agentIdentityTaskMu, account, expectedTaskID)
}

func isAgentIdentityTaskInvalidHTTPResponse(statusCode int, body []byte) bool {
	if statusCode != http.StatusUnauthorized {
		return false
	}
	lower := strings.ToLower(string(body))
	compact := strings.NewReplacer(" ", "", "\t", "", "\r", "", "\n", "").Replace(lower)
	for _, marker := range []string{
		`"code":"invalid_task_id"`,
		`"code":"task_not_found"`,
		`"code":"task_expired"`,
		`"error":"invalid_task_id"`,
	} {
		if strings.Contains(compact, marker) {
			return true
		}
	}
	for _, marker := range []string{
		"invalid task_id",
		"invalid task id",
		"task_id is invalid",
		"task id is invalid",
		"task not found",
		"task expired",
		"unknown task_id",
		"unknown task id",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

type agentIdentityTaskRecoveryContextKey struct{}

func markAgentIdentityTaskRecoveryTried(ctx context.Context) context.Context {
	return context.WithValue(ctx, agentIdentityTaskRecoveryContextKey{}, true)
}

func agentIdentityTaskRecoveryWasTried(ctx context.Context) bool {
	tried, _ := ctx.Value(agentIdentityTaskRecoveryContextKey{}).(bool)
	return tried
}

func isAgentIdentityTaskInvalidWSDialError(err *openAIWSDialError) bool {
	return err != nil && isAgentIdentityTaskInvalidHTTPResponse(err.StatusCode, err.ResponseBody)
}

func (s *OpenAIGatewayService) buildOpenAIAuthenticationHeaders(ctx context.Context, account *Account, token string) (http.Header, error) {
	if account == nil {
		return nil, errors.New("account is nil")
	}
	credAccount := account
	if account.IsShadow() {
		resolved, err := resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil {
			return nil, err
		}
		if err := checkAgentIdentityShadowSigner(ctx, account, resolved); err != nil {
			return nil, err
		}
		credAccount = resolved
	}
	headers := make(http.Header)
	if credAccount != nil && credAccount.IsOpenAIAgentIdentity() {
		agentHeaders, err := buildAgentIdentityAuthenticationHeaders(ctx, s.accountRepo, s, &s.agentIdentityTaskMu, credAccount)
		if err != nil {
			return nil, err
		}
		return agentHeaders, nil
	}
	headers.Set("Authorization", "Bearer "+token)
	return headers, nil
}

func buildAgentIdentityAuthenticationHeaders(ctx context.Context, repo AccountRepository, wsInvalidator agentIdentityWSConnectionInvalidator, taskMu *sync.Mutex, account *Account) (http.Header, error) {
	if account == nil || !account.IsOpenAIAgentIdentity() {
		return nil, errors.New("agent identity account is required")
	}
	if err := ensureAgentIdentityTaskForAccount(ctx, repo, wsInvalidator, taskMu, account, ""); err != nil {
		return nil, err
	}
	key, err := agentIdentityKeyFromAccount(account)
	if err != nil {
		return nil, err
	}
	assertion, err := buildAgentAssertion(key, time.Now())
	if err != nil {
		return nil, err
	}
	headers := make(http.Header)
	headers.Set("Authorization", assertion)
	return headers, nil
}

func (s *OpenAIGatewayService) refreshOpenAIAgentIdentityHeaders(ctx context.Context, account *Account, headers http.Header) (http.Header, error) {
	if account == nil {
		return cloneHeader(headers), nil
	}
	credAccount := account
	if account.IsShadow() {
		resolved, err := resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil {
			return nil, err
		}
		if err := checkAgentIdentityShadowSigner(ctx, account, resolved); err != nil {
			return nil, err
		}
		credAccount = resolved
	}
	if !credAccount.IsOpenAIAgentIdentity() {
		return cloneHeader(headers), nil
	}
	if subscription := agentIdentityHeaderValue(headers, "chatgpt-account-id"); subscription != "" &&
		subscription != strings.TrimSpace(credAccount.GetChatGPTAccountID()) {
		// The headers were built for another subscription; never sign them
		// with this owner's runtime.
		return nil, errAgentIdentityChangedDuringTaskRecovery
	}
	refreshed := cloneHeader(headers)
	if refreshed == nil {
		refreshed = make(http.Header)
	}
	authHeaders, err := buildAgentIdentityAuthenticationHeaders(ctx, s.accountRepo, s, &s.agentIdentityTaskMu, credAccount)
	if err != nil {
		return nil, err
	}
	refreshed.Set("Authorization", authHeaders.Get("Authorization"))
	return refreshed, nil
}

// openAIWSCredentialIdentity returns, for a WS acquire of account, the
// upstream identity the handshake may authenticate as (checked against the
// actual dial headers) and the credential owner: the account the credential
// was taken from (a shadow's parent) plus the credential's stable identity.
// Agent Identity authorization is only produced per dial by HeadersFactory, so
// its identity is taken from the credential account the headers were built
// for: the subscription header plus the runtime.
func (s *OpenAIGatewayService) openAIWSCredentialIdentity(ctx context.Context, account *Account, headers http.Header) (string, string, error) {
	if account == nil {
		return openAIWSCredentialIdentityFromHeaders(headers), "", nil
	}
	credAccount := account
	if account.IsShadow() {
		resolved, err := resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil {
			return "", "", err
		}
		if err := checkAgentIdentityShadowSigner(ctx, account, resolved); err != nil {
			return "", "", err
		}
		credAccount = resolved
	}
	subscription := agentIdentityHeaderValue(headers, "chatgpt-account-id")
	if credAccount.IsOpenAIOAuthLike() && subscription != "" && subscription != strings.TrimSpace(credAccount.GetChatGPTAccountID()) {
		// The headers were built for another owner.
		return "", "", errAgentIdentityChangedDuringTaskRecovery
	}
	if !credAccount.IsOpenAIAgentIdentity() {
		owner := openAIWSCredentialOwner(credAccount.ID, s.openAIWSBearerCredentialKey(ctx, credAccount, headers))
		return openAIWSCredentialIdentityFromHeaders(headers), owner, nil
	}
	runtimeID := strings.TrimSpace(credAccount.GetCredential("agent_runtime_id"))
	if runtimeID == "" {
		return "", "", errors.New("agent identity runtime id is empty")
	}
	credential := openAIWSAgentCredential(runtimeID)
	return openAIWSCredentialIdentity(subscription, credential), openAIWSCredentialOwner(credAccount.ID, credential), nil
}

// openAIWSBearerCredentialKey names the credential behind the bearer token of
// headers. A refreshing OAuth credential is named by its stable upstream
// identity (subscription, user, organization) so connections survive an
// access-token refresh, but only when the token is the current token of
// that very snapshot; otherwise, and for static credentials (API keys,
// setup tokens), the token itself is named by an irreversible digest.
func (s *OpenAIGatewayService) openAIWSBearerCredentialKey(ctx context.Context, credAccount *Account, headers http.Header) string {
	token := openAIWSBearerToken(headers)
	if token == "" {
		return "none"
	}
	digest := "token:" + openAIWSCredentialDigest(token)
	if credAccount == nil || credAccount.Type != AccountTypeOAuth || !credAccount.IsOpenAIOAuthLike() {
		return digest
	}
	stable := openAIOAuthStableIdentity(credAccount)
	if stable == "" {
		return digest
	}
	current, _, err := s.GetAccessToken(ctx, credAccount)
	if err != nil || current != token {
		return digest
	}
	return stable
}

func openAIOAuthStableIdentity(account *Account) string {
	subscription := strings.TrimSpace(account.GetChatGPTAccountID())
	user := strings.TrimSpace(account.GetCredential("chatgpt_user_id"))
	organization := strings.TrimSpace(account.GetCredential("organization_id"))
	if subscription == "" && user == "" && organization == "" {
		return ""
	}
	return "oauth:" + openAIWSCredentialDigest(subscription+"\x00"+user+"\x00"+organization)
}

func openAIWSCredentialOwner(accountID int64, credential string) string {
	return "account=" + strconv.FormatInt(accountID, 10) + ";" + credential
}

// recoverAgentIdentityTask recovers the task of a caller-held credential
// snapshot. A shadow has no such snapshot; use
// recoverAgentIdentityTaskForRequest with the headers that were sent.
func (s *OpenAIGatewayService) recoverAgentIdentityTask(ctx context.Context, account *Account, expectedTaskID string) error {
	if account != nil && account.IsShadow() {
		return errAgentIdentityShadowRecoveryUnverified
	}
	return s.ensureAgentIdentityTask(ctx, account, expectedTaskID)
}

// recoverAgentIdentityTaskForRequest recovers the task that signed the failed
// request carrying sent. For a shadow the parent must still be the signing
// owner and able to lend credentials; otherwise the request is not resent.
// The returned context must carry the retry: for a shadow it binds every
// later header build of this request to the verified signer.
func (s *OpenAIGatewayService) recoverAgentIdentityTaskForRequest(ctx context.Context, account *Account, sent http.Header) (context.Context, error) {
	if s == nil {
		return ctx, errors.New("openai gateway service is nil")
	}
	if account != nil && account.IsShadow() {
		signer := agentIdentitySigningEvidenceFromHeaders(sent)
		if err := ensureAgentIdentityTaskWithEvidence(ctx, s.accountRepo, s, &s.agentIdentityTaskMu, account, "", signer); err != nil {
			return ctx, err
		}
		return withAgentIdentityShadowSigner(ctx, signer), nil
	}
	expectedTaskID := ""
	if account != nil {
		expectedTaskID = account.GetCredential("task_id")
	}
	return ctx, s.ensureAgentIdentityTask(ctx, account, expectedTaskID)
}

func (s *OpenAIGatewayService) isAgentIdentityAccount(ctx context.Context, account *Account) bool {
	if account == nil {
		return false
	}
	credAccount := account
	if account.IsShadow() {
		resolved, err := resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil {
			return false
		}
		credAccount = resolved
	}
	return credAccount != nil && credAccount.IsOpenAIAgentIdentity()
}

// redactAgentIdentitySensitiveBody removes credential values before an
// upstream error can reach logs, ops events, or returned error text. Agent
// Identity responses should not echo these values, but keeping this boundary
// defensive prevents accidental disclosure if an upstream error does.
func redactAgentIdentitySensitiveBodyForAccount(ctx context.Context, repo AccountRepository, account *Account, body []byte) []byte {
	if account == nil || len(body) == 0 {
		return body
	}
	credAccount := account
	if account != nil && account.IsShadow() {
		if resolved, err := resolveCredentialAccount(ctx, repo, account); err == nil && resolved != nil {
			credAccount = resolved
		}
	}
	if credAccount == nil || !credAccount.IsOpenAIAgentIdentity() {
		return body
	}
	redacted := string(body)
	for _, key := range []string{
		"agent_private_key",
		"agent_runtime_id",
		"task_id",
		"access_token",
		"refresh_token",
		"id_token",
		"api_key",
		"session_key",
		"cookie",
	} {
		if value := strings.TrimSpace(credAccount.GetCredential(key)); value != "" {
			redacted = strings.ReplaceAll(redacted, value, "[redacted]")
		}
	}
	const assertionPrefix = "AgentAssertion "
	for offset := 0; offset < len(redacted); {
		relativeStart := strings.Index(redacted[offset:], assertionPrefix)
		if relativeStart < 0 {
			break
		}
		start := offset + relativeStart
		valueStart := start + len(assertionPrefix)
		end := valueStart
		for end < len(redacted) && !strings.ContainsRune(" \t\r\n\"',}", rune(redacted[end])) {
			end++
		}
		redacted = redacted[:valueStart] + "[redacted]" + redacted[end:]
		offset = valueStart + len("[redacted]")
	}
	return []byte(redacted)
}

func (s *OpenAIGatewayService) redactAgentIdentitySensitiveBody(ctx context.Context, account *Account, body []byte) []byte {
	if !s.isAgentIdentityAccount(ctx, account) {
		return body
	}
	return redactAgentIdentitySensitiveBodyForAccount(ctx, s.accountRepo, account, body)
}
