package service

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestValidateUsageAlertWebhookByType(t *testing.T) {
	jsonPost := &UsageAlertWebhook{
		Name:       "json",
		Type:       UsageAlertWebhookTypeJSONPost,
		RetryCount: 1,
	}
	require.ErrorContains(t, validateUsageAlertWebhook(jsonPost), "webhook url is required")

	telegram := &UsageAlertWebhook{
		Name: "telegram",
		Type: UsageAlertWebhookTypeTelegram,
		Config: map[string]any{
			"bot_token": "123456:abcDEF",
			"chat_id":   "-1001234567890",
		},
		RetryCount: 1,
	}
	require.NoError(t, validateUsageAlertWebhook(telegram))
}

func TestValidateUsageAlertRuleRejectsInvalidStepPercent(t *testing.T) {
	negative := -0.1
	rule := validUsageAlertRuleForTest()
	rule.StepPercent = &negative
	require.ErrorContains(t, validateUsageAlertRule(rule), "step_percent must be between 0 and 100")

	tooLarge := 100.1
	rule = validUsageAlertRuleForTest()
	rule.StepPercent = &tooLarge
	require.ErrorContains(t, validateUsageAlertRule(rule), "step_percent must be between 0 and 100")

	zero := 0.0
	rule = validUsageAlertRuleForTest()
	rule.StepPercent = &zero
	require.NoError(t, validateUsageAlertRule(rule))
}

func TestValidateUsageAlertRuleRejectsSonnetWindow(t *testing.T) {
	rule := validUsageAlertRuleForTest()
	rule.Window = "7d_sonnet"

	require.ErrorIs(t, validateUsageAlertRule(rule), ErrUsageAlertInvalidWindow)
}

func TestValidateUsageAlertRuleNormalizesUsageType(t *testing.T) {
	rule := validUsageAlertRuleForTest()
	rule.UsageType = ""
	require.NoError(t, validateUsageAlertRule(rule))
	require.Equal(t, UsageAlertTypeOverall, rule.UsageType)

	rule = validUsageAlertRuleForTest()
	rule.UsageType = UsageAlertTypeSpark
	require.NoError(t, validateUsageAlertRule(rule))

	rule.UsageType = "bad type!"
	require.ErrorIs(t, validateUsageAlertRule(rule), ErrUsageAlertInvalidUsageType)
}

func TestUsageAlertTypeSupportsPlatformAndWindow(t *testing.T) {
	require.True(t, usageAlertTypeSupportsRule(UsageAlertPlatformOpenAI, UsageAlertTypeSpark, UsageAlertWindow5h))
	require.True(t, usageAlertTypeSupportsRule(UsageAlertPlatformAnthropic, UsageAlertTypeFable, UsageAlertWindow7d))
	require.False(t, usageAlertTypeSupportsRule(UsageAlertPlatformAnthropic, UsageAlertTypeFable, UsageAlertWindow5h))
	require.False(t, usageAlertTypeSupportsRule(UsageAlertPlatformOpenAI, UsageAlertTypeFable, UsageAlertWindow7d))
}

func TestUsageAlertSnapshotsKeepFableAsOverallSubLimit(t *testing.T) {
	overallReset := time.Date(2026, 7, 19, 8, 0, 0, 0, time.UTC)
	fableReset := overallReset.Add(time.Hour)
	snapshots := usageAlertSnapshotsFromUsageInfo(42, UsageAlertPlatformAnthropic, UsageAlertSourceClaudeUsageAPI, &UsageInfo{
		FiveHour:      &UsageProgress{Utilization: 25},
		SevenDay:      &UsageProgress{Utilization: 40, ResetsAt: &overallReset},
		SevenDayFable: &UsageProgress{Utilization: 65, ResetsAt: &fableReset},
	}, time.Date(2026, 7, 12, 8, 0, 0, 0, time.UTC))

	require.Len(t, snapshots, 2)
	require.Equal(t, UsageAlertTypeOverall, snapshots[0].UsageType)
	require.Equal(t, UsageAlertRelationPrimary, snapshots[0].UsageRelation)
	require.Equal(t, 40.0, snapshots[0].Windows[UsageAlertWindow7d].UsedPercent)
	require.Equal(t, UsageAlertTypeFable, snapshots[1].UsageType)
	require.Equal(t, UsageAlertRelationSubLimit, snapshots[1].UsageRelation)
	require.Equal(t, UsageAlertTypeOverall, snapshots[1].ParentUsageType)
	require.Equal(t, 65.0, snapshots[1].Windows[UsageAlertWindow7d].UsedPercent)
	require.Equal(t, overallReset, *snapshots[1].Windows[UsageAlertWindow7d].ResetAt)
}

func TestUsageAlertSnapshotsExcludeUnknownUtilization(t *testing.T) {
	now := time.Now()
	usage := &UsageInfo{
		FiveHour:      &UsageProgress{UtilizationUnknown: true, WindowStats: &WindowStats{}},
		SevenDay:      &UsageProgress{UtilizationUnknown: true, WindowStats: &WindowStats{}},
		SevenDayFable: &UsageProgress{UtilizationUnknown: true},
	}
	for _, platform := range []string{UsageAlertPlatformOpenAI, UsageAlertPlatformAnthropic} {
		require.Empty(t, usageAlertSnapshotsFromUsageInfo(42, platform, UsageAlertSourceOpenAICodexProbe, usage, now),
			"local request statistics must not be interpreted as 0%% upstream utilization")
	}

	usage.SevenDay = &UsageProgress{Utilization: 0}
	snapshots := usageAlertSnapshotsFromUsageInfo(42, UsageAlertPlatformOpenAI, UsageAlertSourceOpenAICodexProbe, usage, now)
	require.Len(t, snapshots, 1)
	require.Len(t, snapshots[0].Windows, 1)
	require.Equal(t, 0.0, snapshots[0].Windows[UsageAlertWindow7d].UsedPercent,
		"an explicitly observed zero remains valid")
	require.NotContains(t, snapshots[0].Windows, UsageAlertWindow5h)
}

func TestEnsureUsageAlertRuleNameBuildsDefault(t *testing.T) {
	step := 5.0
	minReset := 24.0
	rule := validUsageAlertRuleForTest()
	rule.Name = " "
	rule.RealAccount = &RealAccount{Name: "OpenAI Main"}
	rule.StepPercent = &step
	rule.MinResetAfterHours = &minReset

	ensureUsageAlertRuleName(rule)

	require.Contains(t, rule.Name, "OpenAI Main")
	require.Contains(t, rule.Name, "OpenAI")
	require.Contains(t, rule.Name, "7d")
	require.Contains(t, rule.Name, "remaining")
	require.Contains(t, rule.Name, "<= 20%")
	require.Contains(t, rule.Name, "step 5%")
	require.Contains(t, rule.Name, "reset left 24h")
	require.Contains(t, rule.Name, "cooldown 60m")
}

func TestEnsureUsageAlertRuleNameTruncatesByRune(t *testing.T) {
	rule := validUsageAlertRuleForTest()
	rule.Name = strings.Repeat("测", usageAlertRuleNameMaxLength+5)

	ensureUsageAlertRuleName(rule)

	require.Len(t, []rune(rule.Name), usageAlertRuleNameMaxLength)
}

func TestUsageAlertStepAllowsTriggerRequiresCooldownAndStep(t *testing.T) {
	now := time.Date(2026, 6, 28, 10, 0, 0, 0, time.UTC)
	step := 5.0
	lastValue := 18.0
	lastTriggeredAt := now.Add(-30 * time.Minute)
	rule := &UsageAlertRule{
		Operator:        UsageAlertOperatorLTE,
		Threshold:       20,
		StepPercent:     &step,
		CooldownMinutes: 60,
	}
	state := &UsageAlertState{
		LastStatus:      UsageAlertStatusTriggered,
		LastTriggeredAt: &lastTriggeredAt,
		LastValue:       &lastValue,
	}

	require.True(t, usageAlertStepAllowsTrigger(nil, rule, 18, now))
	require.False(t, usageAlertStepAllowsTrigger(state, rule, 12, now))

	lastTriggeredAt = now.Add(-2 * time.Hour)
	state.LastTriggeredAt = &lastTriggeredAt
	require.False(t, usageAlertStepAllowsTrigger(state, rule, 19, now))
	require.True(t, usageAlertStepAllowsTrigger(state, rule, 14, now))
}

func TestUsageAlertStepAllowsTriggerSupportsIncreasingMetric(t *testing.T) {
	now := time.Date(2026, 6, 28, 10, 0, 0, 0, time.UTC)
	step := 5.0
	lastValue := 80.0
	lastTriggeredAt := now.Add(-2 * time.Hour)
	rule := &UsageAlertRule{
		Operator:        UsageAlertOperatorGTE,
		Threshold:       80,
		StepPercent:     &step,
		CooldownMinutes: 60,
	}
	state := &UsageAlertState{
		LastStatus:      UsageAlertStatusTriggered,
		LastTriggeredAt: &lastTriggeredAt,
		LastValue:       &lastValue,
	}

	require.False(t, usageAlertStepAllowsTrigger(state, rule, 84, now))
	require.True(t, usageAlertStepAllowsTrigger(state, rule, 85, now))
}

func TestUsageAlertStepAllowsTriggerWithZeroCooldown(t *testing.T) {
	now := time.Date(2026, 6, 28, 10, 0, 0, 0, time.UTC)
	step := 20.0
	lastValue := 20.0
	lastTriggeredAt := now
	rule := &UsageAlertRule{
		Operator:        UsageAlertOperatorGTE,
		Threshold:       20,
		StepPercent:     &step,
		CooldownMinutes: 0,
	}
	state := &UsageAlertState{
		LastStatus:      UsageAlertStatusTriggered,
		LastTriggeredAt: &lastTriggeredAt,
		LastValue:       &lastValue,
	}

	require.True(t, usageAlertStepAllowsTrigger(state, rule, 40, now))
}

func TestUsageAlertStepLevelUsesFixedThresholds(t *testing.T) {
	step := 20.0
	rule := &UsageAlertRule{
		Operator:        UsageAlertOperatorGTE,
		Threshold:       20,
		StepPercent:     &step,
		CooldownMinutes: 240,
	}

	tests := []struct {
		value float64
		level float64
	}{
		{value: 20.1, level: 20},
		{value: 40, level: 40},
		{value: 67.5, level: 60},
		{value: 80.2, level: 80},
		{value: 100, level: 100},
	}
	for _, tt := range tests {
		level, ok := usageAlertStepLevel(rule, tt.value)
		require.True(t, ok)
		require.Equal(t, tt.level, level)
	}

	now := time.Date(2026, 7, 17, 20, 0, 0, 0, time.UTC)
	lastTriggeredAt := now.Add(-5 * time.Hour)
	firstSample := 20.1
	state := &UsageAlertState{
		LastStatus:      UsageAlertStatusTriggered,
		LastTriggeredAt: &lastTriggeredAt,
		LastValue:       &firstSample,
	}
	require.True(t, usageAlertStepAllowsTrigger(state, rule, 40, now), "a 20.1%% first sample must not shift the next level to 40.1%%")
}

func TestCommitUsageAlertTriggerPersistsFixedStepLevelInsteadOfSampleValue(t *testing.T) {
	step := 20.0
	realAccountID := int64(1)
	rule := &UsageAlertRule{
		ID:              9,
		RealAccountID:   &realAccountID,
		UsageType:       UsageAlertTypeOverall,
		Window:          UsageAlertWindow7d,
		Metric:          UsageAlertMetricUsed,
		Operator:        UsageAlertOperatorGTE,
		Threshold:       20,
		StepPercent:     &step,
		CooldownMinutes: 240,
		Enabled:         true,
	}
	repo := &usageAlertGenerationStateRepoStub{}
	svc := NewUsageAlertService(repo, nil)
	current := &UsageAlertSnapshot{
		RealAccountID: realAccountID,
		UsageType:     UsageAlertTypeOverall,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 43.7, RemainingPercent: 56.3},
		},
	}

	triggers, err := svc.evaluateRules(context.Background(), nil, current, []*UsageAlertRule{rule})

	require.NoError(t, err)
	require.Len(t, triggers, 1)
	require.Nil(t, repo.lastUpsertedState, "evaluation must not advance state before webhook delivery")
	require.NoError(t, svc.commitUsageAlertTrigger(triggers[0], realAccountID))
	require.NotNil(t, repo.lastUpsertedState)
	require.Equal(t, 40.0, *repo.lastUpsertedState.LastValue)
	require.Equal(t, 43.7, triggers[0].Value, "webhook event should retain the actual sampled value")
}

func TestUsageAlertStepTimelineEmitsTwentyThroughOneHundredAcrossSeventeenHours(t *testing.T) {
	step := 20.0
	rule := &UsageAlertRule{
		Operator:        UsageAlertOperatorGTE,
		Threshold:       20,
		StepPercent:     &step,
		CooldownMinutes: 240,
	}
	start := time.Date(2026, 7, 16, 0, 0, 0, 0, time.UTC)
	samples := []struct {
		after time.Duration
		value float64
	}{
		{after: 0, value: 20.2},
		{after: 2 * time.Hour, value: 39.8},
		{after: 4*time.Hour + time.Minute, value: 40.1},
		{after: 8*time.Hour + 2*time.Minute, value: 60.4},
		{after: 12*time.Hour + 3*time.Minute, value: 80.6},
		{after: 17 * time.Hour, value: 100},
	}

	var state *UsageAlertState
	triggeredLevels := make([]float64, 0, 5)
	for _, sample := range samples {
		now := start.Add(sample.after)
		if !usageAlertStepAllowsTrigger(state, rule, sample.value, now) {
			continue
		}
		level, ok := usageAlertStepLevel(rule, sample.value)
		require.True(t, ok)
		triggeredAt := now
		state = &UsageAlertState{
			LastStatus:      UsageAlertStatusTriggered,
			LastTriggeredAt: &triggeredAt,
			LastValue:       &level,
		}
		triggeredLevels = append(triggeredLevels, level)
	}

	require.Equal(t, []float64{20, 40, 60, 80, 100}, triggeredLevels)
}

func TestDeliverJSONPostWebhook(t *testing.T) {
	var got UsageAlertWebhookEvent
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		require.Equal(t, "Sub2API-UsageAlert/1.0", r.Header.Get("User-Agent"))
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	svc := &UsageAlertService{httpClient: server.Client()}
	event := UsageAlertWebhookEvent{
		Event:       "account.usage_alert",
		EventID:     "evt-test",
		TriggeredAt: time.Now().UTC(),
		RuleName:    "low remaining",
		Window:      UsageAlertWindow7d,
	}
	err := svc.deliverWebhookWithRetry(context.Background(), UsageAlertWebhook{
		Name:       "json",
		Type:       UsageAlertWebhookTypeJSONPost,
		URL:        server.URL,
		Enabled:    true,
		RetryCount: 0,
	}, event)
	require.NoError(t, err)
	require.Equal(t, "evt-test", got.EventID)
}

type usageAlertDeliveryRepoStub struct {
	UsageAlertRepository
	mu       sync.Mutex
	snapshot *UsageAlertSnapshot
	state    *UsageAlertState
	states   map[int64]*UsageAlertState
	rule     *UsageAlertRule
	rules    []*UsageAlertRule
	webhook  *UsageAlertWebhook
	webhooks []*UsageAlertWebhook
	receipts map[string]bool
}

func (s *usageAlertDeliveryRepoStub) GetSnapshot(_ context.Context, _ int64, _ string) (*UsageAlertSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshot, nil
}

func (s *usageAlertDeliveryRepoStub) UpsertSnapshot(_ context.Context, snapshot *UsageAlertSnapshot) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snapshot != nil && snapshot.SampledAt.Before(s.snapshot.SampledAt) {
		return false, nil
	}
	s.snapshot = snapshot
	return true, nil
}

func (s *usageAlertDeliveryRepoStub) ListEnabledRules(_ context.Context, _ int64, _ string) ([]*UsageAlertRule, error) {
	if s.rules != nil {
		return s.rules, nil
	}
	return []*UsageAlertRule{s.rule}, nil
}

func (s *usageAlertDeliveryRepoStub) ListEnabledWebhooksForRealAccount(_ context.Context, _ int64) ([]*UsageAlertWebhook, error) {
	if s.webhooks != nil {
		return s.webhooks, nil
	}
	return []*UsageAlertWebhook{s.webhook}, nil
}

func (s *usageAlertDeliveryRepoStub) GetRealAccount(_ context.Context, id int64) (*RealAccount, error) {
	return &RealAccount{ID: id, Name: "OpenAI Main", Platform: UsageAlertPlatformOpenAI}, nil
}

func (s *usageAlertDeliveryRepoStub) GetState(_ context.Context, _, ruleID int64, _, _ string) (*UsageAlertState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states != nil {
		return s.states[ruleID], nil
	}
	return s.state, nil
}

func (s *usageAlertDeliveryRepoStub) UpsertState(_ context.Context, state *UsageAlertState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states != nil {
		s.states[state.RuleID] = state
	}
	s.state = state
	return nil
}

func (s *usageAlertDeliveryRepoStub) ClaimWebhookDelivery(_ context.Context, eventID string, _, _, webhookID int64, _ string, _ time.Duration) (UsageAlertDeliveryClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.receipts == nil {
		s.receipts = make(map[string]bool)
	}
	key := fmt.Sprintf("%s:%d", eventID, webhookID)
	if s.receipts[key] {
		return UsageAlertDeliveryAlreadyDelivered, nil
	}
	return UsageAlertDeliveryClaimed, nil
}

func (s *usageAlertDeliveryRepoStub) CompleteWebhookDelivery(_ context.Context, eventID string, webhookID int64, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.receipts == nil {
		s.receipts = make(map[string]bool)
	}
	s.receipts[fmt.Sprintf("%s:%d", eventID, webhookID)] = true
	return nil
}

func (s *usageAlertDeliveryRepoStub) ReleaseWebhookDelivery(_ context.Context, _ string, _ int64, _ string) error {
	return nil
}

