package service

// Manual redemption of Claude native limit resets. The claim protocol (idempotent
// operation, account + organization leases, durable organization fence) is ported
// from upstream PR #7591 by korkin25, adapted so the server alone selects the grant.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/google/uuid"
)

const (
	claudeResetOperationScope   = "claude_reset_redeem"
	claudeResetFenceScope       = "claude_reset_org_fence"
	claudeResetProfileURL       = "https://api.anthropic.com/api/oauth/profile"
	claudeResetRedeemURLFmt     = "https://api.anthropic.com/api/organizations/%s/reset_rate_limits"
	claudeResetLeaseTTL         = 90 * time.Second
	claudeResetOperationTimeout = 65 * time.Second
	claudeResetRecordTTL        = 365 * 24 * time.Hour
	// An unconfirmed claim blocks every further redemption of the organization until
	// the upstream outcome has certainly settled; after that a fresh query is
	// authoritative again (a consumed credit shows up as a lower count or cooldown).
	claudeResetUnknownFenceTTL = 24 * time.Hour
	// An explicit, well-formed "unavailable" answer means nothing was claimed, so it
	// only fences briefly instead of locking the organization out for a day.
	claudeResetUnavailableFenceTTL = 15 * time.Minute
	claudeResetReasonUnavailable   = "upstream_unavailable"

	ClaudeResetOutcomeReset       = "reset"
	ClaudeResetOutcomeAlreadyUsed = "already_used"
	ClaudeResetOutcomeNotLimited  = "not_limited"
	ClaudeResetOutcomeCooldown    = "cooldown"
	ClaudeResetOutcomeIneligible  = "ineligible"
	ClaudeResetOutcomeUnknown     = "unknown"
)

// Only known reason codes and window names reach clients, so an upstream value can
// never echo a grant ID or other identifier.
var (
	claudeResetKnownReasons = map[string]bool{
		"no_grant": true, "unknown_grant": true, "not_next_grant": true, "grant_id_required": true,
		"tenure": true, "other_experiment": true, "stamp_indeterminate": true, "reset_unconfirmed": true,
		"authorization_rejected": true, "claim_unconfirmed": true, claudeResetReasonUnavailable: true,
		"result_persistence_failed": true,
	}
	claudeResetKnownWindows = map[string]bool{"five_hour": true, "seven_day": true, "seven_day_overage_included": true}
)

// ClaudeResetOutcome is the sanitized redemption result. It never carries grant,
// organization, or upstream request IDs.
type ClaudeResetOutcome struct {
	Outcome       string              `json:"outcome"`
	Reason        string              `json:"reason,omitempty"`
	Cleared       []string            `json:"cleared,omitempty"`
	CooldownUntil *time.Time          `json:"cooldown_until,omitempty"`
	Credits       *ClaudeResetCredits `json:"credits,omitempty"`
	Replayed      bool                `json:"replayed"`
}

