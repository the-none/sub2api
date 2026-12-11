package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

// Copy on reads and enforce the same version contract as the SQL repository.
type claudeReservationMemory struct {
	mu         sync.Mutex
	rows       map[int64]ClaudeResetReservation
	failStatus string
}

func (m *claudeReservationMemory) Get(_ context.Context, id int64) (*ClaudeResetReservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[id]
	if !ok {
		return nil, nil
	}
	return &r, nil
}
func (m *claudeReservationMemory) GetByReservationID(_ context.Context, org, id string) (*ClaudeResetReservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		if r.ID == id && r.IdentityHash == org {
			return &r, nil
		}
	}
	return nil, nil
}
func (m *claudeReservationMemory) GetActiveByIdentity(_ context.Context, org string) (*ClaudeResetReservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		if r.IdentityHash == org && r.active() {
			return &r, nil
		}
	}
	return nil, nil
}
func (m *claudeReservationMemory) GetByAccountIDs(ctx context.Context, ids []int64) (map[int64]*ClaudeResetReservation, error) {
	out := map[int64]*ClaudeResetReservation{}
	for _, id := range ids {
		out[id], _ = m.Get(ctx, id)
	}
	return out, nil
}
func (m *claudeReservationMemory) GetActiveByIdentities(ctx context.Context, orgs []string) (map[string]*ClaudeResetReservation, error) {
	out := map[string]*ClaudeResetReservation{}
	for _, org := range orgs {
		out[org], _ = m.GetActiveByIdentity(ctx, org)
	}
	return out, nil
}
func (m *claudeReservationMemory) CompareAndSwap(_ context.Context, r *ClaudeResetReservation, v int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.Status == m.failStatus {
		return false, errors.New("write failed")
	}
	if m.rows[r.AccountID].Version != v || r.Version != v+1 {
		return false, nil
	}
	if m.rows == nil {
		m.rows = map[int64]ClaudeResetReservation{}
	}
	m.rows[r.AccountID] = *r
	return true, nil
}
func (m *claudeReservationMemory) ListRunnable(_ context.Context, after int64, limit int) ([]int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []int64
	for id, r := range m.rows {
		if id > after && r.active() {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids[:min(len(ids), limit)], nil
}

type claudeReservationAccounts struct{ AccountRepository }

func (claudeReservationAccounts) GetByID(ctx context.Context, id int64) (*Account, error) {
	a, err := (redeemAccountsStub{}).GetByID(ctx, id)
	a.Status = StatusActive
	a.Credentials["org_uuid"] = strings.ReplaceAll(redeemTestOrg, "-", "")
	return a, err
}
func (a claudeReservationAccounts) GetByIDs(ctx context.Context, ids []int64) ([]*Account, error) {
	var out []*Account
	for _, id := range ids {
		row, _ := a.GetByID(ctx, id)
		out = append(out, row)
	}
	return out, nil
}
func newReservationScenario(t *testing.T, claim string) (*ClaudeResetReservationService, *redeemFake, *time.Time, *claudeReservationMemory) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	f := &redeemFake{claim: claim, status: strings.Replace(redeemableStatus, `"id":"grant_next",`, fmt.Sprintf(`"id":"grant_next","ends_at":"%s",`, now.Add(time.Hour).Format(time.RFC3339)), 1)}
	c, _, _ := newRedeemService(t, f)
	c.now = func() time.Time { return now }
	c.accounts = claudeReservationAccounts{}
	c.SetResetReconciler(func(context.Context, int64, []string) error { return nil })
	repo := &claudeReservationMemory{}
	c.reservations = repo
	return NewClaudeResetReservationService(repo, claudeReservationAccounts{}, c), f, &now, repo
}

func TestClaudeResetReservationSlotAliasesAndPrivacy(t *testing.T) {
	ctx := context.Background()
	s, f, _, rows := newReservationScenario(t, `{"result":"reset","cleared":["five_hour","grant_next"]}`)
	_, err := s.credits.Redeem(ctx, 2, "manual")
	require.NoError(t, err)
	booked, err := s.Create(ctx, 1, 60)
	require.NoError(t, err)
	r, _ := rows.Get(ctx, 1)
	require.Equal(t, HashIdempotencyKey("claude-reset-slot:v1:"+HashIdempotencyKey("claude-org:"+redeemTestOrg)+":"+HashIdempotencyKey("claude-grant:grant_next")+":2"), r.slot())
	priorSlot := r.slot()
	view, err := s.Get(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, booked.ID, view.ID)
	batch, err := s.GetBatch(ctx, []int64{1, 2})
	require.NoError(t, err)
	require.Equal(t, batch[1], batch[2])
	_, err = s.Create(ctx, 2, 60)
	require.Equal(t, "CLAUDE_RESET_RESERVED", infraerrors.Reason(err))
	_, err = s.credits.Redeem(ctx, 2, "manual")
	require.Equal(t, "CLAUDE_RESET_RESERVED", infraerrors.Reason(err), "guard before cached manual replay")
	_, err = s.Cancel(ctx, 2, booked.ID)
	require.NoError(t, err)
	_, err = s.Cancel(ctx, 2, booked.ID)
	require.NoError(t, err, "repeat alias cancellation")
	second, err := s.Create(ctx, 2, 60)
	require.NoError(t, err)
	require.NotEqual(t, booked.ID, second.ID)
	r, _ = rows.Get(ctx, 2)
	require.Equal(t, priorSlot, r.slot())
	_, err = s.Cancel(ctx, 2, booked.ID)
	require.Error(t, err)
	require.NoError(t, s.Process(ctx, 2))
	r, _ = rows.Get(ctx, 2)
	require.Equal(t, "completed", r.Status)
	requestID := f.posts[1]["request_id"]
	require.Equal(t, HashIdempotencyKey("claude-reset-request:v1:"+priorSlot+":1"), requestID)
	journal, ok := s.credits.idempotency.repo.(*inMemoryIdempotencyRepo)
	require.True(t, ok)
	durable, err := json.Marshal([]any{r, r.view(), journal.data})
	require.NoError(t, err)
	for _, secret := range []string{requestID, f.posts[0]["request_id"], redeemTestOrg, "grant_next", "grant_other", "synthetic-token"} {
		require.NotContains(t, string(durable), secret)
	}
	_, err = s.Create(ctx, 1, 60)
	require.Equal(t, "CLAUDE_RESET_SLOT_USED", infraerrors.Reason(err))
	f.status = strings.Replace(f.status, `"resets_left":2`, `"resets_left":1`, 1)
	_, err = s.Create(ctx, 1, 60)
	require.NoError(t, err)
	r, _ = rows.Get(ctx, 1)
	require.NotEqual(t, priorSlot, r.slot())
	require.NoError(t, s.Process(ctx, 1))
	require.Equal(t, 3, f.postCount())
}
func TestClaudeResetReservationRetriesOnlyProvenNoSpend(t *testing.T) {
	for _, tc := range []struct {
		outcome string
		delay   time.Duration
	}{{"not_limited", 10 * time.Minute}, {"cooldown", 10 * time.Minute}, {"unavailable", 15 * time.Minute}} {
		t.Run(tc.outcome, func(t *testing.T) {
			ctx := context.Background()
			s, f, now, rows := newReservationScenario(t, fmt.Sprintf(`{"result":"%s"}`, tc.outcome))
			_, err := s.Create(ctx, 1, 60)
			require.NoError(t, err)
			require.NoError(t, s.Process(ctx, 1))
			r, _ := rows.Get(ctx, 1)
			require.Equal(t, "pending", r.Status)
			require.NotNil(t, r.AttemptedAt)
			require.Equal(t, now.Add(tc.delay), r.NextCheckAt)
			record, err := s.credits.idempotency.repo.GetByScopeAndKeyHash(ctx, claudeReservationScope, HashIdempotencyKey(r.slot()))
			require.NoError(t, err)
			require.Equal(t, IdempotencyStatusFailedRetryable, record.Status)
			_, err = s.Cancel(ctx, 1, r.ID)
			require.Error(t, err)
			*now = now.Add(tc.delay - time.Second)
			require.NoError(t, s.Process(ctx, 1))
			require.Equal(t, 1, f.postCount())
			*now = now.Add(time.Second)
			f.claim = `{"result":"reset","cleared":["seven_day"]}`
			require.NoError(t, s.Process(ctx, 1))
			r, _ = rows.Get(ctx, 1)
			require.Equal(t, "completed", r.Status)
			require.Equal(t, 2, r.Attempt)
			require.NotEqual(t, f.posts[0]["request_id"], f.posts[1]["request_id"])
		})
	}
}
func TestClaudeResetReservationCrashAndRecoveryDeadline(t *testing.T) {
	ctx := context.Background()
	s, f, now, rows := newReservationScenario(t, `{"result":"reset","cleared":["five_hour"]}`)
	_, err := s.Create(ctx, 1, 60)
	require.NoError(t, err)
	rows.failStatus = "consumed"
	require.Error(t, s.Process(ctx, 1))
	r, _ := rows.Get(ctx, 1)
	require.Equal(t, "resetting", r.Status)
	rows.failStatus = ""
	s.credits.SetResetReconciler(func(context.Context, int64, []string) error { return errors.New("usage unavailable") })
	f.status = `{}`
	require.NoError(t, s.Process(ctx, 1))
	r, _ = rows.Get(ctx, 1)
	require.Equal(t, "consumed", r.Status)
	require.Equal(t, *now, *r.ConsumedAt)
	*now = now.Add(10 * time.Minute)
	require.NoError(t, s.Process(ctx, 1))
	r, _ = rows.Get(ctx, 1)
	require.Equal(t, "unconfirmed", r.Status)
	require.Equal(t, "LOCAL_RECOVERY_UNCONFIRMED", r.ErrorCode)
	require.NotNil(t, r.ConsumedAt)
	require.Equal(t, []string{"five_hour"}, r.Cleared)
	require.Equal(t, 1, f.postCount())
}
func TestClaudeResetReservationAmbiguityPreservesOrgFence(t *testing.T) {
	ctx := context.Background()
	s, f, now, rows := newReservationScenario(t, "network-error")
	_, err := s.Create(ctx, 1, 60)
	require.NoError(t, err)
	require.NoError(t, s.Process(ctx, 1))
	r, _ := rows.Get(ctx, 1)
	require.Equal(t, "unknown", r.Status)
	f.status = strings.Replace(f.status, `"resets_left":2`, `"resets_left":1`, 1)
	*now = r.ExpiresAt.Add(2 * time.Minute)
	require.NoError(t, s.Process(ctx, 1))
	r, _ = rows.Get(ctx, 1)
	require.Equal(t, "unconfirmed", r.Status)
	_, err = s.credits.Redeem(ctx, 2, "another")
	require.Equal(t, "CLAUDE_RESET_UNRESOLVED", infraerrors.Reason(err))
	require.Equal(t, 1, f.postCount())
}
func TestClaudeResetReservationCutoffAndUsageGate(t *testing.T) {
	now := time.Now()
	yes, no := true, false
	b := &claudeResetBlock{Eligible: true, NextGrantID: "target"}
	g := claudeResetGrant{ID: "target", Clears: []string{"seven_day"}, UsableNow: true, ResetsLeft: 2, PercentUsed: map[string]float64{"five_hour": 90}}
	for _, required := range []*bool{nil, &yes} {
		g.UseRequiresLimit = required
		b.AtLimit = false
		require.False(t, claudeReservationUsageOK(b, g, now))
		b.AtLimit = true
		require.True(t, claudeReservationUsageOK(b, g, now))
	}
	b.AtLimit = false
	g.UseRequiresLimit = &no
	for _, pct := range []float64{0, 20, 100.01, math.NaN(), math.Inf(1)} {
		g.PercentUsed["seven_day"] = pct
		require.False(t, claudeReservationUsageOK(b, g, now))
	}
	g.PercentUsed["seven_day"] = 20.01
	require.True(t, claudeReservationUsageOK(b, g, now))
	g.Blocking = []string{"blocked"}
	require.False(t, claudeReservationUsageOK(b, g, now))
	ctx := context.Background()
	s, f, clock, rows := newReservationScenario(t, `{"result":"reset"}`)
	_, err := s.Create(ctx, 1, 60)
	require.NoError(t, err)
	f.status = strings.Replace(f.status, `"next_grant_id":"grant_next"`, `"next_grant_id":"grant_other"`, 1)
	*clock = clock.Add(54 * time.Minute)
	require.NoError(t, s.Process(ctx, 1))
	r, _ := rows.Get(ctx, 1)
	require.Equal(t, r.ExpiresAt.Add(-165*time.Second), r.NextCheckAt)
	*clock = r.ExpiresAt.Add(-90 * time.Second)
	require.NoError(t, s.Process(ctx, 1))
	r, _ = rows.Get(ctx, 1)
	require.Equal(t, "expired", r.Status)
	require.Zero(t, f.postCount())
}
func TestClaudeResetReservationProfileFailureAndStaleAlias(t *testing.T) {
	ctx := context.Background()
	s, f, now, rows := newReservationScenario(t, "")
	view, err := s.Create(ctx, 1, 60)
	require.NoError(t, err)
	do := s.credits.do
	s.credits.do = func(r *http.Request, _ string) (*http.Response, error) {
		t.Fatal("read-only alias lookup made an upstream request")
		return nil, nil
	}
	_, err = s.GetBatch(ctx, []int64{1, 2})
	require.NoError(t, err)
	s.credits.do = func(r *http.Request, proxy string) (*http.Response, error) {
		if r.URL.String() == claudeResetProfileURL {
			return nil, errors.New("network error")
		}
		return do(r, proxy)
	}
	_, err = s.Cancel(ctx, 2, view.ID)
	require.Error(t, err)
	require.NoError(t, s.Process(ctx, 1))
	r, _ := rows.Get(ctx, 1)
	require.Equal(t, now.Add(time.Minute), r.NextCheckAt)
	require.Zero(t, f.postCount())
}

func TestClaudeResetReservationRestoresInterruptedCoordinator(t *testing.T) {
	for _, tc := range []struct {
		outcome, status string
		posts           int
	}{{"reset", "completed", 1}, {"not_limited", "completed", 2}} {
		t.Run(tc.outcome, func(t *testing.T) {
			ctx := context.Background()
			s, f, now, rows := newReservationScenario(t, fmt.Sprintf(`{"result":"%s","cleared":["five_hour"]}`, tc.outcome))
			_, err := s.Create(ctx, 1, 60)
			require.NoError(t, err)
			// The process dies after journaling the upstream reply, before either final write.
			if tc.outcome == "reset" {
				rows.failStatus = "consumed"
			} else {
				rows.failStatus = "pending"
			}
			require.Error(t, s.Process(ctx, 1))
			r, _ := rows.Get(ctx, 1)
			require.Equal(t, "resetting", r.Status)
			journal, ok := s.credits.idempotency.repo.(*inMemoryIdempotencyRepo)
			require.True(t, ok)
			key := journal.key(claudeReservationScope, HashIdempotencyKey(r.slot()))
			expired := time.Now().Add(-time.Minute)
			row := journal.data[key]
			require.NotNil(t, row)
			row.Status, row.ResponseBody, row.LockedUntil = IdempotencyStatusProcessing, nil, &expired
			rows.failStatus = ""
			require.NoError(t, s.Process(ctx, 1))
			if tc.outcome == "not_limited" {
				r, _ = rows.Get(ctx, 1)
				require.Equal(t, "pending", r.Status)
				*now = r.NextCheckAt
				f.claim = `{"result":"reset","cleared":["five_hour"]}`
				require.NoError(t, s.Process(ctx, 1))
			}
			r, _ = rows.Get(ctx, 1)
			require.Equal(t, tc.status, r.Status)
			require.Equal(t, tc.posts, f.postCount())
			receipt, err := s.receipt(ctx, r)
			require.NoError(t, err)
			require.NotNil(t, receipt)
			require.Equal(t, "reset", receipt.Outcome)
		})
	}
}

func TestClaudeResetReservationTargetAndLead(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		change func(string) string
		status string
	}{
		{"changed count", func(s string) string { return strings.Replace(s, `"resets_left":2`, `"resets_left":1`, 1) }, "unavailable"},
		{"missing grant", func(string) string { return `{"cedar_ember":null}` }, "unavailable"},
		{"different next", func(s string) string {
			return strings.Replace(s, `"next_grant_id":"grant_next"`, `"next_grant_id":"grant_other"`, 1)
		}, "pending"},
		{"malformed query", func(string) string { return `{"cedar_ember":{"grants":null}}` }, "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, now, rows := newReservationScenario(t, `{"result":"reset"}`)
			_, err := s.Create(ctx, 1, 30)
			require.Error(t, err)
			_, err = s.Create(ctx, 1, 60)
			require.NoError(t, err)
			f.status = tc.change(f.status)
			require.NoError(t, s.Process(ctx, 1))
			r, _ := rows.Get(ctx, 1)
			require.Equal(t, tc.status, r.Status)
			require.Zero(t, f.postCount())
			if tc.name == "malformed query" {
				require.Equal(t, now.Add(time.Minute), r.NextCheckAt)
			}
		})
	}
	s, f, now, _ := newReservationScenario(t, "")
	f.status = redeemableStatus
	_, err := s.Create(ctx, 1, 0)
	require.Error(t, err, "missing expiry")
	f.status = strings.Replace(redeemableStatus, `"id":"grant_next",`, fmt.Sprintf(`"id":"grant_next","ends_at":"%s",`, now.Add(90*time.Second).Format(time.RFC3339)), 1)
	_, err = s.Create(ctx, 1, 0)
	require.Error(t, err, "90 second boundary")
}