func (s *usageAlertDeliveryRepoStub) currentState() *UsageAlertState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *usageAlertDeliveryRepoStub) currentStateForRule(ruleID int64) *UsageAlertState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.states[ruleID]
}

func TestObserveAsyncRetriesUncommittedTriggerAfterWebhookFailure(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	realAccountID := int64(1)
	step := 20.0
	repo := &usageAlertDeliveryRepoStub{
		rule: &UsageAlertRule{
			ID:              9,
			RealAccountID:   &realAccountID,
			UsageType:       UsageAlertTypeOverall,
			Window:          UsageAlertWindow7d,
			Metric:          UsageAlertMetricUsed,
			Operator:        UsageAlertOperatorGTE,
			Threshold:       20,
			StepPercent:     &step,
			CooldownMinutes: 60,
			Enabled:         true,
		},
		webhook: &UsageAlertWebhook{
			Name:       "json",
			Type:       UsageAlertWebhookTypeJSONPost,
			URL:        server.URL,
			Enabled:    true,
			RetryCount: 0,
		},
	}
	svc := NewUsageAlertService(repo, nil)
	svc.httpClient = server.Client()
	sampledAt := time.Now().UTC()
	snapshot := UsageAlertSnapshot{
		AccountID:     2,
		RealAccountID: realAccountID,
		UsageType:     UsageAlertTypeOverall,
		Platform:      UsageAlertPlatformOpenAI,
		SampledAt:     sampledAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 20, RemainingPercent: 80},
		},
	}

	retry := svc.observeAsync(snapshot)
	require.True(t, retry, "failed terminal delivery must remain queued for background retry")
	require.Nil(t, repo.currentState(), "failed delivery must leave the trigger eligible for retry")

	snapshot.SampledAt = sampledAt.Add(time.Minute)
	require.False(t, svc.observeAsync(snapshot))

	require.Equal(t, int32(2), requests.Load())
	require.Equal(t, UsageAlertStatusTriggered, repo.currentState().LastStatus)
}

func TestObserveAsyncRetriesOnlyUndeliveredWebhookWithStableEventID(t *testing.T) {
	var healthyRequests atomic.Int32
	var flakyRequests atomic.Int32
	var eventIDsMu sync.Mutex
	var eventIDs []string
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		healthyRequests.Add(1)
		var event UsageAlertWebhookEvent
		require.NoError(t, json.NewDecoder(r.Body).Decode(&event))
		eventIDsMu.Lock()
		eventIDs = append(eventIDs, event.EventID)
		eventIDsMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer healthy.Close()
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := flakyRequests.Add(1)
		var event UsageAlertWebhookEvent
		require.NoError(t, json.NewDecoder(r.Body).Decode(&event))
		eventIDsMu.Lock()
		eventIDs = append(eventIDs, event.EventID)
		eventIDsMu.Unlock()
		if attempt == 1 {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer flaky.Close()

	realAccountID := int64(1)
	repo := &usageAlertDeliveryRepoStub{
		rule: &UsageAlertRule{
			ID:              9,
			RealAccountID:   &realAccountID,
			UsageType:       UsageAlertTypeOverall,
			Window:          UsageAlertWindow7d,
			Metric:          UsageAlertMetricUsed,
			Operator:        UsageAlertOperatorGTE,
			Threshold:       20,
			CooldownMinutes: 0,
			Enabled:         true,
		},
		webhooks: []*UsageAlertWebhook{
			{ID: 1, Name: "healthy", Type: UsageAlertWebhookTypeJSONPost, URL: healthy.URL, Enabled: true},
			{ID: 2, Name: "flaky", Type: UsageAlertWebhookTypeJSONPost, URL: flaky.URL, Enabled: true},
		},
	}
	svc := NewUsageAlertService(repo, nil)
	svc.httpClient = healthy.Client()
	resetAt := time.Now().UTC().Add(7 * 24 * time.Hour)
	snapshot := UsageAlertSnapshot{
		AccountID:     2,
		RealAccountID: realAccountID,
		UsageType:     UsageAlertTypeOverall,
		Platform:      UsageAlertPlatformOpenAI,
		SampledAt:     time.Now().UTC(),
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 20, RemainingPercent: 80, ResetAt: &resetAt},
		},
	}

	svc.observeAsync(snapshot)
	require.Nil(t, repo.currentState())
	snapshot.SampledAt = snapshot.SampledAt.Add(time.Minute)
	snapshot.Windows[UsageAlertWindow7d] = UsageAlertWindowSnapshot{UsedPercent: 25, RemainingPercent: 75, ResetAt: &resetAt}
	svc.observeAsync(snapshot)

	require.Equal(t, int32(1), healthyRequests.Load(), "a delivered endpoint must not be resent")
	require.Equal(t, int32(2), flakyRequests.Load())
	require.Equal(t, UsageAlertStatusTriggered, repo.currentState().LastStatus)
	eventIDsMu.Lock()
	require.Len(t, eventIDs, 3)
	require.Equal(t, eventIDs[0], eventIDs[1])
	require.Equal(t, eventIDs[1], eventIDs[2])
	eventIDsMu.Unlock()
}

func TestObserveAsyncRetriesThresholdCrossingFromNormalState(t *testing.T) {
	var healthyRequests, flakyRequests atomic.Int32
	eventIDs := make(chan string, 2)
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		healthyRequests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer healthy.Close()
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event UsageAlertWebhookEvent
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Errorf("decode event: %v", err)
		}
		eventIDs <- event.EventID
		if flakyRequests.Add(1) == 1 {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer flaky.Close()

	realAccountID := int64(1)
	repo := &usageAlertDeliveryRepoStub{
		rule: &UsageAlertRule{
			ID: 9, RealAccountID: &realAccountID, Platform: UsageAlertPlatformOpenAI,
			UsageType: UsageAlertTypeOverall, Window: UsageAlertWindow7d,
			Metric: UsageAlertMetricUsed, Operator: UsageAlertOperatorGTE,
			Threshold: 20, CooldownMinutes: 0, Enabled: true,
		},
		webhooks: []*UsageAlertWebhook{
			{ID: 1, Name: "healthy", URL: healthy.URL, Enabled: true},
			{ID: 2, Name: "flaky", URL: flaky.URL, Enabled: true},
		},
	}
	svc := NewUsageAlertService(repo, nil)
	svc.httpClient = healthy.Client()
	snapshot := UsageAlertSnapshot{
		AccountID: 2, RealAccountID: realAccountID, UsageType: UsageAlertTypeOverall,
		Platform: UsageAlertPlatformOpenAI, SampledAt: time.Now().UTC(),
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 10, RemainingPercent: 90},
		},
	}
	require.False(t, svc.observeAsync(snapshot))
	require.Equal(t, UsageAlertStatusNormal, repo.currentState().LastStatus)

	snapshot.SampledAt = snapshot.SampledAt.Add(time.Minute)
	snapshot.Windows = map[string]UsageAlertWindowSnapshot{
		UsageAlertWindow7d: {UsedPercent: 20, RemainingPercent: 80},
	}
	require.True(t, svc.observeAsync(snapshot))
	require.Equal(t, UsageAlertStatusNormal, repo.currentState().LastStatus)
	// The failed attempt already persisted this sample. A retry must use the
	// uncommitted rule state, even though the snapshots no longer cross 20%.
	require.False(t, svc.observeAsync(snapshot))
	require.Equal(t, int32(1), healthyRequests.Load())
	require.Equal(t, int32(2), flakyRequests.Load())
	require.Equal(t, <-eventIDs, <-eventIDs)
	require.Equal(t, UsageAlertStatusTriggered, repo.currentState().LastStatus)

	snapshot.SampledAt = snapshot.SampledAt.Add(time.Minute)
	require.False(t, svc.observeAsync(snapshot))
	require.Equal(t, int32(1), healthyRequests.Load())
	require.Equal(t, int32(2), flakyRequests.Load(), "successful edge-only alerts must not repeat")
}

func TestCodexWeeklyResetWaitsForAuthorityAcrossAlternatingHeaders(t *testing.T) {
	events := make(chan string, 32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event UsageAlertWebhookEvent
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Error(err)
		}
		events <- event.Event
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	repo := &usageAlertDeliveryRepoStub{
		states:  make(map[int64]*UsageAlertState),
		webhook: &UsageAlertWebhook{ID: 1, Name: "weekly", Type: UsageAlertWebhookTypeJSONPost, URL: server.URL, Enabled: true},
	}
	for i, threshold := range []float64{20, 80} {
		rule := validUsageAlertRuleForTest()
		rule.ID = int64(i + 1)
		rule.Metric, rule.Operator, rule.Threshold = UsageAlertMetricUsed, UsageAlertOperatorGTE, threshold
		step := []float64{20, 5}[i]
		rule.StepPercent = &step
		repo.rules = append(repo.rules, rule)
	}
	svc := NewUsageAlertService(repo, nil)
	defer svc.Stop()
	svc.httpClient = server.Client()
	refresh := &usageAlertBoundaryRefreshRecorder{}
	svc.SetOpenAICodexBoundaryRefresher(refresh)
	now := time.Now().UTC()
	oldReset, newReset := now.Add(3*24*time.Hour), now.Add(7*24*time.Hour)
	observe := func(source string, used float64, reset time.Time) {
		now = now.Add(30 * time.Second)
		retry := svc.observeAsync(UsageAlertSnapshot{
			AccountID: 2, RealAccountID: 1, Platform: UsageAlertPlatformOpenAI,
			UsageType: UsageAlertTypeOverall, Source: source, SampledAt: now,
			Windows: map[string]UsageAlertWindowSnapshot{
				UsageAlertWindow7d: {UsedPercent: used, RemainingPercent: 100 - used, ResetAt: &reset},
			},
		})
		require.False(t, retry)
	}
	observe(UsageAlertSourceOpenAICodexHeaders, 92, oldReset)
	require.Len(t, events, 2)
	require.Equal(t, UsageAlertEventTriggered, <-events)
	require.Equal(t, UsageAlertEventTriggered, <-events)

	// Under load the Usage API itself can lag the headers by several points.
	// A dip at the same future horizon must not mint a new reset event.
	for i := 0; i < 3; i++ {
		observe(UsageAlertSourceOpenAICodexHeaders, 91.5, oldReset)
		observe(UsageAlertSourceOpenAICodexUsageAPI, 90, oldReset.Add(time.Minute))
		observe(UsageAlertSourceOpenAICodexHeaders, 92, oldReset)
	}
	require.Len(t, events, 0)
	require.Zero(t, refresh.calls)

	// The projected boundary is still days away. Old and new responses overlap.
	for i := 0; i < 3; i++ {
		observe(UsageAlertSourceOpenAICodexHeaders, 0, newReset)
		observe(UsageAlertSourceOpenAICodexProbe, 92, oldReset)
	}
	observe(UsageAlertSourceOpenAICodexHeaders, 1, newReset)
	require.Len(t, events, 0)
	require.Equal(t, 1, refresh.calls)
	require.True(t, refresh.force)
	observe(UsageAlertSourceOpenAICodexUsageAPI, 1, newReset)
	observe(UsageAlertSourceOpenAICodexHeaders, 92, oldReset)
	observe(UsageAlertSourceOpenAICodexUsageAPI, 92, oldReset)
	observe(UsageAlertSourceOpenAICodexUsageAPI, 1, newReset)
	require.Len(t, events, 1)
	require.Equal(t, UsageAlertEventReset, <-events)
	require.Equal(t, int64(2), repo.snapshot.Windows[UsageAlertWindow7d].Generation)
	observe(UsageAlertSourceOpenAICodexHeaders, 21, newReset)
	require.Len(t, events, 1)
	require.Equal(t, UsageAlertEventTriggered, <-events)
}

func TestObserveAsyncDeduplicatesAccountResetPerWebhookAcrossRules(t *testing.T) {
	var firstRequests atomic.Int32
	var secondRequests atomic.Int32
	var got UsageAlertWebhookEvent
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstRequests.Add(1)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	secondServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondRequests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer secondServer.Close()

	realAccountID := int64(1)
	manualAt := time.Date(2026, 8, 13, 0, 11, 12, 0, time.UTC)
	manualResetAt := manualAt.Add(7 * 24 * time.Hour)
	officialAt := manualAt.Add(11*time.Hour + 22*time.Minute)
	officialResetAt := manualResetAt.Add(11*time.Hour + 22*time.Minute)
	rule20 := &UsageAlertRule{
		ID: 7, Name: "used 20", Platform: UsageAlertPlatformOpenAI, RealAccountID: &realAccountID,
		UsageType: UsageAlertTypeOverall, Window: UsageAlertWindow7d, Metric: UsageAlertMetricUsed,
		Operator: UsageAlertOperatorGTE, Threshold: 20, Enabled: true,
	}
	rule80 := &UsageAlertRule{
		ID: 8, Name: "used 80", Platform: UsageAlertPlatformOpenAI, RealAccountID: &realAccountID,
		UsageType: UsageAlertTypeOverall, Window: UsageAlertWindow7d, Metric: UsageAlertMetricUsed,
		Operator: UsageAlertOperatorGTE, Threshold: 80, Enabled: true,
	}
	repo := &usageAlertDeliveryRepoStub{
		snapshot: &UsageAlertSnapshot{
			AccountID: 2, RealAccountID: realAccountID, UsageType: UsageAlertTypeOverall,
			Platform: UsageAlertPlatformOpenAI, Source: UsageAlertSourceOpenAIQuotaReset, SampledAt: manualAt,
			Windows: map[string]UsageAlertWindowSnapshot{
				// The manual redemption had not taken effect yet when it was
				// probed, so the official reset is what actually rolls usage back.
				UsageAlertWindow7d: {
					UsedPercent: 88, RemainingPercent: 12, ResetAt: &manualResetAt, SampledAt: &manualAt,
					Generation: 3, OfficialResetAnchorAt: &manualResetAt, AwaitingOfficialReset: true,
				},
			},
		},
		states: map[int64]*UsageAlertState{
			7: {RealAccountID: realAccountID, RuleID: 7, UsageType: UsageAlertTypeOverall, Window: UsageAlertWindow7d, LastStatus: UsageAlertStatusNormal, LastGeneration: 3},
			8: {RealAccountID: realAccountID, RuleID: 8, UsageType: UsageAlertTypeOverall, Window: UsageAlertWindow7d, LastStatus: UsageAlertStatusNormal, LastGeneration: 3},
		},
		rules: []*UsageAlertRule{rule20, rule80},
		webhooks: []*UsageAlertWebhook{
			{ID: 1, Name: "json-1", Type: UsageAlertWebhookTypeJSONPost, URL: server.URL, Enabled: true},
			{ID: 2, Name: "json-2", Type: UsageAlertWebhookTypeJSONPost, URL: secondServer.URL, Enabled: true},
		},
	}
	svc := NewUsageAlertService(repo, nil)
	svc.httpClient = server.Client()

	retry := svc.observeAsync(UsageAlertSnapshot{
		AccountID: 2, RealAccountID: realAccountID, UsageType: UsageAlertTypeOverall,
		Platform: UsageAlertPlatformOpenAI, Source: UsageAlertSourceOpenAICodexUsageAPI, SampledAt: officialAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 17, RemainingPercent: 83, ResetAt: &officialResetAt},
		},
	})

	require.False(t, retry)
	require.Equal(t, int32(1), firstRequests.Load())
	require.Equal(t, int32(1), secondRequests.Load())
	require.Equal(t, UsageAlertEventReset, got.Event)
	require.Zero(t, got.RuleID)
	require.Empty(t, got.RuleName)
	require.Equal(t, UsageAlertWindow7d, got.Window)
	require.Equal(t, int64(4), repo.currentStateForRule(7).LastGeneration)
	require.Equal(t, int64(4), repo.currentStateForRule(8).LastGeneration)
	require.Equal(t, UsageAlertStatusNormal, repo.currentStateForRule(7).LastStatus)
	require.Equal(t, UsageAlertStatusNormal, repo.currentStateForRule(8).LastStatus)
}

func TestObservePreservesFailedTriggerWhenRecoverySampleWakesBackoff(t *testing.T) {
	var requests atomic.Int32
	var eventsMu sync.Mutex
	var events []UsageAlertWebhookEvent
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event UsageAlertWebhookEvent
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Errorf("decode event: %v", err)
		}
		eventsMu.Lock()
		events = append(events, event)
		eventsMu.Unlock()
		if requests.Add(1) == 1 {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	realAccountID := int64(1)
	repo := &usageAlertDeliveryRepoStub{
		rule: &UsageAlertRule{
			ID:              9,
			RealAccountID:   &realAccountID,
			UsageType:       UsageAlertTypeOverall,
			Window:          UsageAlertWindow7d,
			Metric:          UsageAlertMetricUsed,
			Operator:        UsageAlertOperatorGTE,
			Threshold:       20,
			CooldownMinutes: 0,
			Enabled:         true,
		},
		webhook: &UsageAlertWebhook{
			ID:      1,
			Name:    "json",
			Type:    UsageAlertWebhookTypeJSONPost,
			URL:     server.URL,
			Enabled: true,
		},
	}
	svc := NewUsageAlertService(repo, nil)
	svc.httpClient = server.Client()
	sampledAt := time.Now().UTC()
	snapshot := func(used float64, at time.Time) *UsageAlertSnapshot {
		return &UsageAlertSnapshot{
			AccountID:     2,
			RealAccountID: realAccountID,
			UsageType:     UsageAlertTypeOverall,
			Platform:      UsageAlertPlatformOpenAI,
			SampledAt:     at,
			Windows: map[string]UsageAlertWindowSnapshot{
				UsageAlertWindow7d: {UsedPercent: used, RemainingPercent: 100 - used},
			},
		}
	}

	svc.Observe(context.Background(), snapshot(95, sampledAt))
	require.Eventually(t, func() bool {
		actual, ok := svc.workers.Load("1:overall")
		if !ok {
			return false
		}
		worker, ok := actual.(*usageAlertObservationWorker)
		if !ok {
			return false
		}
		worker.mu.Lock()
		defer worker.mu.Unlock()
		return worker.waiting && worker.retryPending != nil
	}, 2*time.Second, 10*time.Millisecond)

	svc.Observe(context.Background(), snapshot(10, sampledAt.Add(time.Minute)))

	require.Eventually(t, func() bool {
		state := repo.currentState()
		return requests.Load() == 3 && state != nil && state.LastStatus == UsageAlertStatusNormal
	}, 2*time.Second, 10*time.Millisecond)
	eventsMu.Lock()
	require.Len(t, events, 3)
	require.Equal(t, UsageAlertEventTriggered, events[0].Event)
	require.Equal(t, events[0].EventID, events[1].EventID)
	require.Equal(t, UsageAlertEventResolved, events[2].Event)
	eventsMu.Unlock()
}