// claudeResetFence is stored in the idempotency table, one row per provider
// organization, so duplicate local accounts share it and account edits cannot erase it.
type claudeResetFence struct {
	Operation     string     `json:"operation"`
	Outcome       string     `json:"outcome"`
	Reason        string     `json:"reason,omitempty"`
	At            time.Time  `json:"at"`
	Slot          string     `json:"slot,omitempty"`
	Attempt       int        `json:"attempt,omitempty"`
	Cleared       []string   `json:"cleared,omitempty"`
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`
}

// ConfigureRedemption enables Redeem. Without both stores Redeem refuses to run.
func (s *ClaudeResetCreditService) ConfigureRedemption(idem *IdempotencyCoordinator, locks LeaderLockCache, reservations ClaudeResetReservationRepository) {
	s.reservations = reservations
	s.idempotency = idem
	s.locks = locks
}

// Redeem consumes the upstream next reset grant of the account, if and only if a
// fresh query shows it redeemable. key identifies one operator confirmation: the
// same key replays the stored outcome and never sends a second claim.
func (s *ClaudeResetCreditService) Redeem(ctx context.Context, id int64, key string) (*ClaudeResetOutcome, error) {
	if strings.TrimSpace(key) == "" {
		return nil, ErrIdempotencyKeyRequired
	}
	normalized, err := NormalizeIdempotencyKey(key)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, claudeResetOperationTimeout)
	defer cancel()
	session, release, err := s.lockOrganization(ctx, id, true)
	if err != nil {
		return nil, err
	}
	defer release()
	if err = s.guardReservation(ctx, id, session.orgHash); err != nil {
		return nil, err
	}
	operation := HashIdempotencyKey(fmt.Sprintf("claude-reset:%d:%s", id, normalized))
	result, err := s.idempotency.Execute(ctx, IdempotencyExecuteOptions{
		Scope: claudeResetOperationScope, ActorScope: fmt.Sprintf("account:%d", id), Method: http.MethodPost,
		Route: "/admin/accounts/:id/claude/reset-credits/redeem", IdempotencyKey: operation,
		Payload: map[string]any{"account_id": id}, TTL: claudeResetRecordTTL, RequireKey: true, ExecutionTimeout: remainingClaudeResetLease(ctx),
	}, func(exec context.Context) (any, error) { return s.redeemOnce(exec, session, operation) })
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(result.Data)
	if err != nil {
		return nil, err
	}
	var outcome ClaudeResetOutcome
	if err = json.Unmarshal(raw, &outcome); err != nil {
		return nil, err
	}
	outcome.Replayed = outcome.Replayed || result.Replayed
	// Outside the idempotent execution and leases: reconciliation is itself
	// idempotent, so a replayed reset may safely run it again.
	release()
	if outcome.Outcome != ClaudeResetOutcomeUnknown {
		if fresh, e := s.fetchBlock(ctx, session.token, session.proxy); e == nil {
			outcome.Credits = projectClaudeResetCredits(fresh, s.now())
		}
	}
	_ = s.reconcileAfterReset(ctx, id, &outcome)
	return &outcome, nil
}

func (s *ClaudeResetCreditService) lease(ctx context.Context, key, owner string) (func(), error) {
	acquired, err := s.locks.TryAcquireLeaderLock(ctx, key, owner, claudeResetLeaseTTL)
	if err != nil {
		return nil, infraerrors.ServiceUnavailable("CLAUDE_RESET_LOCK_UNAVAILABLE", "reset coordination unavailable")
	}
	if !acquired {
		return nil, infraerrors.Conflict("CLAUDE_RESET_BUSY", "another reset is in progress")
	}
	return func() {
		release, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.locks.ReleaseLeaderLock(release, key, owner)
	}, nil
}

// Detached coordinator work must finish within the original account lease.
func remainingClaudeResetLease(ctx context.Context) time.Duration {
	deadline, _ := ctx.Deadline()
	if remaining := time.Until(deadline); remaining > 0 {
		return remaining
	}
	return time.Nanosecond
}

type claudeResetSession struct {
	account                    *Account
	token, proxy, org, orgHash string
}

func (s *ClaudeResetCreditService) lockAccount(ctx context.Context, id int64, owner string) (func(), error) {
	if s.idempotency == nil || s.idempotency.repo == nil || s.locks == nil || s.reservations == nil {
		return nil, ErrIdempotencyStoreUnavail
	}
	return s.lease(ctx, fmt.Sprintf("claude:reset-credit:account:%d", id), owner)
}

func (s *ClaudeResetCreditService) profileSession(ctx context.Context, id int64) (*claudeResetSession, error) {
	a, token, proxy, err := s.account(ctx, id)
	if err != nil {
		return nil, err
	}
	org, err := s.organization(ctx, token, proxy)
	if err != nil {
		return nil, err
	}
	return &claudeResetSession{account: a, token: token, proxy: proxy, org: org, orgHash: HashIdempotencyKey("claude-org:" + org)}, nil
}

func (s *ClaudeResetCreditService) lockOrganization(ctx context.Context, id int64, checkDirect bool) (*claudeResetSession, func(), error) {
	owner := uuid.NewString()
	releaseAccount, err := s.lockAccount(ctx, id, owner)
	if err != nil {
		return nil, nil, err
	}
	// A revoked token must not hide an existing direct reservation from manual Redeem.
	if checkDirect {
		direct, err := s.reservations.Get(ctx, id)
		if err != nil {
			releaseAccount()
			return nil, nil, ErrIdempotencyStoreUnavail
		}
		if direct.active() {
			releaseAccount()
			return nil, nil, errClaudeReserved
		}
	}
	session, err := s.profileSession(ctx, id)
	if err != nil {
		releaseAccount()
		return nil, nil, err
	}
	releaseOrg, err := s.lease(ctx, "claude:reset-credit:organization:"+session.orgHash, owner)
	if err != nil {
		releaseAccount()
		return nil, nil, err
	}
	return session, sync.OnceFunc(func() { releaseOrg(); releaseAccount() }), nil
}

func (s *ClaudeResetCreditService) guardReservation(ctx context.Context, id int64, orgHash string) error {
	direct, err := s.reservations.Get(ctx, id)
	if err != nil {
		return ErrIdempotencyStoreUnavail
	}
	if direct.active() {
		return errClaudeReserved
	}
	shared, err := s.reservations.GetActiveByIdentity(ctx, orgHash)
	if err != nil {
		return ErrIdempotencyStoreUnavail
	}
	if shared.active() {
		return errClaudeReserved
	}
	return nil
}

func (s *ClaudeResetCreditService) readFence(ctx context.Context, orgHash string) (int64, claudeResetFence, error) {
	row, err := s.loadFence(ctx, orgHash)
	var prior claudeResetFence
	if err != nil {
		return 0, prior, err
	}
	if row.ResponseBody != nil && (json.Unmarshal([]byte(*row.ResponseBody), &prior) != nil || prior.Operation == "" || prior.At.IsZero()) {
		return 0, prior, infraerrors.Conflict("CLAUDE_RESET_UNRESOLVED", "previous reset requires reconciliation")
	}
	return row.ID, prior, nil
}
func (f claudeResetFence) blocked(now time.Time) error {
	if f.Outcome == ClaudeResetOutcomeUnknown {
		if f.Reason == claudeResetReasonUnavailable {
			if now.Before(f.At.Add(claudeResetUnavailableFenceTTL)) {
				return infraerrors.Conflict("CLAUDE_RESET_UPSTREAM_UNAVAILABLE", "reset service is temporarily unavailable")
			}
		} else if now.Before(f.At.Add(claudeResetUnknownFenceTTL)) {
			return infraerrors.Conflict("CLAUDE_RESET_UNRESOLVED", "previous reset outcome is unconfirmed")
		}
	}
	if f.Slot != "" && f.CooldownUntil != nil && now.Before(*f.CooldownUntil) {
		return infraerrors.Conflict("CLAUDE_RESET_COOLDOWN", "reset cooldown is active")
	}
	return nil
}

func (s *ClaudeResetCreditService) redeemOnce(ctx context.Context, session *claudeResetSession, operation string) (*ClaudeResetOutcome, error) {
	fenceID, prior, err := s.readFence(ctx, session.orgHash)
	if err != nil {
		return nil, err
	}
	if prior.Operation == operation {
		return &ClaudeResetOutcome{Outcome: prior.Outcome, Reason: prior.Reason, Cleared: prior.Cleared, CooldownUntil: prior.CooldownUntil, Replayed: true}, nil
	}
	if err = prior.blocked(s.now()); err != nil {
		return nil, err
	}
	// Fresh eligibility check right before the irreversible call; the server alone
	// picks the grant, and only the upstream next grant can qualify.
	block, err := s.fetchBlock(ctx, session.token, session.proxy)
	if err != nil {
		return nil, err
	}
	var grant *claudeResetGrant
	if block != nil {
		for i := range block.Grants {
			if block.Grants[i].ID == block.NextGrantID && claudeResetGrantRedeemable(block, block.Grants[i], s.now()) {
				grant = &block.Grants[i]
				break
			}
		}
	}
	if grant == nil {
		return nil, infraerrors.Conflict("CLAUDE_RESET_NOT_AVAILABLE", "no reset is redeemable right now")
	}

	marker, err := s.dispatch(ctx, session, grant.ID, HashIdempotencyKey("claude-manual-request:v1:"+operation), fenceID, claudeResetFence{Operation: operation}, time.Time{})
	if err != nil {
		return nil, err
	}
	return &ClaudeResetOutcome{Outcome: marker.Outcome, Reason: marker.Reason, Cleared: marker.Cleared, CooldownUntil: marker.CooldownUntil}, nil
}

// dispatch journals uncertainty before sending the POST. Only sanitized evidence
// leaves this function. The wire request ID never enters either durable store.
func (s *ClaudeResetCreditService) dispatch(ctx context.Context, session *claudeResetSession, grantID, requestID string, fenceID int64, marker claudeResetFence, cutoff time.Time) (claudeResetFence, error) {
	marker.Outcome, marker.Reason, marker.At = ClaudeResetOutcomeUnknown, "claim_unconfirmed", s.now().UTC()
	if err := s.persistFence(ctx, fenceID, marker); err != nil {
		return marker, err
	}
	outcome := &ClaudeResetOutcome{Outcome: ClaudeResetOutcomeNotLimited}
	if cutoff.IsZero() || s.now().Before(cutoff) {
		outcome = s.claim(ctx, session.token, session.proxy, session.org, grantID, requestID)
	}
	marker.At = s.now().UTC()
	marker.Outcome, marker.Reason, marker.Cleared, marker.CooldownUntil = outcome.Outcome, outcome.Reason, outcome.Cleared, outcome.CooldownUntil
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := s.persistFence(persistCtx, fenceID, marker); err != nil {
		marker.Outcome, marker.Reason, marker.Cleared = ClaudeResetOutcomeUnknown, "result_persistence_failed", nil
	}
	return marker, nil
}

func (s *ClaudeResetCreditService) loadFence(ctx context.Context, orgHash string) (*IdempotencyRecord, error) {
	repo := s.idempotency.repo
	fence, err := repo.GetByScopeAndKeyHash(ctx, claudeResetFenceScope, orgHash)
	if err != nil {
		return nil, ErrIdempotencyStoreUnavail
	}
	if fence != nil {
		return fence, nil
	}
	row := &IdempotencyRecord{Scope: claudeResetFenceScope, IdempotencyKeyHash: orgHash, RequestFingerprint: orgHash, Status: IdempotencyStatusProcessing, ExpiresAt: s.now().Add(claudeResetRecordTTL)}
	if _, err = repo.CreateProcessing(ctx, row); err != nil {
		return nil, ErrIdempotencyStoreUnavail
	}
	fence, err = repo.GetByScopeAndKeyHash(ctx, claudeResetFenceScope, orgHash)
	if err != nil || fence == nil {
		return nil, ErrIdempotencyStoreUnavail
	}
	return fence, nil
}

func (s *ClaudeResetCreditService) persistFence(ctx context.Context, id int64, marker claudeResetFence) error {
	body, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	if err = s.idempotency.repo.MarkSucceeded(ctx, id, http.StatusOK, string(body), s.now().Add(claudeResetRecordTTL)); err != nil {
		return ErrIdempotencyStoreUnavail
	}
	return nil
}

func (s *ClaudeResetCreditService) organization(ctx context.Context, token, proxy string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, claudeResetProfileURL, nil)
	if err != nil {
		return "", err
	}
	s.headers(ctx, req, token)
	resp, err := s.do(req, proxy)
	if err != nil {
		return "", infraerrors.ServiceUnavailable("CLAUDE_RESET_PROFILE_FAILED", "OAuth profile unavailable")
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Organization struct {
			UUID string `json:"uuid"`
		} `json:"organization"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body) != nil {
		return "", infraerrors.New(http.StatusBadGateway, "CLAUDE_RESET_PROFILE_FAILED", "OAuth profile unavailable")
	}
	parsed, err := uuid.Parse(body.Organization.UUID)
	if err != nil || parsed == uuid.Nil {
		return "", infraerrors.New(http.StatusBadGateway, "CLAUDE_RESET_ORGANIZATION_INVALID", "OAuth organization unavailable")
	}
	return parsed.String(), nil
}

