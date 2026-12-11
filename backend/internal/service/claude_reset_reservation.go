package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/google/uuid"
)

const (
	claudeReservationScope     = "claude_reset_reservation"
	claudeReservationCutoff    = 90 * time.Second
	claudeReservationFinalLead = 165 * time.Second
	claudeReservationWait      = 10 * time.Minute
)

var (
	errClaudeReserved           = infraerrors.Conflict("CLAUDE_RESET_RESERVED", "this account or organization already has a reset reservation")
	errClaudeReservationChanged = infraerrors.Conflict("CLAUDE_RESET_RESERVATION_CHANGED", "reservation changed; refresh and retry")
	errClaudeSessionChanged     = errors.New("account changed before reset")
	errClaudeReservationCutoff  = errors.New("reservation cutoff reached")
	errClaudeNoSpend            = infraerrors.Conflict("CLAUDE_RESET_NO_SPEND", "reset request did not spend a credit")
	errClaudeUncertain          = infraerrors.Conflict("CLAUDE_RESET_CLAIM_UNCONFIRMED", "reset outcome is unconfirmed")
)

// The public view deliberately excludes upstream identifiers and internal binding hashes.
type ClaudeResetReservationView struct {
	ID          string     `json:"id"`
	Status      string     `json:"status"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	ExecuteAt   time.Time  `json:"execute_at"`
	ExpiresAt   time.Time  `json:"expires_at"`
	AttemptedAt *time.Time `json:"attempted_at,omitempty"`
	ConsumedAt  *time.Time `json:"consumed_at,omitempty"`
	ErrorCode   string     `json:"error_code,omitempty"`
}

type ClaudeResetReservation struct {
	ClaudeResetReservationView
	AccountID        int64     `json:"account_id"`
	Version          int64     `json:"version"`
	IdentityHash     string    `json:"identity_hash"`
	GrantHash        string    `json:"grant_hash"`
	TargetResetsLeft int       `json:"target_resets_left"`
	Attempt          int       `json:"attempt_no"`
	NextCheckAt      time.Time `json:"next_check_at"`
	Cleared          []string  `json:"cleared,omitempty"`
}

func (r *ClaudeResetReservation) slot() string {
	return HashIdempotencyKey(fmt.Sprintf("claude-reset-slot:v1:%s:%s:%d", r.IdentityHash, r.GrantHash, r.TargetResetsLeft))
}

func (r *ClaudeResetReservation) view() *ClaudeResetReservationView {
	if r == nil {
		return nil
	}
	return &r.ClaudeResetReservationView
}

func (r *ClaudeResetReservation) active() bool {
	return r != nil && (r.Status == "pending" || r.Status == "resetting" || r.Status == "unknown" || r.Status == "consumed")
}

type ClaudeResetReservationRepository interface {
	Get(context.Context, int64) (*ClaudeResetReservation, error)
	GetByReservationID(ctx context.Context, orgHash, reservationID string) (*ClaudeResetReservation, error)
	GetActiveByIdentity(context.Context, string) (*ClaudeResetReservation, error)
	GetByAccountIDs(context.Context, []int64) (map[int64]*ClaudeResetReservation, error)
	GetActiveByIdentities(context.Context, []string) (map[string]*ClaudeResetReservation, error)
	CompareAndSwap(context.Context, *ClaudeResetReservation, int64) (bool, error)
	ListRunnable(context.Context, int64, int) ([]int64, error)
}

type ClaudeResetReservationService struct {
	pending     sync.Map
	workers     sync.WaitGroup
	repo        ClaudeResetReservationRepository
	accounts    AccountRepository
	credits     *ClaudeResetCreditService
	wake        chan int64
	start, stop sync.Once
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan struct{}
}

func NewClaudeResetReservationService(repo ClaudeResetReservationRepository, accounts AccountRepository, credits *ClaudeResetCreditService) *ClaudeResetReservationService {
	ctx, cancel := context.WithCancel(context.Background())
	return &ClaudeResetReservationService{
		repo: repo, accounts: accounts, credits: credits,
		wake: make(chan int64, 64), ctx: ctx, cancel: cancel, done: make(chan struct{}),
	}
}

func claudeOrgHint(a *Account) string {
	if a == nil || a.Platform != PlatformAnthropic || a.Type != AccountTypeOAuth {
		return ""
	}
	id, err := uuid.Parse(a.GetCredential("org_uuid"))
	if err != nil || id == uuid.Nil {
		return ""
	}
	return HashIdempotencyKey("claude-org:" + id.String())
}

func (s *ClaudeResetReservationService) Get(ctx context.Context, id int64) (*ClaudeResetReservationView, error) {
	a, err := s.accounts.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	r, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if hint := claudeOrgHint(a); !r.active() && hint != "" {
		shared, err := s.repo.GetActiveByIdentity(ctx, hint)
		if err != nil {
			return nil, err
		}
		if shared.active() {
			r = shared
		}
	}
	return r.view(), nil
}

func (s *ClaudeResetReservationService) GetBatch(ctx context.Context, ids []int64) (map[int64]*ClaudeResetReservationView, error) {
	accounts, err := s.accounts.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	direct, err := s.repo.GetByAccountIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	hints := make(map[int64]string)
	seen := make(map[string]bool)
	var orgs []string
	for _, a := range accounts {
		if a == nil || direct[a.ID].active() {
			continue
		}
		if h := claudeOrgHint(a); h != "" {
			hints[a.ID] = h
			if !seen[h] {
				orgs = append(orgs, h)
				seen[h] = true
			}
		}
	}
	shared, err := s.repo.GetActiveByIdentities(ctx, orgs)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]*ClaudeResetReservationView, len(accounts))
	for _, a := range accounts {
		if a != nil {
			r := direct[a.ID]
			if alias := shared[hints[a.ID]]; alias.active() {
				r = alias
			}
			out[a.ID] = r.view()
		}
	}
	return out, nil
}

func (s *ClaudeResetReservationService) save(ctx context.Context, r *ClaudeResetReservation) error {
	next := *r
	next.Version++
	next.UpdatedAt = s.credits.now().UTC()
	ok, err := s.repo.CompareAndSwap(ctx, &next, r.Version)
	if err != nil {
		return err
	}
	if !ok {
		return errClaudeReservationChanged
	}
	*r = next
	return nil
}

func (s *ClaudeResetReservationService) Create(ctx context.Context, id int64, lead int) (*ClaudeResetReservationView, error) {
	if lead == 0 {
		lead = 20
	}
	if lead < 20 || lead > 1440 || lead%20 != 0 {
		return nil, infraerrors.BadRequest("CLAUDE_RESET_LEAD_INVALID", "lead must be a multiple of 20 minutes between 20 and 1440")
	}
	ctx, cancel := context.WithTimeout(ctx, claudeResetOperationTimeout)
	defer cancel()
	session, release, err := s.credits.lockOrganization(ctx, id, true)
	if err != nil {
		return nil, err
	}
	defer release()
	if !session.account.IsActive() {
		return nil, infraerrors.Conflict("CLAUDE_RESET_ACCOUNT_INACTIVE", "an active Claude account is required")
	}
	if err = s.credits.guardReservation(ctx, id, session.orgHash); err != nil {
		return nil, err
	}
	prior, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	_, fence, err := s.credits.readFence(ctx, session.orgHash)
	if err != nil {
		return nil, err
	}
	if err = fence.blocked(s.credits.now()); err != nil && infraerrors.Reason(err) == "CLAUDE_RESET_UNRESOLVED" {
		return nil, err
	}
	block, err := s.credits.fetchBlock(ctx, session.token, session.proxy)
	if err != nil {
		return nil, err
	}
	now := s.credits.now().UTC()
	var grant *claudeResetGrant
	if block != nil {
		for i := range block.Grants {
			g := &block.Grants[i]
			if g.ID == block.NextGrantID && claudeResetGrantHeld(*g, now) && g.EndsAt != nil && g.EndsAt.After(now.Add(claudeReservationCutoff)) {
				grant = g
				break
			}
		}
	}
	if grant == nil {
		return nil, infraerrors.Conflict("CLAUDE_RESET_NOT_AVAILABLE", "no expiring next reset credit is available")
	}
	executeAt := grant.EndsAt.Add(-time.Duration(lead) * time.Minute)
	if executeAt.Before(now) {
		executeAt = now
	}
	r := &ClaudeResetReservation{
		ClaudeResetReservationView: ClaudeResetReservationView{
			ID: uuid.NewString(), Status: "pending", CreatedAt: now, ExpiresAt: grant.EndsAt.UTC(), ExecuteAt: executeAt,
		},
		AccountID: id, IdentityHash: session.orgHash,
		GrantHash: HashIdempotencyKey("claude-grant:" + grant.ID), TargetResetsLeft: grant.ResetsLeft,
		NextCheckAt: earlierTime(executeAt, now.Add(claudeReservationWait)),
	}
	if prior != nil {
		r.Version = prior.Version
	}
	slot := r.slot()
	journal, err := s.credits.idempotency.repo.GetByScopeAndKeyHash(ctx, claudeReservationScope, HashIdempotencyKey(slot))
	if err != nil {
		return nil, ErrIdempotencyStoreUnavail
	}
	if !claudeSlotBookable(slot, fence, journal) {
		return nil, infraerrors.Conflict("CLAUDE_RESET_SLOT_USED", "reset slot already attempted")
	}
	if fence.Slot == slot {
		r.Attempt = fence.Attempt
		r.NextCheckAt = laterTime(r.NextCheckAt, fence.retryAt())
	}
	if err = s.save(ctx, r); err != nil {
		if errors.Is(err, errClaudeReservationChanged) {
			if guard := s.credits.guardReservation(ctx, id, session.orgHash); guard != nil {
				return nil, guard
			}
		}
		return nil, err
	}
	release()
	s.enqueue(id, false)
	return r.view(), nil
}

// Deleting the booking owner does not erase an interrupted operation. Only a
// matching no-spend fence establishes the last safe attempt number for rebooking.
func claudeSlotBookable(slot string, fence claudeResetFence, journal *IdempotencyRecord) bool {
	if journal != nil && journal.Status == IdempotencyStatusSucceeded {
		return false
	}
	if fence.Slot == slot {
		return fence.retryable()
	}
	if journal == nil {
		return true
	}
	if journal.Status == IdempotencyStatusProcessing {
		return false
	}
	if journal.ErrorReason != nil {
		switch *journal.ErrorReason {
		case errClaudeNoSpend.Reason, errClaudeUncertain.Reason:
			return false
		}
	}
	return true
}

func (s *ClaudeResetReservationService) Cancel(ctx context.Context, id int64, reservationID string) (*ClaudeResetReservationView, error) {
	ctx, cancel := context.WithTimeout(ctx, claudeResetOperationTimeout)
	defer cancel()
	owner := uuid.NewString()
	releaseAccount, err := s.credits.lockAccount(ctx, id, owner)
	if err != nil {
		return nil, err
	}
	defer releaseAccount()
	direct, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	var orgHash string
	if direct != nil && direct.ID == reservationID {
		// The owner can withdraw a booking even if its OAuth token has expired.
		orgHash = direct.IdentityHash
	} else {
		session, err := s.credits.profileSession(ctx, id)
		if err != nil {
			return nil, err
		}
		orgHash = session.orgHash
	}
	releaseOrg, err := s.credits.lease(ctx, "claude:reset-credit:organization:"+orgHash, owner)
	if err != nil {
		return nil, err
	}
	defer releaseOrg()
	r, err := s.repo.GetByReservationID(ctx, orgHash, reservationID)
	if err != nil {
		return nil, err
	}
	if r == nil || r.ID != reservationID {
		return nil, errClaudeReservationChanged
	}
	if r.Status == "cancelled" {
		active, err := s.repo.GetActiveByIdentity(ctx, orgHash)
		if err != nil {
			return nil, err
		}
		if active != nil {
			return nil, errClaudeReservationChanged
		}
		return r.view(), nil
	}
	if r.Status != "pending" || r.AttemptedAt != nil {
		return nil, infraerrors.Conflict("CLAUDE_RESET_ALREADY_STARTED", "only an unattempted pending reservation can be cancelled")
	}
	r.Status = "cancelled"
	if err = s.save(ctx, r); err != nil {
		return nil, err
	}
	return r.view(), nil
}

func laterTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func earlierTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func (f claudeResetFence) retryable() bool {
	return f.Outcome == ClaudeResetOutcomeCooldown || f.Outcome == ClaudeResetOutcomeNotLimited || f.Outcome == ClaudeResetOutcomeUnknown && f.Reason == claudeResetReasonUnavailable
}

func (f claudeResetFence) retryAt() time.Time {
	interval := claudeReservationWait
	if f.Reason == claudeResetReasonUnavailable {
		interval = claudeResetUnavailableFenceTTL
	}
	next := f.At.Add(interval)
	if f.CooldownUntil != nil {
		next = laterTime(next, *f.CooldownUntil)
	}
	return next
}

func (s *ClaudeResetReservationService) receipt(ctx context.Context, r *ClaudeResetReservation) (*claudeResetFence, error) {
	row, err := s.credits.idempotency.repo.GetByScopeAndKeyHash(ctx, claudeReservationScope, HashIdempotencyKey(r.slot()))
	if err != nil {
		return nil, ErrIdempotencyStoreUnavail
	}
	if row == nil || row.Status != IdempotencyStatusSucceeded {
		return nil, nil
	}
	var receipt claudeResetFence
	if row.ResponseBody == nil || json.Unmarshal([]byte(*row.ResponseBody), &receipt) != nil || receipt.Slot != r.slot() || receipt.At.IsZero() {
		return nil, ErrIdempotencyStoreUnavail
	}
	return &receipt, nil
}

func claudeReservationUsageOK(block *claudeResetBlock, g claudeResetGrant, now time.Time) bool {
	if !claudeResetGrantRedeemable(block, g, now) {
		return false
	}
	if g.UseRequiresLimit == nil || *g.UseRequiresLimit {
		return block.AtLimit
	}
	for _, w := range g.Clears {
		if pct := g.PercentUsed[w]; claudeResetKnownWindows[w] && pct > 20 && pct <= 100 {
			return true
		}
	}
	return false
}

func (s *ClaudeResetReservationService) transition(ctx context.Context, r *ClaudeResetReservation, status, reason string, next time.Time) error {
	r.Status, r.ErrorCode, r.NextCheckAt = status, reason, next
	return s.save(ctx, r)
}

func (s *ClaudeResetReservationService) wait(ctx context.Context, r *ClaudeResetReservation, reason string, delay time.Duration) error {
	now := s.credits.now()
	next := now.Add(delay)
	final := r.ExpiresAt.Add(-claudeReservationFinalLead)
	if now.Before(final) {
		next = earlierTime(next, final)
	}
	return s.transition(ctx, r, "pending", reason, next)
}

func (s *ClaudeResetReservationService) uncertain(ctx context.Context, r *ClaudeResetReservation) error {
	now := s.credits.now()
	end := r.ExpiresAt.Add(2 * time.Minute)
	if !now.Before(end) {
		return s.transition(ctx, r, "unconfirmed", "CLAIM_UNCONFIRMED", time.Time{})
	}
	return s.transition(ctx, r, "unknown", "CLAIM_UNCONFIRMED", earlierTime(now.Add(time.Minute), end))
}

func (s *ClaudeResetReservationService) applyReceipt(ctx context.Context, r *ClaudeResetReservation, f claudeResetFence) error {
	switch {
	case f.Outcome == ClaudeResetOutcomeReset:
		r.ConsumedAt, r.Cleared = &f.At, f.Cleared
		return s.transition(ctx, r, "consumed", "", time.Time{})
	case f.retryable():
		return s.transition(ctx, r, "pending", f.outcomeReason(), f.retryAt())
	case f.Outcome == ClaudeResetOutcomeIneligible || f.Outcome == ClaudeResetOutcomeAlreadyUsed:
		return s.transition(ctx, r, "unavailable", f.outcomeReason(), time.Time{})
	default:
		return s.uncertain(ctx, r)
	}
}

func (f claudeResetFence) outcomeReason() string {
	if f.Reason != "" {
		return f.Reason
	}
	return f.Outcome
}

func (s *ClaudeResetReservationService) recover(ctx context.Context, r *ClaudeResetReservation, session *claudeResetSession) error {
	now := s.credits.now()
	end := r.ExpiresAt
	if r.ConsumedAt != nil {
		end = earlierTime(end, r.ConsumedAt.Add(10*time.Minute))
	}
	if session != nil && session.orgHash == r.IdentityHash && r.ConsumedAt != nil && now.Before(end) {
		recovery, cancel := context.WithTimeout(ctx, end.Sub(now))
		_, token, proxy, err := s.credits.account(recovery, r.AccountID)
		if err == nil && token == session.token && proxy == session.proxy {
			err = s.credits.reconcileAfterReset(recovery, r.AccountID, &ClaudeResetOutcome{Outcome: ClaudeResetOutcomeReset, Cleared: r.Cleared})
		} else {
			err = errClaudeSessionChanged
		}
		cancel()
		if err == nil && s.credits.now().Before(end) {
			return s.transition(ctx, r, "completed", "", time.Time{})
		}
	}
	now = s.credits.now()
	if !now.Before(end) {
		return s.transition(ctx, r, "unconfirmed", "LOCAL_RECOVERY_UNCONFIRMED", time.Time{})
	}
	return s.transition(ctx, r, "consumed", "LOCAL_RECOVERY_PENDING", earlierTime(now.Add(time.Minute), end))
}

// Process handles one due row. A resetting or unknown row only reads durable
// evidence, even if the grant still looks redeemable after a restart.
func (s *ClaudeResetReservationService) Process(ctx context.Context, id int64) error {
	ctx, cancel := context.WithTimeout(ctx, claudeResetOperationTimeout)
	defer cancel()
	r, err := s.repo.Get(ctx, id)
	if err != nil || !r.active() {
		return err
	}
	now := s.credits.now()
	if now.Before(r.NextCheckAt) && (r.Status != "pending" || now.Before(r.ExpiresAt.Add(-claudeReservationCutoff))) {
		return nil
	}
	session, release, lockErr := s.credits.lockOrganization(ctx, id, false)
	if lockErr == nil {
		defer release()
	} else if infraerrors.Reason(lockErr) == "CLAUDE_RESET_BUSY" {
		return nil
	}
	current, err := s.repo.Get(ctx, id)
	if err != nil || !current.active() || current.Version != r.Version {
		return err
	}
	r = current
	if r.Status == "resetting" || r.Status == "unknown" {
		if s.credits.idempotency == nil || s.credits.idempotency.repo == nil {
			return ErrIdempotencyStoreUnavail
		}
		evidence, err := s.receipt(ctx, r)
		if err != nil {
			return err
		}
		if evidence == nil {
			_, f, err := s.credits.readFence(ctx, r.IdentityHash)
			if err != nil {
				return err
			}
			if f.Slot != r.slot() || f.Attempt != r.Attempt {
				return s.uncertain(ctx, r)
			}
			if f.Outcome != ClaudeResetOutcomeUnknown && !f.retryable() {
				if err = s.sealReceipt(ctx, r, f); err != nil {
					return err
				}
			}
			evidence = &f
		}
		if err = s.applyReceipt(ctx, r, *evidence); err != nil || r.Status != "consumed" {
			return err
		}
	}
	if r.Status == "consumed" {
		return s.recover(ctx, r, session)
	}
	now = s.credits.now()
	if !now.Before(r.ExpiresAt.Add(-claudeReservationCutoff)) {
		return s.transition(ctx, r, "expired", r.ErrorCode, time.Time{})
	}
	if lockErr != nil {
		if errors.Is(lockErr, ErrAccountNotFound) {
			return s.transition(ctx, r, "invalidated", "ACCOUNT_CHANGED", time.Time{})
		}
		switch infraerrors.Reason(lockErr) {
		case "CLAUDE_RESET_OAUTH_REQUIRED", "CLAUDE_RESET_PROFILE_SCOPE_REQUIRED":
			return s.transition(ctx, r, "invalidated", "ACCOUNT_CHANGED", time.Time{})
		}
		return s.wait(ctx, r, "QUERY_FAILED", time.Minute)
	}
	if session.orgHash != r.IdentityHash {
		return s.transition(ctx, r, "invalidated", "ACCOUNT_CHANGED", time.Time{})
	}
	if !session.account.IsActive() {
		return s.wait(ctx, r, "ACCOUNT_INACTIVE", claudeReservationWait)
	}
	if now.Before(r.ExecuteAt) {
		return s.transition(ctx, r, "pending", "", earlierTime(r.ExecuteAt, now.Add(claudeReservationWait)))
	}
	receipt, err := s.receipt(ctx, r)
	if err != nil {
		return err
	}
	if receipt != nil {
		return s.applyReceipt(ctx, r, *receipt)
	}
	fenceID, prior, err := s.credits.readFence(ctx, r.IdentityHash)
	if err != nil {
		return err
	}
	if prior.Slot == r.slot() {
		if !prior.retryable() {
			return s.applyReceipt(ctx, r, prior)
		}
		if now.Before(prior.retryAt()) {
			return s.transition(ctx, r, "pending", prior.outcomeReason(), prior.retryAt())
		}
		r.Attempt = max(r.Attempt, prior.Attempt)
	}
	// A manual response may report a cooldown before the usage endpoint does.
	if prior.CooldownUntil != nil && now.Before(*prior.CooldownUntil) {
		return s.wait(ctx, r, "cooldown", claudeReservationWait)
	}
	if err = prior.blocked(now); err != nil {
		return s.wait(ctx, r, infraerrors.Reason(err), claudeReservationWait)
	}
	block, err := s.credits.fetchBlock(ctx, session.token, session.proxy)
	if err != nil {
		return s.wait(ctx, r, "QUERY_FAILED", time.Minute)
	}
	var target *claudeResetGrant
	if block != nil {
		for i := range block.Grants {
			g := &block.Grants[i]
			if HashIdempotencyKey("claude-grant:"+g.ID) == r.GrantHash {
				target = g
				break
			}
		}
	}
	now = s.credits.now()
	if !now.Before(r.ExpiresAt.Add(-claudeReservationCutoff)) {
		return s.transition(ctx, r, "expired", r.ErrorCode, time.Time{})
	}
	if target == nil || target.ResetsLeft != r.TargetResetsLeft || target.EndsAt == nil || !now.Before(*target.EndsAt) {
		return s.transition(ctx, r, "unavailable", "TARGET_UNAVAILABLE", time.Time{})
	}
	if !claudeReservationUsageOK(block, *target, now) {
		reason := "NOT_REDEEMABLE"
		if block.CooldownUntil != nil && now.Before(*block.CooldownUntil) {
			reason = "cooldown"
		}
		return s.wait(ctx, r, reason, claudeReservationWait)
	}
	cutoff := earlierTime(r.ExpiresAt, *target.EndsAt).Add(-claudeReservationCutoff)
	if !now.Before(cutoff) {
		return s.transition(ctx, r, "expired", r.ErrorCode, time.Time{})
	}
	return s.execute(ctx, r, session, target.ID, fenceID, cutoff)
}

func (s *ClaudeResetReservationService) slotOptions(ctx context.Context, r *ClaudeResetReservation) IdempotencyExecuteOptions {
	slot := r.slot()
	now := s.credits.now()
	expiresAt := laterTime(now.Add(claudeResetRecordTTL), r.ExpiresAt.Add(claudeResetUnknownFenceTTL))
	return IdempotencyExecuteOptions{
		Scope: claudeReservationScope, ActorScope: r.IdentityHash,
		Method: http.MethodPost, Route: "/internal/claude/reset-reservation",
		IdempotencyKey: slot, Payload: slot, RequireKey: true,
		TTL: expiresAt.Sub(now), ExecutionTimeout: remainingClaudeResetLease(ctx),
	}
}

// A crash can leave a confirmed fence while the slot receipt is still processing.
// Seal the same slot before releasing the active reservation, since a later claim
// on another slot will replace the single organization fence.
func (s *ClaudeResetReservationService) sealReceipt(ctx context.Context, r *ClaudeResetReservation, f claudeResetFence) error {
	repo := s.credits.idempotency.repo
	row, err := repo.GetByScopeAndKeyHash(ctx, claudeReservationScope, HashIdempotencyKey(r.slot()))
	if err != nil {
		return ErrIdempotencyStoreUnavail
	}
	if row == nil {
		_, err = s.credits.idempotency.Execute(ctx, s.slotOptions(ctx, r), func(context.Context) (any, error) { return f, nil })
		return err
	}
	// The coordinator keeps an interrupted processing record until expiry.
	// Final upstream evidence for exactly this slot is sufficient to finish it.
	body, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return repo.MarkSucceeded(ctx, row.ID, http.StatusOK, string(body), row.ExpiresAt)
}

// Both leases are held, the row is pending and the matching fence has been
// checked. A coordinator processing row here precedes the dispatch CAS or
// belongs to a proven no-op. An ambiguous dispatch never reaches this path.
func (s *ClaudeResetReservationService) releaseOrphanedProcessing(ctx context.Context, slot string) error {
	repo := s.credits.idempotency.repo
	row, err := repo.GetByScopeAndKeyHash(ctx, claudeReservationScope, HashIdempotencyKey(slot))
	if err != nil {
		return ErrIdempotencyStoreUnavail
	}
	if row == nil || row.Status != IdempotencyStatusProcessing {
		return nil
	}
	if row.LockedUntil != nil && time.Now().Before(*row.LockedUntil) {
		return ErrIdempotencyInProgress
	}
	return repo.MarkFailedRetryable(ctx, row.ID, "CLAUDE_RESET_PRE_DISPATCH", time.Now(), row.ExpiresAt)
}

func (s *ClaudeResetReservationService) execute(ctx context.Context, r *ClaudeResetReservation, session *claudeResetSession, grantID string, fenceID int64, cutoff time.Time) error {
	slot := r.slot()
	if err := s.releaseOrphanedProcessing(ctx, slot); err != nil {
		return err
	}
	opts := s.slotOptions(ctx, r)
	var marker claudeResetFence
	result, err := s.credits.idempotency.Execute(ctx, opts, func(exec context.Context) (any, error) {
		account, token, proxy, err := s.credits.account(exec, r.AccountID)
		if err != nil {
			return nil, err
		}
		if !account.IsActive() || token != session.token || proxy != session.proxy {
			return nil, errClaudeSessionChanged
		}
		now := s.credits.now().UTC()
		if !now.Before(cutoff) {
			return nil, errClaudeReservationCutoff
		}
		r.Attempt++
		if r.AttemptedAt == nil {
			r.AttemptedAt = &now
		}
		if err := s.transition(exec, r, "resetting", "", time.Time{}); err != nil {
			return nil, err
		}
		requestID := HashIdempotencyKey(fmt.Sprintf("claude-reset-request:v1:%s:%d", slot, r.Attempt))
		marker, err = s.credits.dispatch(exec, session, grantID, requestID, fenceID, claudeResetFence{Operation: HashIdempotencyKey("claude-fence:v1:" + requestID), Slot: slot, Attempt: r.Attempt}, cutoff)
		if err != nil {
			return nil, err
		}
		if marker.retryable() {
			return nil, errClaudeNoSpend
		}
		if marker.Outcome == ClaudeResetOutcomeUnknown {
			return nil, errClaudeUncertain
		}
		return marker, nil
	})
	if errors.Is(err, errClaudeSessionChanged) {
		return s.wait(ctx, r, "ACCOUNT_CHANGED", time.Minute)
	}
	if errors.Is(err, errClaudeReservationCutoff) {
		return s.transition(ctx, r, "expired", r.ErrorCode, time.Time{})
	}
	if err != nil && !errors.Is(err, errClaudeNoSpend) && !errors.Is(err, errClaudeUncertain) {
		return err
	}
	if result != nil && result.Replayed {
		receipt, err := s.receipt(ctx, r)
		if err != nil {
			return err
		}
		if receipt == nil {
			return ErrIdempotencyStoreUnavail
		}
		marker = *receipt
	}
	if err = s.applyReceipt(ctx, r, marker); err != nil || r.Status != "consumed" {
		return err
	}
	return s.recover(ctx, r, session)
}

func ProvideClaudeResetReservationService(repo ClaudeResetReservationRepository, accounts AccountRepository, credits *ClaudeResetCreditService) *ClaudeResetReservationService {
	s := NewClaudeResetReservationService(repo, accounts, credits)
	s.Start()
	return s
}

// The scanner only pages IDs. Workers perform the slower OAuth and recovery
// requests; a burst of new bookings cannot stall the minute scan.
func (s *ClaudeResetReservationService) Start() {
	s.start.Do(func() {
		for range 4 {
			s.workers.Go(func() {
				for s.ctx.Err() == nil {
					select {
					case <-s.ctx.Done():
						return
					case id := <-s.wake:
						s.processDue(id)
						s.pending.Delete(id)
					}
				}
			})
		}
		go func() {
			defer close(s.done)
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for s.ctx.Err() == nil {
				s.scan()
				select {
				case <-s.ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	})
}

func (s *ClaudeResetReservationService) Stop() {
	s.stop.Do(func() { s.cancel(); s.Start(); <-s.done; s.workers.Wait() })
}

// Create never blocks on the queue. The paged scanner can wait for capacity
// to avoid starving later IDs when the first page fills the queue.
func (s *ClaudeResetReservationService) enqueue(id int64, fromScan bool) {
	if _, ok := s.pending.LoadOrStore(id, struct{}{}); ok {
		return
	}
	if fromScan {
		select {
		case s.wake <- id:
			return
		case <-s.ctx.Done():
		}
	} else {
		select {
		case s.wake <- id:
			return
		default:
		}
	}
	s.pending.Delete(id)
}

func (s *ClaudeResetReservationService) processDue(id int64) {
	if err := s.Process(s.ctx, id); err != nil && s.ctx.Err() == nil {
		slog.Warn("claude_reset_reservation_process_failed", "account_id", id)
	}
}

func (s *ClaudeResetReservationService) scan() {
	if s.ctx.Err() != nil || s.credits.locks == nil {
		return
	}
	const key = "claude:reset-reservation:scan"
	owner := uuid.NewString()
	ok, err := s.credits.locks.TryAcquireLeaderLock(s.ctx, key, owner, time.Minute)
	if err != nil || !ok {
		return
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.credits.locks.ReleaseLeaderLock(ctx, key, owner)
	}()
	var after int64
	for s.ctx.Err() == nil {
		ids, err := s.repo.ListRunnable(s.ctx, after, 100)
		if err != nil || len(ids) == 0 {
			return
		}
		for _, id := range ids {
			if s.ctx.Err() != nil {
				return
			}
			s.enqueue(id, true)
		}
		after = ids[len(ids)-1]
	}
}