func TestUsageAlertRuleZeroCooldownIsEdgeOnlyWithoutStep(t *testing.T) {
	now := time.Now().UTC()
	rule := validUsageAlertRuleForTest()
	rule.CooldownMinutes = 0
	value := 10.0
	lastTriggeredAt := now.Add(-time.Hour)
	state := &UsageAlertState{
		LastStatus:      UsageAlertStatusTriggered,
		LastTriggeredAt: &lastTriggeredAt,
		LastValue:       &value,
	}
	previous := &UsageAlertSnapshot{Windows: map[string]UsageAlertWindowSnapshot{
		UsageAlertWindow7d: {RemainingPercent: 10},
	}}
	current := &UsageAlertSnapshot{Windows: map[string]UsageAlertWindowSnapshot{
		UsageAlertWindow7d: {RemainingPercent: 9},
	}}

	require.False(t, usageAlertRuleAllowsTrigger(previous, current, rule, state, 9, now))
	require.True(t, usageAlertRuleAllowsTrigger(previous, current, rule, nil, 9, now), "first observation in a generation must trigger")
}

func TestObserveAsyncSerializesSamplesForSameUsageScope(t *testing.T) {
	var requests atomic.Int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	realAccountID := int64(1)
	step := 20.0
	repo := &usageAlertDeliveryRepoStub{
		rule: &UsageAlertRule{
			ID:              9,
			RealAccountID:   &realAccountID,
			UsageType:       UsageAlertTypeOverall,
			Window:          UsageAlertWindow7d,
			Metric:          UsageAlertMetricUsed,
			Operator:        UsageAlertOperatorGTE,
			Threshold:       20,
			StepPercent:     &step,
			CooldownMinutes: 0,
			Enabled:         true,
		},
		webhook: &UsageAlertWebhook{
			Name:       "json",
			Type:       UsageAlertWebhookTypeJSONPost,
			URL:        server.URL,
			Enabled:    true,
			RetryCount: 0,
		},
	}
	svc := NewUsageAlertService(repo, nil)
	svc.httpClient = server.Client()
	sampledAt := time.Now().UTC()
	snapshot := func(used float64, at time.Time) UsageAlertSnapshot {
		return UsageAlertSnapshot{
			AccountID:     2,
			RealAccountID: realAccountID,
			UsageType:     UsageAlertTypeOverall,
			Platform:      UsageAlertPlatformOpenAI,
			SampledAt:     at,
			Windows: map[string]UsageAlertWindowSnapshot{
				UsageAlertWindow7d: {UsedPercent: used, RemainingPercent: 100 - used},
			},
		}
	}

	var evaluations sync.WaitGroup
	evaluations.Add(2)
	go func() {
		defer evaluations.Done()
		svc.observeAsync(snapshot(20, sampledAt))
	}()
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		close(releaseFirst)
		t.Fatal("timed out waiting for first webhook delivery")
	}
	go func() {
		defer evaluations.Done()
		svc.observeAsync(snapshot(40, sampledAt.Add(time.Minute)))
	}()

	require.Never(t, func() bool {
		return requests.Load() > 1
	}, 100*time.Millisecond, 10*time.Millisecond)
	close(releaseFirst)
	evaluations.Wait()

	require.Equal(t, int32(2), requests.Load())
	require.Equal(t, 40.0, *repo.currentState().LastValue)
}

func TestObserveCoalescesPendingSamplesPerUsageScope(t *testing.T) {
	var requests atomic.Int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	realAccountID := int64(1)
	step := 20.0
	repo := &usageAlertDeliveryRepoStub{
		rule: &UsageAlertRule{
			ID:              9,
			RealAccountID:   &realAccountID,
			UsageType:       UsageAlertTypeOverall,
			Window:          UsageAlertWindow7d,
			Metric:          UsageAlertMetricUsed,
			Operator:        UsageAlertOperatorGTE,
			Threshold:       20,
			StepPercent:     &step,
			CooldownMinutes: 0,
			Enabled:         true,
		},
		webhook: &UsageAlertWebhook{
			ID:      1,
			Name:    "json",
			Type:    UsageAlertWebhookTypeJSONPost,
			URL:     server.URL,
			Enabled: true,
		},
	}
	svc := NewUsageAlertService(repo, nil)
	svc.httpClient = server.Client()
	sampledAt := time.Now().UTC()
	snapshot := func(used float64, at time.Time) *UsageAlertSnapshot {
		return &UsageAlertSnapshot{
			AccountID:     2,
			RealAccountID: realAccountID,
			UsageType:     UsageAlertTypeOverall,
			Platform:      UsageAlertPlatformOpenAI,
			SampledAt:     at,
			Windows: map[string]UsageAlertWindowSnapshot{
				UsageAlertWindow7d: {UsedPercent: used, RemainingPercent: 100 - used},
			},
		}
	}

	svc.Observe(context.Background(), snapshot(20, sampledAt))
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		close(releaseFirst)
		t.Fatal("timed out waiting for first webhook delivery")
	}
	for used := 40.0; used <= 100; used += 20 {
		svc.Observe(context.Background(), snapshot(used, sampledAt.Add(time.Duration(used)*time.Second)))
	}

	actual, ok := svc.workers.Load("1:overall")
	require.True(t, ok)
	worker, ok := actual.(*usageAlertObservationWorker)
	require.True(t, ok)
	worker.mu.Lock()
	require.NotNil(t, worker.pending)
	require.Equal(t, 100.0, worker.pending.Windows[UsageAlertWindow7d].UsedPercent)
	worker.mu.Unlock()
	require.Equal(t, int32(1), requests.Load())

	close(releaseFirst)
	require.Eventually(t, func() bool {
		state := repo.currentState()
		return requests.Load() == 2 && state != nil && state.LastValue != nil && *state.LastValue == 100
	}, 2*time.Second, 10*time.Millisecond)
}

func TestRedactUsageAlertSecret(t *testing.T) {
	got := redactUsageAlertSecret(`Post "https://api.telegram.org/bot123456:abcDEF/sendMessage": timeout`, "123456:abcDEF")
	require.NotContains(t, got, "123456:abcDEF")
	require.Contains(t, got, "[redacted]")
}

func TestBuildUsageAlertWebhookEventUsesResolvedType(t *testing.T) {
	rule := validUsageAlertRuleForTest()
	rule.ID = 7
	step := 5.0
	rule.StepPercent = &step
	triggeredAt := time.Date(2026, 6, 28, 10, 30, 0, 0, time.UTC)
	snapshot := &UsageAlertSnapshot{
		AccountID:     11,
		RealAccountID: 22,
		UsageType:     UsageAlertTypeSpark,
		Platform:      UsageAlertPlatformOpenAI,
		Source:        UsageAlertSourceOpenAICodexHeaders,
	}

	trigger := UsageAlertTrigger{
		Rule:        rule,
		Window:      rule.Window,
		Value:       90,
		WindowState: UsageAlertWindowSnapshot{UsedPercent: 10, RemainingPercent: 90},
		TriggeredAt: triggeredAt,
		Resolved:    true,
		StateAnchor: "triggered:1:20:2",
	}
	event := buildUsageAlertWebhookEvent(snapshot, &RealAccount{Name: "OpenAI Main"}, trigger)

	require.Equal(t, UsageAlertEventResolved, event.Event)
	require.Equal(t, "OpenAI Main", event.RealAccountName)
	require.Equal(t, UsageAlertTypeSpark, event.UsageType)
	require.Equal(t, QuotaDimensionSpark, event.QuotaDimension)
	require.True(t, strings.HasPrefix(event.EventID, "ua-"))
	require.Equal(t, 90.0, event.Value)

	retry := trigger
	retry.TriggeredAt = triggeredAt.Add(time.Minute)
	retry.Value = 95
	retry.WindowState.RemainingPercent = 95
	retryRule := *rule
	retryStep := step
	retryRule.StepPercent = &retryStep
	retry.Rule = &retryRule
	retryEvent := buildUsageAlertWebhookEvent(snapshot, &RealAccount{Name: "OpenAI Main"}, retry)
	require.Equal(t, event.EventID, retryEvent.EventID, "an uncommitted transition must keep the same id across retries")
}

func TestBuildUsageAlertWebhookEventDeduplicatesAccountResetAcrossRules(t *testing.T) {
	snapshot := &UsageAlertSnapshot{RealAccountID: 22, UsageType: UsageAlertTypeOverall, Platform: UsageAlertPlatformOpenAI}
	resetAt := time.Date(2026, 8, 20, 11, 33, 17, 0, time.UTC)
	ruleA := validUsageAlertRuleForTest()
	ruleA.ID = 7
	ruleB := validUsageAlertRuleForTest()
	ruleB.ID = 8
	trigger := UsageAlertTrigger{
		Rule: ruleA, Window: UsageAlertWindow7d, WindowState: UsageAlertWindowSnapshot{Generation: 4, ResetAt: &resetAt},
		Resolved: true, AccountReset: true, StateAnchor: "new-generation",
	}

	eventA := buildUsageAlertWebhookEvent(snapshot, nil, trigger)
	trigger.Rule = ruleB
	eventB := buildUsageAlertWebhookEvent(snapshot, nil, trigger)

	require.Equal(t, eventA.EventID, eventB.EventID)
	require.Equal(t, UsageAlertEventReset, eventA.Event)
	require.Zero(t, eventA.RuleID)
	require.Empty(t, eventA.RuleName)
	payload, err := json.Marshal(eventA)
	require.NoError(t, err)
	require.Contains(t, string(payload), `"rule_id":0`)
	require.Contains(t, string(payload), `"threshold":0`)
}

func TestFinalUsageAlertStateTriggersKeepsLastTransitionPerRule(t *testing.T) {
	ruleA := validUsageAlertRuleForTest()
	ruleA.ID = 7
	ruleB := validUsageAlertRuleForTest()
	ruleB.ID = 8
	triggers := []UsageAlertTrigger{
		{Rule: ruleA, Resolved: true, AccountReset: true},
		{Rule: ruleA, Resolved: false},
		{Rule: ruleB, Resolved: true, AccountReset: true},
	}

	final := finalUsageAlertStateTriggers(triggers)

	require.Len(t, final, 2)
	require.Equal(t, int64(7), final[0].Rule.ID)
	require.False(t, final[0].Resolved)
	require.Equal(t, int64(8), final[1].Rule.ID)
	require.True(t, final[1].Resolved)
}

func TestFormatUsageAlertTelegramMessageUsesLanguageAndTimezone(t *testing.T) {
	resetAt := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	event := UsageAlertWebhookEvent{
		Event:            "account.usage_alert",
		TriggeredAt:      time.Date(2026, 6, 28, 10, 30, 0, 0, time.UTC),
		RealAccountName:  "OpenAI Main",
		UsageType:        UsageAlertTypeSpark,
		Platform:         UsageAlertPlatformOpenAI,
		RuleName:         "weekly remaining low",
		Window:           UsageAlertWindow7d,
		Metric:           UsageAlertMetricRemaining,
		Operator:         UsageAlertOperatorLTE,
		Threshold:        20,
		UsedPercent:      81.5,
		RemainingPercent: 18.5,
		ResetAt:          &resetAt,
	}

	message := formatUsageAlertTelegramMessage(event, UsageAlertTelegramConfig{
		Language: "zh",
		Timezone: "Asia/Shanghai",
	})

	require.Contains(t, message, "[Sub2API] 用量告警")
	require.Contains(t, message, "账户：OpenAI Main")
	require.Contains(t, message, "用量类型：Spark")
	require.Contains(t, message, "阈值：剩余 <= 20.0%")
	require.Contains(t, message, "触发时间：2026-06-28 18:30:00")
	require.Contains(t, message, "重置时间：2026-06-28 20:00:00")
	require.NotContains(t, message, "UTC")
}

func TestFormatUsageAlertTelegramMessageUsesResetTitle(t *testing.T) {
	event := UsageAlertWebhookEvent{
		Event:            UsageAlertEventResolved,
		TriggeredAt:      time.Date(2026, 6, 28, 10, 30, 0, 0, time.UTC),
		RealAccountName:  "OpenAI Main",
		Platform:         UsageAlertPlatformOpenAI,
		RuleName:         "weekly remaining low",
		Window:           UsageAlertWindow7d,
		Metric:           UsageAlertMetricRemaining,
		Operator:         UsageAlertOperatorLTE,
		Threshold:        20,
		UsedPercent:      10,
		RemainingPercent: 90,
	}

	zh := formatUsageAlertTelegramMessage(event, UsageAlertTelegramConfig{
		Language: "zh",
		Timezone: "Asia/Shanghai",
	})
	require.Contains(t, zh, "[Sub2API] 用量告警已重置")
	require.Contains(t, zh, "重置通知时间：2026-06-28 18:30:00")

	en := formatUsageAlertTelegramMessage(event, UsageAlertTelegramConfig{
		Language: "en",
		Timezone: "UTC",
	})
	require.Contains(t, en, "[Sub2API] Usage alert reset")
	require.Contains(t, en, "Reset notified: 2026-06-28 10:30:00")
}

func TestFormatUsageAlertTelegramMessageUsesAccountResetLayout(t *testing.T) {
	event := UsageAlertWebhookEvent{
		Event: UsageAlertEventResolved, TriggeredAt: time.Date(2026, 8, 13, 3, 33, 17, 0, time.UTC),
		RealAccountName: "OpenAI Main", Platform: UsageAlertPlatformOpenAI, UsageType: UsageAlertTypeOverall,
		Window: UsageAlertWindow7d, UsedPercent: 17, RemainingPercent: 83, AccountReset: true,
	}

	message := formatUsageAlertTelegramMessage(event, UsageAlertTelegramConfig{Language: "zh", Timezone: "Asia/Shanghai"})

	require.Contains(t, message, "[Sub2API] 账号用量已重置")
	require.NotContains(t, message, "规则：")
	require.NotContains(t, message, "阈值：")
}

func TestUsageAlertTelegramConfigRejectsInvalidTimezone(t *testing.T) {
	_, err := usageAlertTelegramConfig(map[string]any{
		"bot_token": "123456:abcDEF",
		"chat_id":   "-1001234567890",
		"timezone":  "Mars/Olympus",
	})
	require.ErrorContains(t, err, "telegram timezone is invalid")
}

type usageAlertAccountRepoStub struct {
	AccountRepository
	accounts map[int64]*Account
}

func (s *usageAlertAccountRepoStub) GetByID(_ context.Context, id int64) (*Account, error) {
	return s.accounts[id], nil
}

type usageAlertRepoStub struct {
	UsageAlertRepository
	ensuredAccountID  int64
	attachedRealID    int64
	attachedAccountID int64
}

func (s *usageAlertRepoStub) EnsureRealAccountForAccount(_ context.Context, account *Account) (*RealAccount, error) {
	s.ensuredAccountID = account.ID
	return &RealAccount{ID: 99, Name: account.Name, Platform: account.Platform}, nil
}

func (s *usageAlertRepoStub) AttachAccount(_ context.Context, realAccountID, accountID int64) error {
	s.attachedRealID = realAccountID
	s.attachedAccountID = accountID
	return nil
}

func TestResolveUsageAlertScopeSharesRealAccountButSeparatesSparkQuota(t *testing.T) {
	parentID := int64(10)
	accountRepo := &usageAlertAccountRepoStub{accounts: map[int64]*Account{
		parentID: {
			ID:       parentID,
			Name:     "OpenAI Main",
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
		},
		20: {
			ID:              20,
			Name:            "OpenAI Main (Spark)",
			Platform:        PlatformOpenAI,
			Type:            AccountTypeOAuth,
			ParentAccountID: &parentID,
			QuotaDimension:  QuotaDimensionSpark,
		},
	}}
	alertRepo := &usageAlertRepoStub{}
	svc := NewUsageAlertService(alertRepo, accountRepo)

	realAccountID, usageType := svc.resolveUsageAlertScope(context.Background(), 20)

	require.Equal(t, int64(99), realAccountID)
	require.Equal(t, UsageAlertTypeSpark, usageType)
	require.Equal(t, parentID, alertRepo.ensuredAccountID)
	require.Equal(t, int64(99), alertRepo.attachedRealID)
	require.Equal(t, int64(20), alertRepo.attachedAccountID)
}

type rejectedUsageAlertSnapshotRepoStub struct {
	UsageAlertRepository
	previous      *UsageAlertSnapshot
	realAccount   *RealAccount
	upsertCalls   int
	listRuleCalls int
}

type usageAlertBoundaryRefreshRecorder struct {
	accountIDs []int64
	force      bool
	calls      int
}

func (r *usageAlertBoundaryRefreshRecorder) RefreshOpenAICodexUsageSnapshot(accountID int64, force bool) {
	r.accountIDs = append(r.accountIDs, accountID)
	r.force = force
	r.calls++
}

func (s *rejectedUsageAlertSnapshotRepoStub) GetRealAccount(_ context.Context, _ int64) (*RealAccount, error) {
	return s.realAccount, nil
}

func (s *rejectedUsageAlertSnapshotRepoStub) GetSnapshot(_ context.Context, _ int64, _ string) (*UsageAlertSnapshot, error) {
	return s.previous, nil
}