// claim sends the single irreversible request. Anything but a well-formed, known
// result is reported as unknown so the fence blocks a blind retry.
func (s *ClaudeResetCreditService) claim(ctx context.Context, token, proxy, org, grantID, operation string) *ClaudeResetOutcome {
	unknown := &ClaudeResetOutcome{Outcome: ClaudeResetOutcomeUnknown, Reason: "claim_unconfirmed"}
	// Deterministic per confirmation (64 hex chars, matches ^[A-Za-z0-9_-]{1,64}$).
	body, err := json.Marshal(map[string]string{"program": "cedar_ember", "grant_id": grantID, "request_id": operation})
	if err != nil {
		return unknown
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf(claudeResetRedeemURLFmt, org), bytes.NewReader(body))
	if err != nil {
		return unknown
	}
	s.headers(ctx, req, token)
	resp, err := s.do(req, proxy)
	if err != nil {
		return unknown
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return &ClaudeResetOutcome{Outcome: ClaudeResetOutcomeIneligible, Reason: "authorization_rejected"}
	}
	if resp.StatusCode != http.StatusOK {
		return unknown
	}
	var result struct {
		Result        string     `json:"result"`
		Reason        string     `json:"reason"`
		Cleared       []string   `json:"cleared"`
		CooldownUntil *time.Time `json:"cooldown_until"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 || json.Unmarshal(raw, &result) != nil {
		return unknown
	}
	reason := ""
	if claudeResetKnownReasons[result.Reason] {
		reason = result.Reason
	}
	if reason == "stamp_indeterminate" || reason == "reset_unconfirmed" {
		return unknown
	}
	switch result.Result {
	case ClaudeResetOutcomeReset, ClaudeResetOutcomeAlreadyUsed, ClaudeResetOutcomeNotLimited, ClaudeResetOutcomeCooldown, ClaudeResetOutcomeIneligible:
		out := &ClaudeResetOutcome{Outcome: result.Result, Reason: reason, CooldownUntil: result.CooldownUntil}
		for _, w := range result.Cleared {
			if claudeResetKnownWindows[w] {
				out.Cleared = append(out.Cleared, w)
			}
		}
		return out
	case "unavailable":
		return &ClaudeResetOutcome{Outcome: ClaudeResetOutcomeUnknown, Reason: claudeResetReasonUnavailable}
	default:
		return unknown
	}
}