func TestClaudeResetReservationRunnerWakeAndRestartScan(t *testing.T) {
	ctx := context.Background()
	s, f, _, rows := newReservationScenario(t, `{"result":"reset","cleared":["five_hour"]}`)
	_, err := s.Create(ctx, 1, 60)
	require.NoError(t, err)
	restarted := NewClaudeResetReservationService(rows, s.accounts, s.credits)
	restarted.Start()
	restarted.Start()
	t.Cleanup(restarted.Stop)
	wait := func(id int64) {
		require.Eventually(t, func() bool { r, _ := rows.Get(ctx, id); return r != nil && r.Status == "completed" }, 3*time.Second, time.Millisecond)
	}
	wait(1)
	// A new booking wakes a worker before the second minute scan.
	f.mu.Lock()
	f.status = strings.Replace(f.status, `"resets_left":2`, `"resets_left":1`, 1)
	f.mu.Unlock()
	_, err = restarted.Create(ctx, 2, 60)
	require.NoError(t, err)
	wait(2)
	restarted.Stop()
}

func TestClaudeResetReservationAliasMutationRequiresLiveOrg(t *testing.T) {
	ctx := context.Background()
	s, f, _, rows := newReservationScenario(t, "")
	booked, err := s.Create(ctx, 1, 60)
	require.NoError(t, err)
	do := s.credits.do
	s.credits.do = func(r *http.Request, p string) (*http.Response, error) {
		if r.URL.String() == claudeResetProfileURL {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"organization":{"uuid":"22222222-1111-4111-8111-111111111111"}}`))}, nil
		}
		return do(r, p)
	}
	alias, err := s.Get(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, booked.ID, alias.ID)
	_, err = s.Cancel(ctx, 2, booked.ID)
	require.Error(t, err)
	require.NoError(t, s.Process(ctx, 1))
	r, _ := rows.Get(ctx, 1)
	require.Equal(t, "invalidated", r.Status)
	require.Zero(t, f.postCount())
}

func TestClaudeResetReservationPrivateStatusValues(t *testing.T) {
	b := claudeResetBlock{NextGrantID: "grant_next", Grants: []claudeResetGrant{{ID: "grant_next", ResetsLeft: 1, Label: "org " + redeemTestOrg, Clears: []string{"five_hour", "grant_next"}, PercentUsed: map[string]float64{"grant_next": 95}, Blocking: []string{strings.Repeat("f", 64)}}}}
	raw, err := json.Marshal(projectClaudeResetCredits(&b, time.Now()))
	require.NoError(t, err)
	for _, secret := range []string{redeemTestOrg, "grant_next", strings.Repeat("f", 64)} {
		require.NotContains(t, string(raw), secret)
	}
	require.Contains(t, string(raw), "five_hour")
}

func TestClaudeResetReservationHonorsManualCooldownDuringUsageLag(t *testing.T) {
	ctx := context.Background()
	s, f, now, rows := newReservationScenario(t, "")
	until := now.Add(45 * time.Minute)
	f.claim = fmt.Sprintf(`{"result":"cooldown","cooldown_until":"%s"}`, until.Format(time.RFC3339))
	_, err := s.credits.Redeem(ctx, 2, "manual")
	require.NoError(t, err)
	_, err = s.Create(ctx, 1, 60)
	require.NoError(t, err)
	require.NoError(t, s.Process(ctx, 1))
	r, _ := rows.Get(ctx, 1)
	require.Equal(t, "pending", r.Status)
	require.Equal(t, "cooldown", r.ErrorCode)
	require.Equal(t, 1, f.postCount(), "only the manual request reached the provider")
}