func (s *rejectedUsageAlertSnapshotRepoStub) UpsertSnapshot(_ context.Context, _ *UsageAlertSnapshot) (bool, error) {
	s.upsertCalls++
	return false, nil
}

func (s *rejectedUsageAlertSnapshotRepoStub) ListEnabledRules(_ context.Context, _ int64, _ string) ([]*UsageAlertRule, error) {
	s.listRuleCalls++
	return nil, nil
}

func TestObserveAsyncDoesNotEvaluateRejectedStaleSnapshot(t *testing.T) {
	now := time.Now().UTC()
	repo := &rejectedUsageAlertSnapshotRepoStub{
		previous: &UsageAlertSnapshot{SampledAt: now},
	}
	svc := NewUsageAlertService(repo, nil)

	retry := svc.observeAsync(UsageAlertSnapshot{
		AccountID:     2,
		RealAccountID: 10,
		UsageType:     UsageAlertTypeOverall,
		Platform:      UsageAlertPlatformAnthropic,
		SampledAt:     now.Add(-time.Minute),
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 95, RemainingPercent: 5},
		},
	})

	require.False(t, retry)
	require.Equal(t, 2, repo.upsertCalls)
	require.Zero(t, repo.listRuleCalls)
}

func TestObserveAsyncRequestsForcedCodexRefreshAtWeeklyBoundary(t *testing.T) {
	boundary := time.Date(2026, 8, 7, 11, 5, 0, 0, time.UTC)
	weeklyReset := boundary.Add(7 * 24 * time.Hour)
	repo := &rejectedUsageAlertSnapshotRepoStub{
		previous: &UsageAlertSnapshot{
			AccountID:     82,
			RealAccountID: 10,
			Platform:      UsageAlertPlatformOpenAI,
			UsageType:     UsageAlertTypeOverall,
			SampledAt:     boundary.Add(-time.Minute),
			Windows: map[string]UsageAlertWindowSnapshot{
				UsageAlertWindow7d: {
					ResetAt:    &weeklyReset,
					BoundaryAt: &boundary,
					Generation: 3,
				},
			},
		},
	}
	refresher := &usageAlertBoundaryRefreshRecorder{}
	svc := NewUsageAlertService(repo, nil)
	svc.SetOpenAICodexBoundaryRefresher(refresher)

	retry := svc.observeAsync(UsageAlertSnapshot{
		AccountID:     82,
		RealAccountID: 10,
		Platform:      UsageAlertPlatformOpenAI,
		UsageType:     UsageAlertTypeOverall,
		Source:        UsageAlertSourceOpenAICodexHeaders,
		SampledAt:     boundary.Add(time.Minute),
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 4, RemainingPercent: 96, ResetAt: &weeklyReset},
		},
	})

	require.False(t, retry)
	require.Equal(t, 1, refresher.calls)
	require.Equal(t, []int64{82}, refresher.accountIDs)
	require.True(t, refresher.force)
	require.Zero(t, repo.upsertCalls)
	require.Zero(t, repo.listRuleCalls)
}

func TestObserveAsyncStillRequestsCodexRefreshAfterRepeatedCASRejection(t *testing.T) {
	boundary := time.Date(2026, 8, 7, 11, 5, 0, 0, time.UTC)
	sampledAt := boundary.Add(time.Minute)
	weeklyReset := sampledAt.Add(7 * 24 * time.Hour)
	fiveHourReset := sampledAt.Add(5 * time.Hour)
	repo := &rejectedUsageAlertSnapshotRepoStub{
		previous: &UsageAlertSnapshot{
			AccountID:     82,
			RealAccountID: 10,
			Platform:      UsageAlertPlatformOpenAI,
			UsageType:     UsageAlertTypeOverall,
			SampledAt:     boundary.Add(-time.Minute),
			Windows: map[string]UsageAlertWindowSnapshot{
				UsageAlertWindow5h: {Generation: 2},
				UsageAlertWindow7d: {
					ResetAt:    &weeklyReset,
					BoundaryAt: &boundary,
					Generation: 8,
				},
			},
		},
	}
	refresher := &usageAlertBoundaryRefreshRecorder{}
	svc := NewUsageAlertService(repo, nil)
	svc.SetOpenAICodexBoundaryRefresher(refresher)

	retry := svc.observeAsync(UsageAlertSnapshot{
		AccountID:     82,
		RealAccountID: 10,
		Platform:      UsageAlertPlatformOpenAI,
		UsageType:     UsageAlertTypeOverall,
		Source:        UsageAlertSourceOpenAICodexHeaders,
		SampledAt:     sampledAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow5h: {UsedPercent: 30, RemainingPercent: 70, ResetAt: &fiveHourReset},
			UsageAlertWindow7d: {UsedPercent: 4, RemainingPercent: 96, ResetAt: &weeklyReset},
		},
	})

	require.False(t, retry)
	require.Equal(t, 2, repo.upsertCalls)
	require.Equal(t, 1, refresher.calls)
	require.Zero(t, repo.listRuleCalls)
}

func TestCodexBoundaryRefreshUsesLinkedAccountsAndThrottlesRetries(t *testing.T) {
	repo := &rejectedUsageAlertSnapshotRepoStub{realAccount: &RealAccount{Accounts: []*Account{
		{ID: 82, Platform: PlatformOpenAI},
		{ID: 83, Platform: PlatformOpenAI},
		{ID: 84, Platform: PlatformAnthropic},
	}}}
	refresher := &usageAlertBoundaryRefreshRecorder{}
	svc := NewUsageAlertService(repo, nil)
	svc.SetOpenAICodexBoundaryRefresher(refresher)
	snapshot := UsageAlertSnapshot{AccountID: 82, RealAccountID: 10}

	svc.requestCodex7dBoundaryRefresh(context.Background(), snapshot, true)
	svc.requestCodex7dBoundaryRefresh(context.Background(), snapshot, true)

	require.Equal(t, []int64{82, 83}, refresher.accountIDs)
	require.Equal(t, 2, refresher.calls)
	require.True(t, refresher.force)
}

func TestEnqueueObservationPreservesCodexGenerationEvidence(t *testing.T) {
	svc := NewUsageAlertService(nil, nil)
	worker := &usageAlertObservationWorker{running: true, wake: make(chan struct{}, 1)}
	svc.workers.Store("10:overall", worker)
	base := UsageAlertSnapshot{
		AccountID:     82,
		RealAccountID: 10,
		Platform:      UsageAlertPlatformOpenAI,
		UsageType:     UsageAlertTypeOverall,
		Windows:       map[string]UsageAlertWindowSnapshot{UsageAlertWindow7d: {}},
	}
	manual := base
	manual.Source = UsageAlertSourceOpenAIQuotaReset
	authority := base
	authority.Source = UsageAlertSourceOpenAICodexUsageAPI
	headers := base
	headers.Source = UsageAlertSourceOpenAICodexHeaders

	svc.enqueueObservation(manual)
	svc.enqueueObservation(authority)
	svc.enqueueObservation(headers)

	worker.mu.Lock()
	defer worker.mu.Unlock()
	require.Equal(t, UsageAlertSourceOpenAIQuotaReset, worker.manualPending.Source)
	require.Equal(t, UsageAlertSourceOpenAICodexUsageAPI, worker.authorityPending.Source)
	require.Equal(t, UsageAlertSourceOpenAICodexHeaders, worker.pending.Source)
}

func TestPrepareUsageAlertSnapshotRejectsLateSampleFromOlderResetWindow(t *testing.T) {
	oldReset := time.Date(2026, 7, 14, 0, 0, 0, 0, time.UTC)
	newReset := oldReset.Add(7 * 24 * time.Hour)
	previous := &UsageAlertSnapshot{
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 5, RemainingPercent: 95, ResetAt: &newReset},
		},
	}
	current := UsageAlertSnapshot{
		SampledAt: oldReset.Add(time.Hour),
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 95, RemainingPercent: 5, ResetAt: &oldReset},
		},
	}

	_, _, accepted, _ := prepareUsageAlertSnapshot(previous, current)

	require.False(t, accepted)
}

func TestObserveAsyncAcceptsResetPrecisionDifferencesAcrossUsageSources(t *testing.T) {
	for _, tc := range []struct {
		platform, usageType, window, apiSource, headerSource string
		delta                                                time.Duration
	}{
		{UsageAlertPlatformAnthropic, UsageAlertTypeOverall, UsageAlertWindow5h, UsageAlertSourceClaudeUsageAPI, UsageAlertSourceClaudeHeaders, 438065 * time.Microsecond},
		{UsageAlertPlatformAnthropic, UsageAlertTypeOverall, UsageAlertWindow7d, UsageAlertSourceClaudeUsageAPI, UsageAlertSourceClaudeHeaders, 438065 * time.Microsecond},
		{UsageAlertPlatformAnthropic, UsageAlertTypeFable, UsageAlertWindow7d, UsageAlertSourceClaudeUsageAPI, UsageAlertSourceClaudeHeaders, 438065 * time.Microsecond},
		{UsageAlertPlatformOpenAI, UsageAlertTypeOverall, UsageAlertWindow5h, UsageAlertSourceOpenAICodexProbe, UsageAlertSourceOpenAICodexHeaders, time.Second},
		{UsageAlertPlatformOpenAI, UsageAlertTypeSpark, UsageAlertWindow5h, UsageAlertSourceOpenAICodexUsageAPI, UsageAlertSourceOpenAICodexUsageAPI, time.Second},
		{UsageAlertPlatformOpenAI, UsageAlertTypeSpark, UsageAlertWindow7d, UsageAlertSourceOpenAICodexUsageAPI, UsageAlertSourceOpenAICodexUsageAPI, time.Second},
	} {
		for _, apiFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%s/%s/api_first=%t", tc.platform, tc.usageType, tc.window, apiFirst), func(t *testing.T) {
				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					requests.Add(1)
					w.WriteHeader(http.StatusNoContent)
				}))
				defer server.Close()
				realAccountID := int64(2)
				step := 10.0
				repo := &usageAlertDeliveryRepoStub{
					rule: &UsageAlertRule{
						ID: 6, RealAccountID: &realAccountID, Platform: tc.platform,
						UsageType: tc.usageType, Window: tc.window, Metric: UsageAlertMetricUsed,
						Operator: UsageAlertOperatorGTE, Threshold: 50, StepPercent: &step, Enabled: true,
					},
					webhook: &UsageAlertWebhook{ID: 2, Name: "test", URL: server.URL, Enabled: true},
				}
				svc := NewUsageAlertService(repo, nil)
				svc.httpClient = server.Client()
				now := time.Now().UTC()
				headerReset := now.Add(72 * time.Hour).Truncate(time.Second)
				apiReset := headerReset.Add(tc.delta)
				firstReset, secondReset := apiReset, headerReset
				firstSource, secondSource := tc.apiSource, tc.headerSource
				if !apiFirst {
					firstReset, secondReset = headerReset, apiReset
					firstSource, secondSource = secondSource, firstSource
				}
				sample := func(used float64, reset time.Time, source string, at time.Time) UsageAlertSnapshot {
					return UsageAlertSnapshot{
						AccountID: 2, RealAccountID: realAccountID, Platform: tc.platform,
						UsageType: tc.usageType, Source: source, SampledAt: at,
						Windows: map[string]UsageAlertWindowSnapshot{
							tc.window: {UsedPercent: used, RemainingPercent: 100 - used, ResetAt: &reset},
						},
					}
				}
				require.False(t, svc.observeAsync(sample(39, firstReset, firstSource, now)))
				require.False(t, svc.observeAsync(sample(60, secondReset, secondSource, now.Add(time.Minute))))
				require.Equal(t, int32(1), requests.Load(), "reset precision must not suppress fresh usage")
				require.Equal(t, int64(1), repo.currentState().LastGeneration)
				require.Equal(t, firstReset, *repo.currentState().LastResetAt, "preserve the stored reset anchor for state writes")
				require.Equal(t, 60.0, repo.snapshot.Windows[tc.window].UsedPercent)

				require.False(t, svc.observeAsync(sample(65, firstReset, firstSource, now.Add(2*time.Minute))))
				require.Equal(t, int32(1), requests.Load(), "precision changes must not re-arm the same step")
				require.Equal(t, int64(1), repo.snapshot.Windows[tc.window].Generation)
			})
		}
	}
}

func TestPrepareUsageAlertSnapshotKeepsFreshWindowAndPreservesNewerLinkedWindow(t *testing.T) {
	oldWeeklyReset := time.Date(2026, 7, 14, 0, 0, 0, 0, time.UTC)
	newWeeklyReset := oldWeeklyReset.Add(7 * 24 * time.Hour)
	fiveHourReset := oldWeeklyReset.Add(5 * time.Hour)
	previousWeekly := UsageAlertWindowSnapshot{UsedPercent: 5, RemainingPercent: 95, ResetAt: &newWeeklyReset}
	previous := &UsageAlertSnapshot{
		Windows: map[string]UsageAlertWindowSnapshot{UsageAlertWindow7d: previousWeekly},
	}
	currentFiveHour := UsageAlertWindowSnapshot{UsedPercent: 25, RemainingPercent: 75, ResetAt: &fiveHourReset}
	current := UsageAlertSnapshot{
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow5h: currentFiveHour,
			UsageAlertWindow7d: {UsedPercent: 95, RemainingPercent: 5, ResetAt: &oldWeeklyReset},
		},
	}

	evaluation, persisted, accepted, _ := prepareUsageAlertSnapshot(previous, current)

	require.True(t, accepted)
	require.Equal(t, 1, len(evaluation.Windows))
	require.Equal(t, 25.0, evaluation.Windows[UsageAlertWindow5h].UsedPercent)
	require.Equal(t, int64(1), evaluation.Windows[UsageAlertWindow5h].Generation)
	require.Equal(t, evaluation.Windows[UsageAlertWindow5h], persisted.Windows[UsageAlertWindow5h])
	require.Equal(t, previousWeekly.ResetAt, persisted.Windows[UsageAlertWindow7d].ResetAt)
	require.Equal(t, int64(1), persisted.Windows[UsageAlertWindow7d].Generation)
}

func TestPrepareUsageAlertSnapshotRejectsUnknownGenerationAfterKnownReset(t *testing.T) {
	resetAt := time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC)
	previous := &UsageAlertSnapshot{
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 5, RemainingPercent: 95, ResetAt: &resetAt},
		},
	}
	current := UsageAlertSnapshot{
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 95, RemainingPercent: 5},
		},
	}

	_, _, accepted, _ := prepareUsageAlertSnapshot(previous, current)

	require.False(t, accepted)
}

func TestPrepareCodex7dAcceptsResetAtDriftWithoutAdvancingGeneration(t *testing.T) {
	sampledAt := time.Date(2026, 8, 7, 11, 0, 0, 0, time.UTC)
	boundary := sampledAt.Add(24*time.Hour + 42*time.Minute)
	driftedReset := boundary.Add(-4 * time.Minute)
	previous := &UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		SampledAt: sampledAt.Add(-time.Minute),
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {
				UsedPercent: 19,
				ResetAt:     &boundary,
				BoundaryAt:  &boundary,
				Generation:  4,
			},
		},
	}
	current := UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		Source:    UsageAlertSourceOpenAICodexHeaders,
		SampledAt: sampledAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 62, RemainingPercent: 38, ResetAt: &driftedReset},
		},
	}

	evaluation, persisted, accepted, refresh := prepareUsageAlertSnapshot(previous, current)

	require.True(t, accepted)
	require.False(t, refresh)
	require.Equal(t, 62.0, evaluation.Windows[UsageAlertWindow7d].UsedPercent)
	require.Equal(t, int64(4), persisted.Windows[UsageAlertWindow7d].Generation)
	require.Equal(t, &boundary, persisted.Windows[UsageAlertWindow7d].BoundaryAt)
	require.Equal(t, &driftedReset, persisted.Windows[UsageAlertWindow7d].ResetAt)
}

func TestPrepareCodex7dManualResetAdvancesGenerationAndReanchorsBoundary(t *testing.T) {
	sampledAt := time.Date(2026, 8, 7, 11, 0, 0, 0, time.UTC)
	officialBoundary := sampledAt.Add(5 * time.Minute)
	manualResetAt := sampledAt.Add(7 * 24 * time.Hour)
	previous := &UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		SampledAt: sampledAt.Add(-time.Minute),
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {ResetAt: &officialBoundary, BoundaryAt: &officialBoundary, Generation: 7},
		},
	}
	current := UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		Source:    UsageAlertSourceOpenAIQuotaReset,
		SampledAt: sampledAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 0, RemainingPercent: 100, ResetAt: &manualResetAt},
		},
	}

	_, persisted, accepted, refresh := prepareUsageAlertSnapshot(previous, current)
	weekly := persisted.Windows[UsageAlertWindow7d]

	require.True(t, accepted)
	// The boundary moved a full cycle out, so an authoritative sample has to be
	// pulled now; nothing else would reach the Usage API before it expires.
	require.True(t, refresh)
	require.Equal(t, int64(8), weekly.Generation)
	require.Equal(t, &manualResetAt, weekly.BoundaryAt)
	require.Equal(t, &manualResetAt, weekly.ResetAt)
	require.True(t, weekly.AwaitingOfficialReset)

	// Reconciliation retries are idempotent while the same official boundary is pending.
	retryPrevious := persisted
	_, retried, retryAccepted, _ := prepareUsageAlertSnapshot(&retryPrevious, current)
	require.True(t, retryAccepted)
	require.Equal(t, int64(8), retried.Windows[UsageAlertWindow7d].Generation)
}

func TestPrepareCodex7dRejectsOlderManualResetEvidence(t *testing.T) {
	sampledAt := time.Date(2026, 8, 7, 11, 0, 0, 0, time.UTC)
	boundary := sampledAt.Add(time.Hour)
	previousSampledAt := sampledAt.Add(time.Minute)
	previous := UsageAlertWindowSnapshot{
		ResetAt:    &boundary,
		BoundaryAt: &boundary,
		Generation: 7,
		SampledAt:  &previousSampledAt,
	}
	current := UsageAlertWindowSnapshot{
		ResetAt:   usageAlertTimePtr(sampledAt.Add(7 * 24 * time.Hour)),
		SampledAt: usageAlertTimePtr(sampledAt),
	}

	_, accepted, refresh := prepareCodex7dWindow(previous, current, UsageAlertSourceOpenAIQuotaReset, sampledAt)

	require.False(t, accepted)
	require.False(t, refresh)
}

func TestPrepareCodex7dOfficialResetWithinOneHourIsIgnored(t *testing.T) {
	manualAt := time.Date(2026, 8, 7, 11, 0, 0, 0, time.UTC)
	officialBoundary := manualAt.Add(5 * time.Minute)
	manualResetAt := manualAt.Add(7 * 24 * time.Hour)
	authoritativeAt := officialBoundary.Add(time.Minute)
	officialResetAt := authoritativeAt.Add(7 * 24 * time.Hour)
	previous := &UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		SampledAt: manualAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {
				ResetAt:               &manualResetAt,
				BoundaryAt:            &officialBoundary,
				Generation:            8,
				AwaitingOfficialReset: true,
			},
		},
	}
	current := UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		Source:    UsageAlertSourceOpenAICodexUsageAPI,
		SampledAt: authoritativeAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 0, RemainingPercent: 100, ResetAt: &officialResetAt},
		},
	}

	_, persisted, accepted, refresh := prepareUsageAlertSnapshot(previous, current)
	weekly := persisted.Windows[UsageAlertWindow7d]

	require.True(t, accepted)
	require.False(t, refresh)
	require.Equal(t, int64(8), weekly.Generation)
	require.Equal(t, &officialResetAt, weekly.BoundaryAt)
	require.False(t, weekly.AwaitingOfficialReset)
}

func TestPrepareCodex7dOfficialResetAfterOneHourReanchorsWithoutDuplicateGeneration(t *testing.T) {
	manualAt := time.Date(2026, 8, 13, 0, 11, 12, 0, time.FixedZone("UTC+8", 8*60*60))
	frozenBoundary := time.Date(2026, 8, 15, 11, 48, 46, 0, manualAt.Location())
	manualResetAt := time.Date(2026, 8, 20, 0, 11, 12, 0, manualAt.Location())
	officialAt := time.Date(2026, 8, 13, 11, 33, 17, 0, manualAt.Location())
	officialResetAt := time.Date(2026, 8, 20, 11, 33, 17, 0, manualAt.Location())
	previous := &UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		SampledAt: manualAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {
				ResetAt:               &manualResetAt,
				SampledAt:             &manualAt,
				BoundaryAt:            &frozenBoundary,
				Generation:            3,
				AwaitingOfficialReset: true,
			},
		},
	}
	current := UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		Source:    UsageAlertSourceOpenAICodexUsageAPI,
		SampledAt: officialAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 17, RemainingPercent: 83, ResetAt: &officialResetAt},
		},
	}

	evaluation, persisted, accepted, refresh := prepareUsageAlertSnapshot(previous, current)
	weekly := persisted.Windows[UsageAlertWindow7d]

	require.True(t, accepted)
	require.False(t, refresh)
	require.Equal(t, 17.0, evaluation.Windows[UsageAlertWindow7d].UsedPercent)
	require.Equal(t, int64(3), weekly.Generation)
	require.Equal(t, &officialResetAt, weekly.BoundaryAt)
	require.False(t, weekly.AwaitingOfficialReset)
}

func TestPrepareCodex7dOfficialResetOneHourBoundary(t *testing.T) {
	manualAt := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	manualResetAt := manualAt.Add(7 * 24 * time.Hour)
	for _, tc := range []struct {
		name  string
		delta time.Duration
	}{
		{name: "59 minutes", delta: 59 * time.Minute},
		{name: "exactly one hour", delta: time.Hour},
		{name: "after one hour", delta: time.Hour + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := UsageAlertWindowSnapshot{
				ResetAt:               &manualResetAt,
				SampledAt:             &manualAt,
				BoundaryAt:            usageAlertTimePtr(manualAt.Add(2 * 24 * time.Hour)),
				OfficialResetAnchorAt: &manualResetAt,
				Generation:            3,
				AwaitingOfficialReset: true,
			}
			currentResetAt := manualResetAt.Add(tc.delta)
			current := UsageAlertWindowSnapshot{ResetAt: &currentResetAt, SampledAt: usageAlertTimePtr(manualAt.Add(tc.delta))}

			got, accepted, refresh := prepareCodex7dWindow(previous, current, UsageAlertSourceOpenAICodexUsageAPI, manualAt.Add(tc.delta))

			require.True(t, accepted)
			require.False(t, refresh)
			require.Equal(t, int64(3), got.Generation)
			require.False(t, got.AwaitingOfficialReset)
			require.Equal(t, &currentResetAt, got.BoundaryAt)
		})
	}
}

func TestPrepareCodex7dOfficialResetReconciliationDoesNotDuplicateGeneration(t *testing.T) {
	manualAt := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	manualResetAt := manualAt.Add(7 * 24 * time.Hour)
	previous := UsageAlertWindowSnapshot{
		ResetAt:               &manualResetAt,
		SampledAt:             &manualAt,
		BoundaryAt:            usageAlertTimePtr(manualAt.Add(2 * 24 * time.Hour)),
		OfficialResetAnchorAt: &manualResetAt,
		Generation:            3,
		AwaitingOfficialReset: true,
	}
	firstResetAt := manualResetAt.Add(40 * time.Minute)
	firstSampleAt := manualAt.Add(40 * time.Minute)
	first, accepted, refresh := prepareCodex7dWindow(
		previous,
		UsageAlertWindowSnapshot{ResetAt: &firstResetAt, SampledAt: &firstSampleAt},
		UsageAlertSourceOpenAICodexUsageAPI,
		firstSampleAt,
	)
	require.True(t, accepted)
	require.False(t, refresh)
	require.Equal(t, int64(3), first.Generation)
	require.False(t, first.AwaitingOfficialReset)
	require.Nil(t, first.OfficialResetAnchorAt)
	require.Equal(t, &firstResetAt, first.BoundaryAt)

	secondResetAt := manualResetAt.Add(80 * time.Minute)
	secondSampleAt := manualAt.Add(80 * time.Minute)
	second, accepted, refresh := prepareCodex7dWindow(
		first,
		UsageAlertWindowSnapshot{ResetAt: &secondResetAt, SampledAt: &secondSampleAt},
		UsageAlertSourceOpenAICodexUsageAPI,
		secondSampleAt,
	)
	require.True(t, accepted)
	require.False(t, refresh)
	require.Equal(t, int64(3), second.Generation)
	require.False(t, second.AwaitingOfficialReset)
	require.Nil(t, second.OfficialResetAnchorAt)
	require.Equal(t, &secondResetAt, second.BoundaryAt)
}

func TestPrepareCodex7dRejectsOlderAuthorityWhileAwaitingOfficialReset(t *testing.T) {
	manualAt := time.Date(2026, 8, 13, 0, 11, 12, 0, time.UTC)
	manualResetAt := manualAt.Add(7 * 24 * time.Hour)
	previous := UsageAlertWindowSnapshot{
		ResetAt:               &manualResetAt,
		SampledAt:             &manualAt,
		BoundaryAt:            usageAlertTimePtr(manualAt.Add(2 * 24 * time.Hour)),
		OfficialResetAnchorAt: &manualResetAt,
		Generation:            3,
		AwaitingOfficialReset: true,
	}
	olderSampleAt := manualAt.Add(-time.Minute)
	officialResetAt := manualResetAt.Add(11 * time.Hour)

	_, accepted, refresh := prepareCodex7dWindow(
		previous,
		UsageAlertWindowSnapshot{ResetAt: &officialResetAt, SampledAt: &olderSampleAt},
		UsageAlertSourceOpenAICodexUsageAPI,
		olderSampleAt,
	)

	require.False(t, accepted)
	require.False(t, refresh)
}

func TestPrepareCodex7dAuthorityRecoversAwaitingSnapshotWithoutResetAnchor(t *testing.T) {
	manualAt := time.Date(2026, 8, 13, 0, 11, 12, 0, time.UTC)
	previous := UsageAlertWindowSnapshot{
		SampledAt:             &manualAt,
		Generation:            3,
		AwaitingOfficialReset: true,
	}
	authoritativeAt := manualAt.Add(2 * time.Hour)
	officialResetAt := authoritativeAt.Add(7 * 24 * time.Hour)

	got, accepted, refresh := prepareCodex7dWindow(
		previous,
		UsageAlertWindowSnapshot{ResetAt: &officialResetAt, SampledAt: &authoritativeAt},
		UsageAlertSourceOpenAICodexUsageAPI,
		authoritativeAt,
	)

	require.True(t, accepted)
	require.False(t, refresh)
	require.Equal(t, int64(3), got.Generation)
	require.Equal(t, &officialResetAt, got.BoundaryAt)
	require.False(t, got.AwaitingOfficialReset)
}

func TestPrepareCodex7dRegularBoundaryReanchorsWithoutTimeBasedGeneration(t *testing.T) {
	boundary := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	previous := UsageAlertWindowSnapshot{
		ResetAt:    &boundary,
		SampledAt:  usageAlertTimePtr(boundary.Add(-time.Minute)),
		BoundaryAt: &boundary,
		Generation: 3,
	}
	for _, tc := range []struct {
		name  string
		delta time.Duration
	}{
		{name: "59 minutes", delta: 59 * time.Minute},
		{name: "exactly one hour", delta: time.Hour},
		{name: "after one hour", delta: time.Hour + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAt := boundary.Add(tc.delta)
			sampledAt := boundary.Add(time.Minute)

			got, accepted, refresh := prepareCodex7dWindow(
				previous,
				UsageAlertWindowSnapshot{ResetAt: &resetAt, SampledAt: &sampledAt},
				UsageAlertSourceOpenAICodexUsageAPI,
				sampledAt,
			)

			require.True(t, accepted)
			require.False(t, refresh)
			require.Equal(t, int64(3), got.Generation)
			require.Equal(t, &resetAt, got.BoundaryAt)
		})
	}
}

func TestPrepareCodex7dRegularBoundaryAcceptsProductionResetHorizon(t *testing.T) {
	location := time.FixedZone("UTC+8", 8*60*60)
	previousSampledAt := time.Date(2026, 9, 4, 0, 10, 3, 0, location)
	boundary := time.Date(2026, 9, 4, 0, 24, 45, 0, location)
	previousResetAt := time.Date(2026, 9, 7, 10, 28, 9, 0, location)
	authoritativeAt := time.Date(2026, 9, 4, 14, 36, 12, 0, location)
	authoritativeResetAt := time.Date(2026, 9, 7, 10, 26, 36, 0, location)
	previous := &UsageAlertSnapshot{
		RealAccountID: 3,
		Platform:      UsageAlertPlatformOpenAI,
		UsageType:     UsageAlertTypeOverall,
		SampledAt:     previousSampledAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {
				UsedPercent: 78,
				ResetAt:     &previousResetAt,
				SampledAt:   &previousSampledAt,
				BoundaryAt:  &boundary,
				Generation:  6,
			},
		},
	}
	current := UsageAlertSnapshot{
		RealAccountID: 3,
		Platform:      UsageAlertPlatformOpenAI,
		UsageType:     UsageAlertTypeOverall,
		Source:        UsageAlertSourceOpenAICodexUsageAPI,
		SampledAt:     authoritativeAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {
				UsedPercent:      88,
				RemainingPercent: 12,
				ResetAt:          &authoritativeResetAt,
			},
		},
	}

	evaluation, persisted, accepted, refresh := prepareUsageAlertSnapshot(previous, current)
	weekly := persisted.Windows[UsageAlertWindow7d]

	require.True(t, accepted)
	require.False(t, refresh)
	require.Equal(t, 88.0, evaluation.Windows[UsageAlertWindow7d].UsedPercent)
	require.Equal(t, int64(6), weekly.Generation)
	require.Equal(t, &authoritativeResetAt, weekly.BoundaryAt)
	require.False(t, weekly.AwaitingOfficialReset)

	lastValue := 78.0
	stateRepo := &usageAlertGenerationStateRepoStub{state: &UsageAlertState{
		LastStatus:     UsageAlertStatusNormal,
		LastValue:      &lastValue,
		LastResetAt:    &previousResetAt,
		LastGeneration: 6,
	}}
	svc := NewUsageAlertService(stateRepo, nil)
	realAccountID := int64(3)
	step := 5.0
	rule := &UsageAlertRule{
		ID:            8,
		Platform:      UsageAlertPlatformOpenAI,
		RealAccountID: &realAccountID,
		UsageType:     UsageAlertTypeOverall,
		Window:        UsageAlertWindow7d,
		Metric:        UsageAlertMetricUsed,
		Operator:      UsageAlertOperatorGTE,
		Threshold:     80,
		StepPercent:   &step,
		Enabled:       true,
	}

	triggers, err := svc.evaluateRules(context.Background(), previous, &evaluation, []*UsageAlertRule{rule})

	require.NoError(t, err)
	require.Len(t, triggers, 1)
	require.False(t, triggers[0].AccountReset)
	require.NotEqual(t, "new-generation", triggers[0].StateAnchor)
	require.Equal(t, 88.0, triggers[0].Value)
}

func TestPrepareCodex7dRegularBoundaryAdvancesOnUsageRollback(t *testing.T) {
	boundary := time.Date(2026, 9, 7, 10, 26, 36, 0, time.UTC)
	preannouncedResetAt := boundary.Add(7 * 24 * time.Hour)
	previousSampledAt := boundary.Add(-time.Hour)
	authoritativeAt := boundary.Add(time.Minute)
	previous := &UsageAlertSnapshot{
		RealAccountID: 3,
		Platform:      UsageAlertPlatformOpenAI,
		UsageType:     UsageAlertTypeOverall,
		SampledAt:     previousSampledAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {
				UsedPercent: 88,
				ResetAt:     &preannouncedResetAt,
				SampledAt:   &previousSampledAt,
				BoundaryAt:  &boundary,
				Generation:  6,
			},
		},
	}
	current := UsageAlertSnapshot{
		RealAccountID: 3,
		Platform:      UsageAlertPlatformOpenAI,
		UsageType:     UsageAlertTypeOverall,
		Source:        UsageAlertSourceOpenAICodexUsageAPI,
		SampledAt:     authoritativeAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {
				UsedPercent:      0,
				RemainingPercent: 100,
				ResetAt:          &preannouncedResetAt,
			},
		},
	}

	evaluation, persisted, accepted, refresh := prepareUsageAlertSnapshot(previous, current)
	weekly := persisted.Windows[UsageAlertWindow7d]

	require.True(t, accepted)
	require.False(t, refresh)
	require.Equal(t, int64(7), weekly.Generation)
	require.Equal(t, &preannouncedResetAt, weekly.BoundaryAt)

	lastValue := 88.0
	stateRepo := &usageAlertGenerationStateRepoStub{state: &UsageAlertState{
		LastStatus:     UsageAlertStatusTriggered,
		LastValue:      &lastValue,
		LastResetAt:    &boundary,
		LastGeneration: 6,
	}}
	svc := NewUsageAlertService(stateRepo, nil)
	realAccountID := int64(3)
	step := 5.0
	rule := &UsageAlertRule{
		ID:            8,
		Platform:      UsageAlertPlatformOpenAI,
		RealAccountID: &realAccountID,
		UsageType:     UsageAlertTypeOverall,
		Window:        UsageAlertWindow7d,
		Metric:        UsageAlertMetricUsed,
		Operator:      UsageAlertOperatorGTE,
		Threshold:     80,
		StepPercent:   &step,
		Enabled:       true,
	}

	triggers, err := svc.evaluateRules(context.Background(), previous, &evaluation, []*UsageAlertRule{rule})

	require.NoError(t, err)
	require.Len(t, triggers, 1)
	require.True(t, triggers[0].AccountReset)
	require.Equal(t, "new-generation", triggers[0].StateAnchor)
}

func TestCodex7dUsageRollbackNeedsMoreThanOnePoint(t *testing.T) {
	boundary := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	previousSampledAt := boundary.Add(-2 * time.Hour)
	previous := UsageAlertWindowSnapshot{
		UsedPercent: 88,
		ResetAt:     &boundary,
		SampledAt:   &previousSampledAt,
		BoundaryAt:  &boundary,
		Generation:  3,
	}
	for _, tc := range []struct {
		name               string
		usedPercent        float64
		expectedGeneration int64
	}{
		{name: "below one point", usedPercent: 87.1, expectedGeneration: 3},
		{name: "exactly one point", usedPercent: 87, expectedGeneration: 3},
		{name: "above one point", usedPercent: 86.9, expectedGeneration: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sampledAt := boundary.Add(-time.Hour)
			resetAt := boundary.Add(7 * 24 * time.Hour)

			got, accepted, refresh := prepareCodex7dWindow(
				previous,
				UsageAlertWindowSnapshot{
					UsedPercent: tc.usedPercent,
					ResetAt:     &resetAt,
					SampledAt:   &sampledAt,
				},
				UsageAlertSourceOpenAICodexUsageAPI,
				sampledAt,
			)

			require.True(t, accepted)
			require.False(t, refresh)
			require.Equal(t, tc.expectedGeneration, got.Generation)
			require.Equal(t, &resetAt, got.BoundaryAt)
		})
	}
}

// A reset that lands while the account is barely used still rolls the usage
// back, so generation must advance on the relative drop rather than on the
// absolute level.
func TestCodex7dUsageRollbackDetectsLowUsageReset(t *testing.T) {
	boundary := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	previousSampledAt := boundary.Add(-2 * time.Hour)
	for _, tc := range []struct {
		name               string
		previousUsed       float64
		currentUsed        float64
		expectedGeneration int64
	}{
		{name: "three percent to zero", previousUsed: 3.2, currentUsed: 0, expectedGeneration: 4},
		{name: "just above the threshold", previousUsed: 1.5, currentUsed: 0.4, expectedGeneration: 4},
		{name: "within the threshold", previousUsed: 1.2, currentUsed: 0.4, expectedGeneration: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := UsageAlertWindowSnapshot{
				UsedPercent: tc.previousUsed,
				ResetAt:     &boundary,
				SampledAt:   &previousSampledAt,
				BoundaryAt:  &boundary,
				Generation:  3,
			}
			sampledAt := boundary.Add(-time.Hour)
			resetAt := boundary.Add(7 * 24 * time.Hour)

			got, accepted, refresh := prepareCodex7dWindow(
				previous,
				UsageAlertWindowSnapshot{
					UsedPercent: tc.currentUsed,
					ResetAt:     &resetAt,
					SampledAt:   &sampledAt,
				},
				UsageAlertSourceOpenAICodexUsageAPI,
				sampledAt,
			)

			require.True(t, accepted)
			require.False(t, refresh)
			require.Equal(t, tc.expectedGeneration, got.Generation)
		})
	}
}

// Header and probe percentages are sampled from a different pipeline than the
// Usage API, so a drop they report must never mint a generation or re-anchor
// the boundary.
func TestCodex7dUsageRollbackIgnoresNonAuthoritativeSources(t *testing.T) {
	boundary := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	previousResetAt := boundary.Add(-time.Hour)
	previousSampledAt := boundary.Add(-3 * time.Hour)
	previous := UsageAlertWindowSnapshot{
		UsedPercent: 88,
		ResetAt:     &previousResetAt,
		SampledAt:   &previousSampledAt,
		BoundaryAt:  &boundary,
		Generation:  3,
	}
	for _, source := range []string{
		UsageAlertSourceOpenAICodexHeaders,
		UsageAlertSourceOpenAICodexProbe,
	} {
		t.Run(source, func(t *testing.T) {
			sampledAt := boundary.Add(-2 * time.Hour)
			resetAt := boundary.Add(7 * 24 * time.Hour)

			got, accepted, refresh := prepareCodex7dWindow(
				previous,
				UsageAlertWindowSnapshot{
					UsedPercent:      0,
					RemainingPercent: 100,
					ResetAt:          &resetAt,
					SampledAt:        &sampledAt,
				},
				source,
				sampledAt,
			)

			require.False(t, accepted)
			require.True(t, refresh)
			require.Empty(t, got)
		})
	}
}

// Accounts without websocket traffic only reach the Usage API once per cycle, at
// the boundary refresh. Every other sample in between is a header, so the
// rollback baseline has to follow the header stream: comparing the authoritative
// reading taken just after one reset against the one taken just after the next
// leaves a difference of roughly zero and would never advance the generation.
func TestCodex7dUsageRollbackUsesLatestAcceptedSampleAfterAWeekOfHeaders(t *testing.T) {
	boundary := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	previousSampledAt := boundary.Add(-time.Minute)
	previous := UsageAlertWindowSnapshot{
		// A week of header samples climbed to 95 since the boundary refresh that
		// last produced an authoritative reading of about 2 percent.
		UsedPercent: 95,
		ResetAt:     &boundary,
		SampledAt:   &previousSampledAt,
		BoundaryAt:  &boundary,
		Generation:  3,
	}
	sampledAt := boundary.Add(time.Minute)
	resetAt := boundary.Add(7 * 24 * time.Hour)

	got, accepted, refresh := prepareCodex7dWindow(
		previous,
		UsageAlertWindowSnapshot{UsedPercent: 3, RemainingPercent: 97, ResetAt: &resetAt, SampledAt: &sampledAt},
		UsageAlertSourceOpenAICodexUsageAPI,
		sampledAt,
	)

	require.True(t, accepted)
	require.False(t, refresh)
	require.Equal(t, int64(4), got.Generation)
	require.Equal(t, &resetAt, got.BoundaryAt)
}

// A single boundary proves nothing about the cycle after it: an authority-only
// baseline gets the first one right and every one afterwards wrong. Walk two
// full cycles the way an account without websocket traffic sees them, where the
// only authoritative samples are the two boundary refreshes.
func TestPrepareCodex7dAdvancesGenerationOnConsecutiveBoundaries(t *testing.T) {
	firstBoundary := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	firstSampledAt := firstBoundary.Add(-time.Minute)
	window := UsageAlertWindowSnapshot{
		UsedPercent: 95,
		ResetAt:     &firstBoundary,
		SampledAt:   &firstSampledAt,
		BoundaryAt:  &firstBoundary,
		Generation:  3,
	}

	secondBoundary := firstBoundary.Add(7 * 24 * time.Hour)
	sampledAt := firstBoundary.Add(time.Minute)
	window, accepted, _ := prepareCodex7dWindow(
		window,
		UsageAlertWindowSnapshot{UsedPercent: 2, RemainingPercent: 98, ResetAt: &secondBoundary, SampledAt: &sampledAt},
		UsageAlertSourceOpenAICodexUsageAPI,
		sampledAt,
	)
	require.True(t, accepted)
	require.Equal(t, int64(4), window.Generation)
	require.Equal(t, &secondBoundary, window.BoundaryAt)

	// A week of header samples climbs back up without touching the generation.
	sampledAt = firstBoundary.Add(3 * 24 * time.Hour)
	window, accepted, _ = prepareCodex7dWindow(
		window,
		UsageAlertWindowSnapshot{UsedPercent: 95, RemainingPercent: 5, ResetAt: &secondBoundary, SampledAt: &sampledAt},
		UsageAlertSourceOpenAICodexHeaders,
		sampledAt,
	)
	require.True(t, accepted)
	require.Equal(t, int64(4), window.Generation)
	require.Equal(t, 95.0, window.UsedPercent)

	thirdBoundary := secondBoundary.Add(7 * 24 * time.Hour)
	sampledAt = secondBoundary.Add(time.Minute)
	window, accepted, _ = prepareCodex7dWindow(
		window,
		UsageAlertWindowSnapshot{UsedPercent: 3, RemainingPercent: 97, ResetAt: &thirdBoundary, SampledAt: &sampledAt},
		UsageAlertSourceOpenAICodexUsageAPI,
		sampledAt,
	)
	require.True(t, accepted)
	require.Equal(t, int64(5), window.Generation)
	require.Equal(t, &thirdBoundary, window.BoundaryAt)
}

// The manual branch gets one best-effort refresh, which /wham/usage can lose to
// the throttle or a transient failure. Header samples arriving while the window
// awaits the official reset have to keep asking, or the account stays dark until
// the manual horizon expires a cycle later.
func TestPrepareCodex7dAwaitingOfficialResetKeepsRequestingAuthority(t *testing.T) {
	manualResetAt := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	previousSampledAt := manualResetAt.Add(-7 * 24 * time.Hour)
	previous := UsageAlertWindowSnapshot{
		UsedPercent:           0,
		RemainingPercent:      100,
		ResetAt:               &manualResetAt,
		SampledAt:             &previousSampledAt,
		BoundaryAt:            &manualResetAt,
		Generation:            8,
		OfficialResetAnchorAt: &manualResetAt,
		AwaitingOfficialReset: true,
	}
	sampledAt := previousSampledAt.Add(time.Hour)

	for _, source := range []string{UsageAlertSourceOpenAICodexHeaders, UsageAlertSourceOpenAICodexProbe} {
		t.Run(source, func(t *testing.T) {
			_, accepted, refresh := prepareCodex7dWindow(
				previous,
				UsageAlertWindowSnapshot{UsedPercent: 5, RemainingPercent: 95, ResetAt: &manualResetAt, SampledAt: &sampledAt},
				source,
				sampledAt,
			)

			require.False(t, accepted)
			require.True(t, refresh)
		})
	}
}

func TestPrepareCodex7dRegularBoundaryRejectsInvalidAuthority(t *testing.T) {
	boundary := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	previousSampledAt := boundary.Add(2 * time.Hour)
	previous := UsageAlertWindowSnapshot{
		ResetAt:    &boundary,
		SampledAt:  &previousSampledAt,
		BoundaryAt: &boundary,
		Generation: 3,
	}
	for _, tc := range []struct {
		name            string
		sampledAt       time.Time
		resetAt         time.Time
		expectedRefresh bool
	}{
		{
			name:            "older sample",
			sampledAt:       previousSampledAt.Add(-time.Minute),
			resetAt:         boundary.Add(7 * 24 * time.Hour),
			expectedRefresh: false,
		},
		{
			name:            "expired reset",
			sampledAt:       boundary.Add(3 * time.Hour),
			resetAt:         boundary.Add(2 * time.Hour),
			expectedRefresh: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, accepted, refresh := prepareCodex7dWindow(
				previous,
				UsageAlertWindowSnapshot{ResetAt: &tc.resetAt, SampledAt: &tc.sampledAt},
				UsageAlertSourceOpenAICodexUsageAPI,
				tc.sampledAt,
			)

			require.False(t, accepted)
			require.Equal(t, tc.expectedRefresh, refresh)
		})
	}
}

func TestPrepareCodex7dConfirmsOfficialResetWhenAuthorityArrivesDaysLate(t *testing.T) {
	boundary := time.Date(2026, 8, 7, 11, 5, 0, 0, time.UTC)
	previousReset := boundary
	authoritativeAt := boundary.Add(2 * 24 * time.Hour)
	officialResetAt := boundary.Add(7 * 24 * time.Hour)
	previous := &UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		SampledAt: boundary.Add(-time.Minute),
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 88, ResetAt: &previousReset, BoundaryAt: &boundary, Generation: 4},
		},
	}
	current := UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		Source:    UsageAlertSourceOpenAICodexUsageAPI,
		SampledAt: authoritativeAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 0, RemainingPercent: 100, ResetAt: &officialResetAt},
		},
	}

	_, persisted, accepted, refresh := prepareUsageAlertSnapshot(previous, current)

	require.True(t, accepted)
	require.False(t, refresh)
	require.Equal(t, int64(5), persisted.Windows[UsageAlertWindow7d].Generation)
}

func TestPrepareCodex7dRetriesUnconfirmedAuthority(t *testing.T) {
	boundary := time.Date(2026, 8, 7, 11, 5, 0, 0, time.UTC)
	manualResetAt := boundary.Add(7 * 24 * time.Hour)
	shortResetAt := boundary.Add(5 * 24 * time.Hour)
	previous := &UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		SampledAt: boundary.Add(-time.Minute),
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {
				ResetAt:               &manualResetAt,
				BoundaryAt:            &boundary,
				Generation:            8,
				AwaitingOfficialReset: true,
			},
		},
	}
	for _, currentReset := range []*time.Time{nil, &shortResetAt} {
		current := UsageAlertSnapshot{
			Platform:  UsageAlertPlatformOpenAI,
			UsageType: UsageAlertTypeOverall,
			Source:    UsageAlertSourceOpenAICodexUsageAPI,
			SampledAt: boundary.Add(2 * time.Hour),
			Windows: map[string]UsageAlertWindowSnapshot{
				UsageAlertWindow7d: {ResetAt: currentReset},
			},
		}

		_, _, accepted, refresh := prepareUsageAlertSnapshot(previous, current)
		require.False(t, accepted)
		require.True(t, refresh)
	}
}

func TestPrepareCodex7dRejectsOlderSampleInSameGeneration(t *testing.T) {
	sampledAt := time.Date(2026, 8, 7, 11, 0, 0, 0, time.UTC)
	boundary := sampledAt.Add(24 * time.Hour)
	previousSampledAt := sampledAt.Add(time.Minute)
	previous := &UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		SampledAt: previousSampledAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {ResetAt: &boundary, BoundaryAt: &boundary, Generation: 4, SampledAt: &previousSampledAt},
		},
	}
	current := UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		Source:    UsageAlertSourceOpenAICodexHeaders,
		SampledAt: sampledAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {ResetAt: &boundary},
		},
	}

	_, _, accepted, _ := prepareUsageAlertSnapshot(previous, current)

	require.False(t, accepted)
}

func TestPrepareCodex7dDueBoundaryRequestsAuthorityWithoutMaskingFreshFiveHour(t *testing.T) {
	boundary := time.Date(2026, 8, 7, 11, 5, 0, 0, time.UTC)
	sampledAt := boundary.Add(time.Minute)
	weeklyReset := sampledAt.Add(7 * 24 * time.Hour)
	fiveHourReset := sampledAt.Add(5 * time.Hour)
	previousWeekly := UsageAlertWindowSnapshot{
		UsedPercent:           3,
		RemainingPercent:      97,
		ResetAt:               &weeklyReset,
		BoundaryAt:            &boundary,
		Generation:            8,
		AwaitingOfficialReset: true,
	}
	previous := &UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		SampledAt: boundary.Add(-time.Minute),
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow5h: {Generation: 2},
			UsageAlertWindow7d: previousWeekly,
		},
	}
	current := UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		Source:    UsageAlertSourceOpenAICodexHeaders,
		SampledAt: sampledAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow5h: {UsedPercent: 45, RemainingPercent: 55, ResetAt: &fiveHourReset},
			UsageAlertWindow7d: {UsedPercent: 4, RemainingPercent: 96, ResetAt: &weeklyReset},
		},
	}

	evaluation, persisted, accepted, refresh := prepareUsageAlertSnapshot(previous, current)

	require.True(t, accepted)
	require.True(t, refresh)
	require.Contains(t, evaluation.Windows, UsageAlertWindow5h)
	require.NotContains(t, evaluation.Windows, UsageAlertWindow7d)
	persistedWeekly := persisted.Windows[UsageAlertWindow7d]
	require.Equal(t, previousWeekly.ResetAt, persistedWeekly.ResetAt)
	require.Equal(t, previousWeekly.BoundaryAt, persistedWeekly.BoundaryAt)
	require.Equal(t, previousWeekly.Generation, persistedWeekly.Generation)
	require.True(t, persistedWeekly.AwaitingOfficialReset)
	require.Equal(t, previous.SampledAt, *persistedWeekly.SampledAt)
}

func TestPrepareCodex7dRejectsLatePreManualSample(t *testing.T) {
	sampledAt := time.Date(2026, 8, 7, 11, 0, 0, 0, time.UTC)
	boundary := sampledAt.Add(5 * time.Minute)
	manualResetAt := sampledAt.Add(7 * 24 * time.Hour)
	previous := &UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		SampledAt: sampledAt.Add(-time.Second),
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {
				ResetAt:               &manualResetAt,
				BoundaryAt:            &boundary,
				Generation:            8,
				AwaitingOfficialReset: true,
			},
		},
	}
	current := UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		Source:    UsageAlertSourceOpenAICodexHeaders,
		SampledAt: sampledAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 90, RemainingPercent: 10, ResetAt: &boundary},
		},
	}

	_, _, accepted, refresh := prepareUsageAlertSnapshot(previous, current)

	require.False(t, accepted)
	// Rejecting the sample is not enough: only an authoritative one can settle
	// the awaiting state, and nothing else will ask for it.
	require.True(t, refresh)
}

func TestPrepareCodex7dRejectsDriftedOldHorizonWhileAwaitingOfficialReset(t *testing.T) {
	sampledAt := time.Date(2026, 8, 7, 11, 0, 0, 0, time.UTC)
	boundary := sampledAt.Add(5 * time.Minute)
	manualResetAt := sampledAt.Add(7 * 24 * time.Hour)
	driftedOldResetAt := boundary.Add(3 * time.Minute)
	previous := &UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		SampledAt: sampledAt.Add(-time.Second),
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {
				ResetAt:               &manualResetAt,
				BoundaryAt:            &boundary,
				Generation:            8,
				AwaitingOfficialReset: true,
			},
		},
	}
	current := UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		Source:    UsageAlertSourceOpenAICodexHeaders,
		SampledAt: sampledAt,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 90, RemainingPercent: 10, ResetAt: &driftedOldResetAt},
		},
	}

	_, _, accepted, refresh := prepareUsageAlertSnapshot(previous, current)

	require.False(t, accepted)
	require.True(t, refresh)
}

func TestEvaluateCodex7dUsesGenerationInsteadOfResetAtDrift(t *testing.T) {
	previousReset := time.Date(2026, 8, 8, 11, 42, 0, 0, time.UTC)
	driftedReset := previousReset.Add(-4 * time.Minute)
	lastValue := 19.0
	repo := &usageAlertGenerationStateRepoStub{state: &UsageAlertState{
		LastStatus:     UsageAlertStatusNormal,
		LastValue:      &lastValue,
		LastResetAt:    &previousReset,
		LastGeneration: 4,
	}}
	svc := NewUsageAlertService(repo, nil)
	realAccountID := int64(1)
	step := 20.0
	rule := &UsageAlertRule{
		ID:            7,
		Platform:      UsageAlertPlatformOpenAI,
		RealAccountID: &realAccountID,
		UsageType:     UsageAlertTypeOverall,
		Window:        UsageAlertWindow7d,
		Metric:        UsageAlertMetricUsed,
		Operator:      UsageAlertOperatorGTE,
		Threshold:     20,
		StepPercent:   &step,
		Enabled:       true,
	}
	previous := &UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 19, ResetAt: &previousReset, Generation: 4},
		},
	}
	current := &UsageAlertSnapshot{
		RealAccountID: 1,
		Platform:      UsageAlertPlatformOpenAI,
		UsageType:     UsageAlertTypeOverall,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 62, RemainingPercent: 38, ResetAt: &driftedReset, Generation: 4},
		},
	}

	triggers, err := svc.evaluateRules(context.Background(), previous, current, []*UsageAlertRule{rule})

	require.NoError(t, err)
	require.Len(t, triggers, 1)
	require.Equal(t, 62.0, triggers[0].Value)
	require.NotEqual(t, "new-generation", triggers[0].StateAnchor)
}

func TestEvaluateCodex7dRearmsLegacyStateAfterManualGenerationAdvance(t *testing.T) {
	officialBoundary := time.Date(2026, 8, 7, 11, 5, 0, 0, time.UTC)
	manualResetAt := officialBoundary.Add(7 * 24 * time.Hour)
	lastValue := 20.0
	lastTriggeredAt := officialBoundary.Add(-time.Hour)
	repo := &usageAlertGenerationStateRepoStub{state: &UsageAlertState{
		LastStatus:      UsageAlertStatusTriggered,
		LastTriggeredAt: &lastTriggeredAt,
		LastValue:       &lastValue,
		LastResetAt:     &officialBoundary,
		LastGeneration:  0,
	}}
	svc := NewUsageAlertService(repo, nil)
	rule := validUsageAlertRuleForTest()
	rule.ID = 7
	rule.CooldownMinutes = 0
	previous := &UsageAlertSnapshot{
		Platform:  UsageAlertPlatformOpenAI,
		UsageType: UsageAlertTypeOverall,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {RemainingPercent: 10, ResetAt: &officialBoundary},
		},
	}
	current := &UsageAlertSnapshot{
		RealAccountID: 1,
		Platform:      UsageAlertPlatformOpenAI,
		UsageType:     UsageAlertTypeOverall,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {RemainingPercent: 10, ResetAt: &manualResetAt, Generation: 2},
		},
	}

	triggers, err := svc.evaluateRules(context.Background(), previous, current, []*UsageAlertRule{rule})

	require.NoError(t, err)
	require.Len(t, triggers, 2)
	require.True(t, triggers[0].AccountReset)
	require.True(t, triggers[0].Resolved)
	require.Equal(t, "new-generation", triggers[1].StateAnchor)
	require.False(t, triggers[1].Resolved)
}

func TestEvaluateCodex7dLegacyStateKeepsResetTriggerAcrossSnapshotReplay(t *testing.T) {
	oldReset := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	newReset := oldReset.Add(7 * 24 * time.Hour)
	repo := &usageAlertGenerationStateRepoStub{state: &UsageAlertState{
		LastStatus:     UsageAlertStatusNormal,
		LastResetAt:    &oldReset,
		LastGeneration: 0,
	}}
	svc := NewUsageAlertService(repo, nil)
	rule := validUsageAlertRuleForTest()
	rule.ID = 7
	current := &UsageAlertSnapshot{
		RealAccountID: 1,
		Platform:      UsageAlertPlatformOpenAI,
		UsageType:     UsageAlertTypeOverall,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {RemainingPercent: 90, ResetAt: &newReset, Generation: 2},
		},
	}

	triggers, err := svc.evaluateRules(context.Background(), current, current, []*UsageAlertRule{rule})

	require.NoError(t, err)
	require.Len(t, triggers, 1)
	require.True(t, triggers[0].AccountReset)
}

func TestUsageAlertEventIDIsStableAcrossResetAtDriftWithinGeneration(t *testing.T) {
	firstReset := time.Date(2026, 8, 8, 11, 42, 0, 0, time.UTC)
	secondReset := firstReset.Add(-4 * time.Minute)
	realAccountID := int64(1)
	snapshot := &UsageAlertSnapshot{RealAccountID: 1, UsageType: UsageAlertTypeOverall}
	rule := &UsageAlertRule{
		ID:            7,
		RealAccountID: &realAccountID,
		UsageType:     UsageAlertTypeOverall,
		Window:        UsageAlertWindow7d,
		Metric:        UsageAlertMetricUsed,
		Operator:      UsageAlertOperatorGTE,
		Threshold:     20,
	}
	first := UsageAlertTrigger{
		Rule:        rule,
		Window:      UsageAlertWindow7d,
		WindowState: UsageAlertWindowSnapshot{ResetAt: &firstReset, Generation: 4},
		StateAnchor: "same-state",
	}
	second := first
	second.WindowState.ResetAt = &secondReset

	firstEvent := buildUsageAlertWebhookEvent(snapshot, nil, first)
	secondEvent := buildUsageAlertWebhookEvent(snapshot, nil, second)

	require.Equal(t, firstEvent.EventID, secondEvent.EventID)
}

type usageAlertGenerationStateRepoStub struct {
	UsageAlertRepository
	state             *UsageAlertState
	getStateErr       error
	lastUpsertedState *UsageAlertState
	upsertStateCalls  int
}

func (s *usageAlertGenerationStateRepoStub) GetState(_ context.Context, _, _ int64, _, _ string) (*UsageAlertState, error) {
	return s.state, s.getStateErr
}

func (s *usageAlertGenerationStateRepoStub) UpsertState(_ context.Context, state *UsageAlertState) error {
	s.upsertStateCalls++
	s.lastUpsertedState = state
	return nil
}

func TestEvaluateRulesRejectsWindowOlderThanPersistedStateReset(t *testing.T) {
	oldReset := time.Date(2026, 7, 14, 0, 0, 0, 0, time.UTC)
	newReset := oldReset.Add(7 * 24 * time.Hour)
	repo := &usageAlertGenerationStateRepoStub{
		state: &UsageAlertState{LastStatus: UsageAlertStatusNormal, LastResetAt: &newReset},
	}
	svc := NewUsageAlertService(repo, nil)
	rule := validUsageAlertRuleForTest()
	rule.ID = 7
	current := &UsageAlertSnapshot{
		RealAccountID: 1,
		UsageType:     UsageAlertTypeOverall,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {UsedPercent: 95, RemainingPercent: 5, ResetAt: &oldReset},
		},
	}

	triggers, err := svc.evaluateRules(context.Background(), nil, current, []*UsageAlertRule{rule})

	require.NoError(t, err)
	require.Empty(t, triggers)
	require.Zero(t, repo.upsertStateCalls)
}

func TestEvaluateRulesTreatsNewResetGenerationAsFresh(t *testing.T) {
	oldReset := time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC)
	newReset := oldReset.Add(7 * 24 * time.Hour)
	lastValue := 10.0
	lastTriggeredAt := time.Now().UTC()
	repo := &usageAlertGenerationStateRepoStub{state: &UsageAlertState{
		LastStatus:      UsageAlertStatusTriggered,
		LastTriggeredAt: &lastTriggeredAt,
		LastValue:       &lastValue,
		LastResetAt:     &oldReset,
	}}
	svc := NewUsageAlertService(repo, nil)
	rule := validUsageAlertRuleForTest()
	rule.ID = 7
	rule.CooldownMinutes = 0
	previous := &UsageAlertSnapshot{Windows: map[string]UsageAlertWindowSnapshot{
		UsageAlertWindow7d: {RemainingPercent: 10, ResetAt: &oldReset},
	}}
	current := &UsageAlertSnapshot{
		RealAccountID: 1,
		UsageType:     UsageAlertTypeOverall,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {RemainingPercent: 10, ResetAt: &newReset},
		},
	}

	triggers, err := svc.evaluateRules(context.Background(), previous, current, []*UsageAlertRule{rule})

	require.NoError(t, err)
	require.Len(t, triggers, 1)
	require.False(t, triggers[0].AccountReset)
	require.False(t, triggers[0].Resolved)
	require.Equal(t, "new-generation", triggers[0].StateAnchor)
}

func TestEvaluateRulesFailsClosedWhenStateReadFails(t *testing.T) {
	repo := &usageAlertGenerationStateRepoStub{getStateErr: errors.New("database unavailable")}
	svc := NewUsageAlertService(repo, nil)
	rule := validUsageAlertRuleForTest()
	rule.ID = 7
	current := &UsageAlertSnapshot{
		RealAccountID: 1,
		UsageType:     UsageAlertTypeOverall,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {RemainingPercent: 10},
		},
	}

	triggers, err := svc.evaluateRules(context.Background(), nil, current, []*UsageAlertRule{rule})

	require.ErrorContains(t, err, "get state for rule 7")
	require.Empty(t, triggers)
	require.Zero(t, repo.upsertStateCalls)
}

type usageAlertWebhookRepoStub struct {
	UsageAlertRepository
	webhooks map[int64]*UsageAlertWebhook
	updated  *UsageAlertWebhook
}

func (s *usageAlertWebhookRepoStub) GetWebhook(_ context.Context, id int64) (*UsageAlertWebhook, error) {
	w, ok := s.webhooks[id]
	if !ok {
		return nil, ErrAccountNotFound
	}
	return w, nil
}

func (s *usageAlertWebhookRepoStub) CreateWebhook(_ context.Context, webhook *UsageAlertWebhook) (*UsageAlertWebhook, error) {
	s.updated = webhook
	return webhook, nil
}

func (s *usageAlertWebhookRepoStub) UpdateWebhook(_ context.Context, webhook *UsageAlertWebhook) (*UsageAlertWebhook, error) {
	s.updated = webhook
	return webhook, nil
}

func TestUsageAlertWebhookSSRFRedactionAndTokenPreservation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("internal-secret-body"))
	}))
	defer server.Close()

	t.Run("private webhook targets blocked at create update test and redirect", func(t *testing.T) {
		repo := &usageAlertWebhookRepoStub{}
		svc := NewUsageAlertService(repo, nil)
		_, err := svc.CreateWebhook(context.Background(), &UsageAlertWebhook{
			Name: "ssrf",
			Type: UsageAlertWebhookTypeJSONPost,
			URL:  "http://127.0.0.1:8080/hook",
		})
		require.ErrorContains(t, err, "not allowed")

		err = svc.TestWebhook(context.Background(), &UsageAlertWebhook{
			Name: "ssrf-test",
			Type: UsageAlertWebhookTypeJSONPost,
			URL:  "http://169.254.169.254/latest/meta-data",
		})
		require.ErrorContains(t, err, "not allowed")

		redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.1:1/private", http.StatusFound)
		}))
		defer redirectSrv.Close()
		client := newSafeUsageAlertHTTPClient(time.Second)
		require.Error(t, client.CheckRedirect(httptest.NewRequest(http.MethodPost, "http://127.0.0.1:1/private", nil), []*http.Request{httptest.NewRequest(http.MethodPost, redirectSrv.URL, nil)}))
	})

	t.Run("non-2xx response body is never echoed", func(t *testing.T) {
		svc := &UsageAlertService{httpClient: server.Client()}
		req, err := http.NewRequest(http.MethodPost, server.URL, nil)
		require.NoError(t, err)
		err = svc.doWebhookRequest(req)
		require.EqualError(t, err, "webhook returned status 502")
		require.NotContains(t, err.Error(), "internal-secret-body")
	})

	t.Run("sanitize strips telegram bot_token and update preserves blank token", func(t *testing.T) {
		repo := &usageAlertWebhookRepoStub{
			webhooks: map[int64]*UsageAlertWebhook{
				5: {
					ID: 5, Name: "tg", Type: UsageAlertWebhookTypeTelegram,
					Config: map[string]any{"bot_token": "123:secret", "chat_id": "-1001"},
				},
			},
		}
		sanitized := SanitizeUsageAlertWebhook(repo.webhooks[5])
		require.NotContains(t, sanitized.Config, "bot_token")
		require.Equal(t, true, sanitized.Config["has_bot_token"])
		require.Equal(t, "123:secret", repo.webhooks[5].Config["bot_token"], "must not mutate source map")

		binding := SanitizeUsageAlertBinding(&UsageAlertBinding{ID: 1, Webhook: repo.webhooks[5]})
		require.NotContains(t, binding.Webhook.Config, "bot_token")
		require.Equal(t, true, binding.Webhook.Config["has_bot_token"])

		svc := NewUsageAlertService(repo, nil)
		updated, err := svc.UpdateWebhook(context.Background(), &UsageAlertWebhook{
			ID:     5,
			Name:   "tg-renamed",
			Type:   UsageAlertWebhookTypeTelegram,
			Config: map[string]any{"bot_token": "", "chat_id": "-1001"},
		})
		require.NoError(t, err)
		require.Equal(t, "123:secret", updated.Config["bot_token"])
	})
}

func TestUsageAlertMergePendingWindowsRuleSemanticsAndStop(t *testing.T) {
	t0 := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	first := UsageAlertSnapshot{
		AccountID: 1, RealAccountID: 9, Platform: UsageAlertPlatformAnthropic, UsageType: UsageAlertTypeOverall,
		SampledAt: t0,
		Windows:   map[string]UsageAlertWindowSnapshot{UsageAlertWindow5h: {UsedPercent: 30, RemainingPercent: 70}},
	}
	second := UsageAlertSnapshot{
		AccountID: 1, RealAccountID: 9, Platform: UsageAlertPlatformAnthropic, UsageType: UsageAlertTypeOverall,
		SampledAt: t1,
		Windows:   map[string]UsageAlertWindowSnapshot{UsageAlertWindow7d: {UsedPercent: 45, RemainingPercent: 55}},
	}
	merged := mergePendingUsageAlertSnapshot(mergePendingUsageAlertSnapshot(nil, first), second)
	require.Contains(t, merged.Windows, UsageAlertWindow5h)
	require.Contains(t, merged.Windows, UsageAlertWindow7d)
	require.Equal(t, 30.0, merged.Windows[UsageAlertWindow5h].UsedPercent)
	require.Equal(t, 45.0, merged.Windows[UsageAlertWindow7d].UsedPercent)

	base := validUsageAlertRuleForTest()
	changed := validUsageAlertRuleForTest()
	changed.Name = "only renamed"
	changed.CooldownMinutes = 120
	require.False(t, UsageAlertRuleSemanticsChanged(base, changed))
	changed.Threshold = 15
	require.True(t, UsageAlertRuleSemanticsChanged(base, changed))
	platformChanged := validUsageAlertRuleForTest()
	platformChanged.Platform = UsageAlertPlatformAnthropic
	require.True(t, UsageAlertRuleSemanticsChanged(base, platformChanged))

	// Per-window SampledAt from merged snapshots must survive prepareUsageAlertSnapshot.
	perWindowCurrent := UsageAlertSnapshot{
		AccountID:     1,
		RealAccountID: 9,
		Platform:      UsageAlertPlatformAnthropic,
		UsageType:     UsageAlertTypeOverall,
		SampledAt:     t1,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow5h: {UsedPercent: 30, RemainingPercent: 70, SampledAt: &t0},
			UsageAlertWindow7d: {UsedPercent: 45, RemainingPercent: 55, SampledAt: &t1},
		},
	}
	evalSnap, persistedSnap, ok, _ := prepareUsageAlertSnapshot(nil, perWindowCurrent)
	require.True(t, ok)
	require.NotNil(t, evalSnap.Windows[UsageAlertWindow5h].SampledAt)
	require.Equal(t, t0, *evalSnap.Windows[UsageAlertWindow5h].SampledAt)
	require.Equal(t, t0, *persistedSnap.Windows[UsageAlertWindow5h].SampledAt)
	require.Equal(t, t1, *evalSnap.Windows[UsageAlertWindow7d].SampledAt)

	svc := NewUsageAlertService(&usageAlertWebhookRepoStub{}, nil)
	svc.Stop()
	require.True(t, svc.stopped.Load())
}

func TestUsageAlertMergedSnapshotPreservesPerWindowProvenance(t *testing.T) {
	t0 := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	resetAt := t0.Add(5 * 24 * time.Hour)
	fiveResetAt := t0.Add(5 * time.Hour)

	previous := &UsageAlertSnapshot{
		AccountID:     1,
		RealAccountID: 9,
		Platform:      UsageAlertPlatformOpenAI,
		UsageType:     UsageAlertTypeOverall,
		Source:        UsageAlertSourceOpenAICodexUsageAPI,
		SampledAt:     t0.Add(-time.Minute),
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {
				UsedPercent:      80,
				RemainingPercent: 20,
				ResetAt:          &resetAt,
				Generation:       4,
				BoundaryAt:       &resetAt,
			},
		},
	}

	// Queued 7d header sample with lower usage (stale/drifted header reading) followed by
	// another linked account's 5h-only Usage API sample must NOT make the 7d header
	// authoritative or bump 7d Generation.
	queuedHeader := UsageAlertSnapshot{
		AccountID:     1,
		RealAccountID: 9,
		Platform:      UsageAlertPlatformOpenAI,
		UsageType:     UsageAlertTypeOverall,
		Source:        UsageAlertSourceOpenAICodexHeaders,
		SampledAt:     t0,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow7d: {
				UsedPercent:      10,
				RemainingPercent: 90,
				ResetAt:          &resetAt,
			},
		},
	}
	linkedFiveHour := UsageAlertSnapshot{
		AccountID:     2,
		RealAccountID: 9,
		Platform:      UsageAlertPlatformOpenAI,
		UsageType:     UsageAlertTypeOverall,
		Source:        UsageAlertSourceOpenAICodexUsageAPI,
		SampledAt:     t1,
		Windows: map[string]UsageAlertWindowSnapshot{
			UsageAlertWindow5h: {
				UsedPercent:      25,
				RemainingPercent: 75,
				ResetAt:          &fiveResetAt,
			},
		},
	}

	merged := mergePendingUsageAlertSnapshot(mergePendingUsageAlertSnapshot(nil, queuedHeader), linkedFiveHour)
	require.Equal(t, UsageAlertSourceOpenAICodexHeaders, merged.Windows[UsageAlertWindow7d].Source)
	require.Equal(t, int64(1), merged.Windows[UsageAlertWindow7d].AccountID)
	require.Equal(t, UsageAlertSourceOpenAICodexUsageAPI, merged.Windows[UsageAlertWindow5h].Source)
	require.Equal(t, int64(2), merged.Windows[UsageAlertWindow5h].AccountID)

	evalSnap, persistedSnap, ok, refresh := prepareUsageAlertSnapshot(previous, *merged)
	require.True(t, ok)
	require.True(t, refresh)
	require.NotContains(t, evalSnap.Windows, UsageAlertWindow7d)
	require.Equal(t, 25.0, evalSnap.Windows[UsageAlertWindow5h].UsedPercent)
	require.Equal(t, 80.0, persistedSnap.Windows[UsageAlertWindow7d].UsedPercent)
	require.Equal(t, int64(4), persistedSnap.Windows[UsageAlertWindow7d].Generation)

	// A rising header in the same mixed-source batch keeps its own provenance.
	header := merged.Windows[UsageAlertWindow7d]
	header.UsedPercent, header.RemainingPercent = 90, 10
	merged.Windows[UsageAlertWindow7d] = header
	evalSnap, _, ok, refresh = prepareUsageAlertSnapshot(previous, *merged)
	require.True(t, ok)
	require.False(t, refresh)
	rule := validUsageAlertRuleForTest()
	rule.ID = 77
	rule.Window = UsageAlertWindow7d
	ev := buildUsageAlertWebhookEvent(&evalSnap, &RealAccount{ID: 9, Name: "Main"}, UsageAlertTrigger{
		Rule:        rule,
		Window:      UsageAlertWindow7d,
		Value:       evalSnap.Windows[UsageAlertWindow7d].RemainingPercent,
		WindowState: evalSnap.Windows[UsageAlertWindow7d],
		TriggeredAt: t1,
	})
	require.Equal(t, UsageAlertSourceOpenAICodexHeaders, ev.Source)
	require.Equal(t, int64(1), ev.AccountID)
}

func TestUsageAlertSSRFBlocklistTrailingSlashProxyAndConcurrentStop(t *testing.T) {
	t.Run("disallowed IP blocklist covers special-use IPv4 and IPv6 transitions", func(t *testing.T) {
		blocked := []string{
			"0.0.0.1",
			"100.100.100.200",
			"192.0.0.1",
			"198.18.0.1",
			"240.0.0.1",
			"255.255.255.255",
			"64:ff9b::7f00:1",
			"64:ff9b:1::1",
			"2002:7f00:1::1",
		}
		for _, ipStr := range blocked {
			ip := net.ParseIP(ipStr)
			require.NotNil(t, ip, ipStr)
			require.True(t, isDisallowedWebhookIP(ip), "expected %s to be blocked", ipStr)
		}
		allowed := []string{
			"93.184.216.34",
			"2606:2800:220:1:248:1893:25c8:1946",
		}
		for _, ipStr := range allowed {
			ip := net.ParseIP(ipStr)
			require.NotNil(t, ip, ipStr)
			require.False(t, isDisallowedWebhookIP(ip), "expected %s to be allowed", ipStr)
		}
	})

	t.Run("webhook URL preserves trailing slash", func(t *testing.T) {
		repo := &usageAlertWebhookRepoStub{}
		svc := NewUsageAlertService(repo, nil)
		created, err := svc.CreateWebhook(context.Background(), &UsageAlertWebhook{
			Name: "slash",
			Type: UsageAlertWebhookTypeJSONPost,
			URL:  "https://hooks.example.com/v1/alert/",
		})
		require.NoError(t, err)
		require.Equal(t, "https://hooks.example.com/v1/alert/", created.URL)
	})

	t.Run("environment proxy routes public/telegram requests while preserving vhost/TLS and blocking private DNS", func(t *testing.T) {
		var proxiedTargets []string
		var proxiedRequestURIs []string
		mux := http.NewServeMux()
		mux.HandleFunc("hooks.example.com/alert/", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				proxiedTargets = append(proxiedTargets, r.RequestURI)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			proxiedTargets = append(proxiedTargets, r.Host)
			proxiedRequestURIs = append(proxiedRequestURIs, r.RequestURI)
			if r.Host == "hooks.example.com" {
				originReq := httptest.NewRequest(r.Method, r.URL.RequestURI(), r.Body)
				originReq.Host = r.Host
				mux.ServeHTTP(w, originReq)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer proxySrv.Close()
		proxyURL, err := url.Parse(proxySrv.URL)
		require.NoError(t, err)

		var proxyCalls atomic.Int32
		proxyHook := func(r *http.Request) (*url.URL, error) {
			proxyCalls.Add(1)
			// Simulate IP-based NO_PROXY bypass trap: only hostnames match proxy policy.
			if net.ParseIP(r.URL.Hostname()) != nil {
				return nil, nil
			}
			return proxyURL, nil
		}
		resolveHook := func(_ context.Context, host string) ([]net.IP, error) {
			switch host {
			case "hooks.example.com", "hooks.example.net":
				return []net.IP{net.ParseIP("93.184.216.34")}, nil
			case "rebind.example.com":
				return nil, errors.New("resolved ip 100.100.100.200 is not allowed")
			default:
				return nil, fmt.Errorf("unexpected host lookup: %s", host)
			}
		}
		client := newSafeUsageAlertHTTPClientWithHooks(2*time.Second, proxyHook, resolveHook)

		// Telegram bypasses local DNS resolution when proxied.
		reqTG, err := http.NewRequest(http.MethodPost, "http://api.telegram.org/bot123:abc/sendMessage", nil)
		require.NoError(t, err)
		respTG, err := client.Do(reqTG)
		require.NoError(t, err)
		require.NoError(t, respTG.Body.Close())

		// Public HTTP webhook through an HTTP proxy preserves virtual-host routing Host header and evaluates proxyHook once.
		reqPub, err := http.NewRequest(http.MethodPost, "http://hooks.example.com/alert/", strings.NewReader("payload"))
		require.NoError(t, err)
		respPub, err := client.Do(reqPub)
		require.NoError(t, err)
		require.NoError(t, respPub.Body.Close())
		require.Equal(t, http.StatusNoContent, respPub.StatusCode)
		require.Equal(t, []string{"api.telegram.org", "hooks.example.com"}, proxiedTargets)
		require.Equal(t, []string{"http://api.telegram.org/bot123:abc/sendMessage", "http://hooks.example.com/alert/"}, proxiedRequestURIs)

		// Public HTTPS webhook through an HTTP CONNECT proxy sends the pinned IP in CONNECT target, not the hostname.
		reqHTTPS, err := http.NewRequest(http.MethodPost, "https://hooks.example.com/alert/", strings.NewReader("payload"))
		require.NoError(t, err)
		_, err = client.Do(reqHTTPS)
		require.Error(t, err)
		require.Equal(t, "93.184.216.34:443", proxiedTargets[len(proxiedTargets)-1])
		require.EqualValues(t, 3, proxyCalls.Load())

		// Private DNS target is blocked even when a proxy is configured.
		reqPriv, err := http.NewRequest(http.MethodPost, "http://rebind.example.com/hook", nil)
		require.NoError(t, err)
		_, err = client.Do(reqPriv)
		require.ErrorContains(t, err, "not allowed")
	})

	t.Run("HTTPS webhook through HTTPS forward proxy verifies proxy TLS identity and tunnels pinned IP with origin SNI", func(t *testing.T) {
		originCert, originPool := makeTestWebhookCert(t, "hooks.example.net")
		originMux := http.NewServeMux()
		originMux.HandleFunc("hooks.example.net/alerts", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNoContent)
		})
		originLn, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = originLn.Close() }()
		originSrv := &http.Server{
			Handler:   originMux,
			TLSConfig: &tls.Config{Certificates: []tls.Certificate{originCert}, MinVersion: tls.VersionTLS12},
		}
		go func() { _ = originSrv.ServeTLS(originLn, "", "") }()
		defer func() { _ = originSrv.Close() }()

		var connectTarget atomic.Value
		var connects atomic.Int32
		proxySrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			connects.Add(1)
			connectTarget.Store(r.RequestURI)
			upstreamConn, dialErr := net.DialTimeout("tcp", originLn.Addr().String(), 2*time.Second)
			if dialErr != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				_ = upstreamConn.Close()
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			clientConn, clientBuf, hjErr := hj.Hijack()
			if hjErr != nil {
				_ = upstreamConn.Close()
				return
			}
			_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			go func() {
				defer func() { _ = upstreamConn.Close(); _ = clientConn.Close() }()
				if clientBuf != nil && clientBuf.Reader.Buffered() > 0 {
					_, _ = io.CopyN(upstreamConn, clientBuf, int64(clientBuf.Reader.Buffered()))
				}
				_, _ = io.Copy(upstreamConn, clientConn)
			}()
			go func() {
				defer func() { _ = clientConn.Close(); _ = upstreamConn.Close() }()
				_, _ = io.Copy(clientConn, upstreamConn)
			}()
		}))
		defer proxySrv.Close()

		proxyURL, err := url.Parse(proxySrv.URL)
		require.NoError(t, err)
		roots := originPool
		roots.AddCert(proxySrv.Certificate())

		client := newSafeUsageAlertHTTPClientWithHooks(2*time.Second, http.ProxyURL(proxyURL), func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		})
		safeTransport, ok := client.Transport.(*safeUsageAlertTransport)
		require.True(t, ok)
		safeTransport.base.TLSClientConfig = &tls.Config{
			RootCAs:    roots,
			MinVersion: tls.VersionTLS12,
		}
		resp, err := client.Post("https://hooks.example.net/alerts", "text/plain", strings.NewReader("alert"))
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
		require.EqualValues(t, 1, connects.Load())
		require.Equal(t, "93.184.216.34:443", connectTarget.Load())
	})

	t.Run("SOCKS5 proxy receives pinned public IP without replaying POST on response drop when retry_count=0", func(t *testing.T) {
		var socksRequests []string
		socksLn, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = socksLn.Close() }()

		var accepted atomic.Int32
		httpLn, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = httpLn.Close() }()
		httpSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if accepted.Add(1) == 1 {
				if hj, ok := w.(http.Hijacker); ok {
					c, _, hjErr := hj.Hijack()
					if hjErr == nil {
						_ = c.Close()
					}
				}
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})}
		go func() { _ = httpSrv.Serve(httpLn) }()
		defer func() { _ = httpSrv.Close() }()

		var mu sync.Mutex
		go func() {
			for {
				c, accErr := socksLn.Accept()
				if accErr != nil {
					return
				}
				go func(conn net.Conn) {
					defer func() { _ = conn.Close() }()
					br := bufio.NewReader(conn)
					ver, _ := br.ReadByte()
					nMethods, _ := br.ReadByte()
					if ver != 5 {
						return
					}
					_, _ = io.CopyN(io.Discard, br, int64(nMethods))
					_, _ = conn.Write([]byte{5, 0})
					hdr := make([]byte, 4)
					if _, rErr := io.ReadFull(br, hdr); rErr != nil {
						return
					}
					var dst string
					switch hdr[3] {
					case 1:
						ip := make([]byte, 4)
						_, _ = io.ReadFull(br, ip)
						dst = net.IP(ip).String()
					case 3:
						l, _ := br.ReadByte()
						name := make([]byte, l)
						_, _ = io.ReadFull(br, name)
						dst = string(name)
					}
					portBuf := make([]byte, 2)
					_, _ = io.ReadFull(br, portBuf)
					port := int(portBuf[0])<<8 | int(portBuf[1])
					mu.Lock()
					socksRequests = append(socksRequests, fmt.Sprintf("%s:%d", dst, port))
					mu.Unlock()
					up, dErr := net.Dial("tcp", httpLn.Addr().String())
					if dErr != nil {
						_, _ = conn.Write([]byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0})
						return
					}
					defer func() { _ = up.Close() }()
					_, _ = conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
					go func() { _, _ = io.Copy(up, br) }()
					_, _ = io.Copy(conn, up)
				}(c)
			}
		}()

		socksURL, err := url.Parse("socks5h://" + socksLn.Addr().String())
		require.NoError(t, err)
		client := newSafeUsageAlertHTTPClientWithHooks(2*time.Second, http.ProxyURL(socksURL), func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("93.184.216.35")}, nil
		})
		svc := &UsageAlertService{httpClient: client}
		err = svc.deliverWebhookWithRetry(context.Background(), UsageAlertWebhook{
			Name:       "test",
			URL:        "http://hooks.example.net/alerts",
			Type:       UsageAlertWebhookTypeJSONPost,
			Enabled:    true,
			RetryCount: 0,
		}, UsageAlertWebhookEvent{EventID: "review-test"})
		require.Error(t, err)
		require.EqualValues(t, 1, accepted.Load())
		mu.Lock()
		require.Equal(t, []string{"93.184.216.34:80"}, socksRequests)
		mu.Unlock()
	})

	t.Run("stalled HTTPS proxy TLS handshake honors caller cancellation and closes socket", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		acceptedCh := make(chan struct{})
		closedCh := make(chan struct{})
		go func() {
			conn, accErr := ln.Accept()
			if accErr != nil {
				return
			}
			close(acceptedCh)
			_, _ = io.Copy(io.Discard, conn)
			_ = conn.Close()
			close(closedCh)
		}()

		proxyURL, err := url.Parse("https://" + ln.Addr().String())
		require.NoError(t, err)
		client := newSafeUsageAlertHTTPClientWithHooks(5*time.Second, http.ProxyURL(proxyURL), func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		})
		reqCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "https://hooks.example.net/alerts", strings.NewReader("alert"))
		require.NoError(t, err)

		errCh := make(chan error, 1)
		go func() {
			resp, doErr := client.Do(req)
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			errCh <- doErr
		}()

		<-acceptedCh
		cancel()

		select {
		case doErr := <-errCh:
			require.ErrorIs(t, doErr, context.Canceled)
		case <-time.After(time.Second):
			t.Fatal("client.Do did not unblock after cancellation during stalled proxy TLS")
		}
		select {
		case <-closedCh:
		case <-time.After(time.Second):
			t.Fatal("proxy socket was not closed after caller cancellation")
		}
	})

	t.Run("stalled CONNECT with background request enforces setup timeout and closes socket", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		closedCh := make(chan struct{})
		go func() {
			conn, accErr := ln.Accept()
			if accErr != nil {
				return
			}
			_, _ = io.Copy(io.Discard, conn)
			_ = conn.Close()
			close(closedCh)
		}()

		proxyURL, err := url.Parse("http://" + ln.Addr().String())
		require.NoError(t, err)
		client := newSafeUsageAlertHTTPClientWithHooks(150*time.Millisecond, http.ProxyURL(proxyURL), func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		})
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://hooks.example.net/alerts", strings.NewReader("alert"))
		require.NoError(t, err)

		start := time.Now()
		resp, rtErr := client.Transport.RoundTrip(req)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		require.ErrorIs(t, rtErr, context.DeadlineExceeded)
		require.Less(t, time.Since(start), time.Second)
		select {
		case <-closedCh:
		case <-time.After(time.Second):
			t.Fatal("proxy socket was not closed after CONNECT setup timeout")
		}
	})

	t.Run("oversized CONNECT response header is rejected cleanly", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		go func() {
			conn, accErr := ln.Accept()
			if accErr != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			br := bufio.NewReader(conn)
			_, _ = http.ReadRequest(br)
			_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 Connection Established\r\nX-Huge: %s\r\n\r\n", strings.Repeat("a", 8192))
		}()

		proxyURL, err := url.Parse("http://" + ln.Addr().String())
		require.NoError(t, err)
		client := newSafeUsageAlertHTTPClientWithHooks(2*time.Second, http.ProxyURL(proxyURL), func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		})
		safeTransport, ok := client.Transport.(*safeUsageAlertTransport)
		require.True(t, ok)
		safeTransport.base.MaxResponseHeaderBytes = 2048

		resp, postErr := client.Post("https://hooks.example.net/alerts", "text/plain", strings.NewReader("alert"))
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		require.ErrorContains(t, postErr, "header too large")
	})

	t.Run("concurrent Observe and Stop never panic under race detector", func(t *testing.T) {
		for iter := 0; iter < 20; iter++ {
			svc := NewUsageAlertService(&usageAlertDeliveryRepoStub{rules: []*UsageAlertRule{}}, nil)
			var callers sync.WaitGroup
			for g := 0; g < 8; g++ {
				callers.Add(1)
				go func(id int64) {
					defer callers.Done()
					svc.Observe(context.Background(), &UsageAlertSnapshot{
						AccountID:     id,
						RealAccountID: id,
						Platform:      UsageAlertPlatformOpenAI,
						UsageType:     UsageAlertTypeOverall,
						SampledAt:     time.Now().UTC(),
						Windows: map[string]UsageAlertWindowSnapshot{
							UsageAlertWindow7d: {UsedPercent: 50, RemainingPercent: 50},
						},
					})
				}(int64(g + 1))
			}
			svc.Stop()
			callers.Wait()
		}
	})

	t.Run("rule scope rejects mismatched platform and reserved auto identifier", func(t *testing.T) {
		reserved := "__auto__"
		require.ErrorContains(t, validateRealAccount(&RealAccount{
			Name:       "manual",
			Platform:   UsageAlertPlatformOpenAI,
			Identifier: &reserved,
		}), "reserved")

		repo := &usageAlertRealAccountLookupStub{
			realAccount: &RealAccount{ID: 1, Name: "OpenAI Main", Platform: UsageAlertPlatformOpenAI},
		}
		svc := NewUsageAlertService(repo, nil)
		rule := validUsageAlertRuleForTest()
		rule.Platform = UsageAlertPlatformAnthropic
		_, err := svc.CreateRule(context.Background(), rule)
		require.ErrorContains(t, err, "does not match real account platform")

		rule.Platform = UsageAlertPlatformAll
		err = svc.populateUsageAlertRuleScope(context.Background(), rule)
		require.NoError(t, err)
		require.Equal(t, UsageAlertPlatformOpenAI, rule.Platform)
	})
}

type usageAlertRealAccountLookupStub struct {
	UsageAlertRepository
	realAccount *RealAccount
}

func (s *usageAlertRealAccountLookupStub) GetRealAccount(_ context.Context, _ int64) (*RealAccount, error) {
	return s.realAccount, nil
}

func validUsageAlertRuleForTest() *UsageAlertRule {
	realAccountID := int64(1)
	return &UsageAlertRule{
		Name:            "weekly remaining low",
		Platform:        UsageAlertPlatformOpenAI,
		UsageType:       UsageAlertTypeOverall,
		RealAccountID:   &realAccountID,
		Window:          UsageAlertWindow7d,
		Metric:          UsageAlertMetricRemaining,
		Operator:        UsageAlertOperatorLTE,
		Threshold:       20,
		CooldownMinutes: 60,
		Enabled:         true,
	}
}

func makeTestWebhookCert(t *testing.T, dnsNames ...string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        cert,
	}, pool
}
