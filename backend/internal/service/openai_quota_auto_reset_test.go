package service

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func TestNormalizeOpenAIAutoResetCreditExtra(t *testing.T) {
	t.Run("历史账号默认关闭", func(t *testing.T) {
		account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}
		config := ResolveOpenAIAutoResetCreditConfig(account)
		require.False(t, config.Enabled)
		require.Equal(t, 1.0, config.Threshold5h)
		require.Equal(t, 1.0, config.Threshold7d)
		require.False(t, config.Disabled5h)
		require.False(t, config.Disabled7d)
	})

	t.Run("开启时补齐两个百分百阈值并剥离运行态", func(t *testing.T) {
		extra, err := normalizeOpenAIAutoResetCreditExtra(PlatformOpenAI, AccountTypeOAuth, false, map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey: true,
			OpenAIAutoResetCreditStateExtraKey:   map[string]any{"status": "success"},
		})
		require.NoError(t, err)
		require.Equal(t, 1.0, extra[OpenAIAutoResetCredit5hThresholdExtraKey])
		require.Equal(t, 1.0, extra[OpenAIAutoResetCredit7dThresholdExtraKey])
		require.NotContains(t, extra, OpenAIAutoResetCreditStateExtraKey)
	})

	t.Run("只选择7d触发条件", func(t *testing.T) {
		extra, err := normalizeOpenAIAutoResetCreditExtra(PlatformOpenAI, AccountTypeOAuth, false, map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey:     true,
			OpenAIAutoResetCredit5hDisabledExtraKey:  true,
			OpenAIAutoResetCredit7dDisabledExtraKey:  false,
			OpenAIAutoResetCredit7dThresholdExtraKey: 1.0,
		})
		require.NoError(t, err)
		config := ResolveOpenAIAutoResetCreditConfig(&Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: extra})
		require.True(t, config.Disabled5h)
		require.False(t, config.Disabled7d)
	})

	t.Run("开启时必须选择至少一个条件", func(t *testing.T) {
		_, err := normalizeOpenAIAutoResetCreditExtra(PlatformOpenAI, AccountTypeOAuth, false, map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey:    true,
			OpenAIAutoResetCredit5hDisabledExtraKey: true,
			OpenAIAutoResetCredit7dDisabledExtraKey: true,
		})
		require.Error(t, err)

		// Fork 策略：只有 7d 能授权用卡，开启时关闭 7d（仅 5h）同样拒绝。
		_, err = normalizeOpenAIAutoResetCreditExtra(PlatformOpenAI, AccountTypeOAuth, false, map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey:    true,
			OpenAIAutoResetCredit5hDisabledExtraKey: false,
			OpenAIAutoResetCredit7dDisabledExtraKey: true,
		})
		require.Error(t, err)
		require.Equal(t, "OPENAI_AUTO_RESET_CREDIT_CONDITION_REQUIRED", infraerrors.Reason(err))
	})

	t.Run("阈值和账号类型严格校验", func(t *testing.T) {
		_, err := normalizeOpenAIAutoResetCreditExtra(PlatformOpenAI, AccountTypeOAuth, false, map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey:     true,
			OpenAIAutoResetCredit5hThresholdExtraKey: 0.0009,
		})
		require.Error(t, err)

		_, err = normalizeOpenAIAutoResetCreditExtra(PlatformOpenAI, AccountTypeOAuth, true, map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey: true,
		})
		require.Error(t, err)

		_, err = normalizeOpenAIAutoResetCreditExtra(PlatformOpenAI, AccountTypeOAuth, false, map[string]any{
			OpenAIAutoResetCredit5hDisabledExtraKey: "true",
		})
		require.Error(t, err)

		_, err = normalizeOpenAIAutoResetCreditExtra(PlatformOpenAI, AccountTypeAPIKey, false, map[string]any{
			OpenAIAutoResetCredit5hDisabledExtraKey: true,
		})
		require.Error(t, err)

		disabledBoth, err := normalizeOpenAIAutoResetCreditExtra(PlatformOpenAI, AccountTypeOAuth, false, map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey:    false,
			OpenAIAutoResetCredit5hDisabledExtraKey: true,
			OpenAIAutoResetCredit7dDisabledExtraKey: true,
		})
		require.NoError(t, err)
		require.Empty(t, stripOpenAIAutoResetCreditManagedExtra(disabledBoth, true))
	})
}

func TestShouldAutoPauseOpenAIAccountByQuota_AutoResetCreditStates(t *testing.T) {
	now := time.Now().UTC()
	baseExtra := map[string]any{
		OpenAIAutoResetCreditEnabledExtraKey:     true,
		OpenAIAutoResetCredit5hThresholdExtraKey: 1.0,
		OpenAIAutoResetCredit7dThresholdExtraKey: 1.0,
		"auto_pause_7d_threshold":                0.8,
		"auto_pause_5h_disabled":                 true,
		"codex_7d_used_percent":                  90.0,
		"codex_usage_updated_at":                 now.Format(time.RFC3339),
		"codex_7d_reset_at":                      now.Add(time.Hour).Format(time.RFC3339),
	}

	t.Run("卡状态未知时暂停并触发异步查询", func(t *testing.T) {
		account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: cloneOpenAIAutoResetExtra(baseExtra)}
		paused, decision := shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
		require.True(t, paused)
		require.Equal(t, "quota_auto_reset_credit_check_7d", decision.reason)
	})

	t.Run("明确有卡时允许继续到用卡阈值", func(t *testing.T) {
		extra := cloneOpenAIAutoResetExtra(baseExtra)
		extra[OpenAIAutoResetCreditStateExtraKey] = OpenAIAutoResetCreditState{
			Status: OpenAIAutoResetStatusAvailable, AvailableCount: 1, CheckedAt: now.Format(time.RFC3339),
		}
		account := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: extra}
		paused, _ := shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
		require.False(t, paused)
	})

	t.Run("达到用卡阈值后即使有卡也退出调度", func(t *testing.T) {
		extra := cloneOpenAIAutoResetExtra(baseExtra)
		extra["codex_7d_used_percent"] = 100.0
		extra[OpenAIAutoResetCreditStateExtraKey] = OpenAIAutoResetCreditState{
			Status: OpenAIAutoResetStatusAvailable, AvailableCount: 1, CheckedAt: now.Format(time.RFC3339),
		}
		account := &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: extra}
		paused, decision := shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
		require.True(t, paused)
		require.Equal(t, "quota_auto_reset_pending_7d", decision.reason)
	})

	t.Run("只选7d时5h满额不触发自动用卡", func(t *testing.T) {
		extra := cloneOpenAIAutoResetExtra(baseExtra)
		extra[OpenAIAutoResetCredit5hDisabledExtraKey] = true
		extra["auto_pause_5h_disabled"] = true
		extra["codex_5h_used_percent"] = 100.0
		extra[OpenAIAutoResetCreditStateExtraKey] = OpenAIAutoResetCreditState{
			Status: OpenAIAutoResetStatusAvailable, AvailableCount: 1, CheckedAt: now.Format(time.RFC3339),
		}
		account := &Account{ID: 5, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: extra}
		paused, decision := shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
		require.False(t, paused)
		require.Empty(t, decision.reason)
	})

	t.Run("只选7d且双窗都达普通暂停阈值时仍保留5h普通暂停", func(t *testing.T) {
		extra := cloneOpenAIAutoResetExtra(baseExtra)
		extra[OpenAIAutoResetCredit5hDisabledExtraKey] = true
		// Fork baseExtra 以 7d 为中心并关闭了 5h 普通暂停，这里显式重新开启。
		extra["auto_pause_5h_disabled"] = false
		extra["auto_pause_5h_threshold"] = 0.8
		extra["codex_5h_reset_at"] = now.Add(time.Hour).Format(time.RFC3339)
		extra["auto_pause_7d_disabled"] = false
		extra["auto_pause_7d_threshold"] = 0.8
		extra["codex_5h_used_percent"] = 95.0
		extra["codex_7d_used_percent"] = 85.0
		extra["codex_7d_reset_at"] = now.Add(24 * time.Hour).Format(time.RFC3339)
		extra[OpenAIAutoResetCreditStateExtraKey] = OpenAIAutoResetCreditState{
			Status: OpenAIAutoResetStatusAvailable, AvailableCount: 1, CheckedAt: now.Format(time.RFC3339),
		}
		account := &Account{ID: 6, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: extra}
		paused, decision := shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
		require.True(t, paused)
		require.Equal(t, "5h", decision.window)
		require.Empty(t, decision.reason)
	})

	t.Run("7d条件关闭时7d达普通暂停阈值只做普通暂停", func(t *testing.T) {
		// Fork 策略：5h 永不用卡且 5h 普通暂停优先，因此这里让 5h 低于暂停阈值，
		// 只验证关闭 7d 条件后 7d 暂停不再进入用卡检查。
		extra := cloneOpenAIAutoResetExtra(baseExtra)
		extra[OpenAIAutoResetCredit7dDisabledExtraKey] = true
		extra["auto_pause_5h_threshold"] = 0.8
		extra["auto_pause_7d_disabled"] = false
		extra["auto_pause_7d_threshold"] = 0.8
		extra["codex_5h_used_percent"] = 70.0
		extra["codex_7d_used_percent"] = 95.0
		extra["codex_7d_reset_at"] = now.Add(24 * time.Hour).Format(time.RFC3339)
		extra[OpenAIAutoResetCreditStateExtraKey] = OpenAIAutoResetCreditState{
			Status: OpenAIAutoResetStatusAvailable, AvailableCount: 1, CheckedAt: now.Format(time.RFC3339),
		}
		account := &Account{ID: 7, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: extra}
		paused, decision := shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
		require.True(t, paused)
		require.Equal(t, "7d", decision.window)
		require.Empty(t, decision.reason)
	})

	t.Run("只选7d且5h与7d均满额时按7d触发自动用卡", func(t *testing.T) {
		extra := cloneOpenAIAutoResetExtra(baseExtra)
		extra[OpenAIAutoResetCredit5hDisabledExtraKey] = true
		extra["auto_pause_5h_threshold"] = 0.8
		extra["auto_pause_7d_disabled"] = false
		extra["auto_pause_7d_threshold"] = 0.8
		extra["codex_5h_used_percent"] = 100.0
		extra["codex_7d_used_percent"] = 100.0
		extra["codex_7d_reset_at"] = now.Add(24 * time.Hour).Format(time.RFC3339)
		account := &Account{ID: 8, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: extra}
		paused, decision := shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
		require.True(t, paused)
		require.Equal(t, "7d", decision.window)
		require.Equal(t, "quota_auto_reset_pending_7d", decision.reason)
	})

	t.Run("自然窗口重置后清除动态阻塞", func(t *testing.T) {
		extra := cloneOpenAIAutoResetExtra(baseExtra)
		extra["codex_7d_used_percent"] = 100.0
		extra["codex_7d_reset_at"] = now.Add(-time.Second).Format(time.RFC3339)
		extra[OpenAIAutoResetCreditStateExtraKey] = OpenAIAutoResetCreditState{
			Status: OpenAIAutoResetStatusFailed, TriggerWindow: "5h", ErrorCode: "RESET_FAILED",
		}
		account := &Account{ID: 4, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: extra}
		paused, _ := shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
		require.False(t, paused)
	})
}

func TestNotifyOpenAIAutoResetFromScheduler_CoolsDownPerAccount(t *testing.T) {
	svc := &OpenAIQuotaAutoResetService{ctx: context.Background(), queue: make(chan int64, 8)}
	setOpenAIAutoResetNotifier(svc)
	t.Cleanup(func() { clearOpenAIAutoResetNotifier(svc) })

	const accountA, accountB int64 = 9_900_001, 9_900_002
	t.Cleanup(func() {
		openAIAutoResetSchedulerNotifiedAt.Delete(accountA)
		openAIAutoResetSchedulerNotifiedAt.Delete(accountB)
	})
	drain := func() []int64 {
		var got []int64
		for {
			select {
			case id := <-svc.queue:
				svc.pending.Delete(id)
				got = append(got, id)
			default:
				return got
			}
		}
	}

	base := time.Now()
	require.True(t, notifyOpenAIAutoResetFromSchedulerAt(accountA, base))
	require.Equal(t, []int64{accountA}, drain())

	require.False(t, notifyOpenAIAutoResetFromSchedulerAt(accountA, base.Add(10*time.Second)), "冷却期内同一账号不重复通知")
	require.Empty(t, drain())

	require.True(t, notifyOpenAIAutoResetFromSchedulerAt(accountB, base.Add(10*time.Second)), "冷却按账号独立")
	require.Equal(t, []int64{accountB}, drain())

	require.True(t, notifyOpenAIAutoResetFromSchedulerAt(accountA, base.Add(openAIAutoResetSchedulerNotifyCooldown)))
	require.Equal(t, []int64{accountA}, drain())
}

func TestSelectOpenAIAutoResetCandidate_FailsClosed(t *testing.T) {
	candidates := []openAIAutoResetCreditCandidate{
		{ID: "later", ExpiresAt: "2026-09-02T00:00:00Z"},
		{ID: "earlier", ExpiresAt: "2026-09-01T00:00:00Z"},
	}
	selected, err := selectOpenAIAutoResetCandidate(candidates, 2, nil, "cycle-a")
	require.NoError(t, err)
	require.Equal(t, "earlier", selected.ID)

	_, err = selectOpenAIAutoResetCandidate([]openAIAutoResetCreditCandidate{
		{ExpiresAt: "2026-09-01T00:00:00Z"},
	}, 1, nil, "cycle-a")
	require.Error(t, err)

	_, err = selectOpenAIAutoResetCandidate(candidates, 2, &OpenAIAutoResetCreditState{
		AttemptCycleHash: "cycle-a", AttemptCreditHash: shortOpenAIAutoResetHash("missing"),
	}, "cycle-a")
	require.Error(t, err, "模糊结果后原卡消失时不得切换下一张卡")
}

func TestOpenAIQuotaAutoResetService_AssessesIndependentWindows(t *testing.T) {
	service := &OpenAIQuotaAutoResetService{}
	account := &Account{Extra: map[string]any{
		"auto_pause_5h_disabled": true,
		"auto_pause_7d_disabled": true,
	}}
	config := OpenAIAutoResetCreditConfig{Enabled: true, Threshold5h: 0.8, Threshold7d: 0.9}
	tests := []struct {
		name       string
		fiveHour   float64
		sevenDay   float64
		wantWindow string
	}{
		{name: "5h", fiveHour: 0.8, sevenDay: 0.2, wantWindow: ""},
		{name: "7d", fiveHour: 0.2, sevenDay: 0.9, wantWindow: "7d"},
		{name: "同时触发", fiveHour: 0.95, sevenDay: 0.95, wantWindow: "7d"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assessment := service.buildAssessment(account, config, test.fiveHour, test.sevenDay)
			require.Equal(t, test.wantWindow != "", assessment.resetReached)
			require.Equal(t, test.wantWindow, assessment.triggerWindow)
		})
	}

	config.Disabled5h = true
	assessment := service.buildAssessment(account, config, 1.0, 0.5)
	require.False(t, assessment.resetReached)
	assessment = service.buildAssessment(account, config, 1.0, 0.9)
	require.True(t, assessment.resetReached)
	require.Equal(t, "7d", assessment.triggerWindow)

	pauseAccount := &Account{Extra: map[string]any{
		"auto_pause_5h_threshold": 0.8,
		"auto_pause_7d_threshold": 0.8,
	}}
	pauseAssessment := service.buildAssessment(pauseAccount, config, 0.9, 0.2)
	require.False(t, pauseAssessment.resetReached)
	require.False(t, pauseAssessment.pauseReached)
	require.Empty(t, pauseAssessment.triggerWindow)
}

type autoResetTestAccountRepo struct {
	AccountRepository
	mu      sync.Mutex
	account *Account
	// casHook, when set, runs once just before the next compare-and-swap is
	// evaluated, simulating another worker's write landing first.
	casHook  func()
	casCalls int
}

func (r *autoResetTestAccountRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	copy := *r.account
	copy.Extra = cloneOpenAIAutoResetExtra(r.account.Extra)
	return &copy, nil
}

func (r *autoResetTestAccountRepo) GetByIDs(ctx context.Context, ids []int64) ([]*Account, error) {
	out := make([]*Account, 0, len(ids))
	for _, id := range ids {
		if r.account != nil && r.account.ID == id {
			acc, err := r.GetByID(ctx, id)
			if err != nil {
				return nil, err
			}
			out = append(out, acc)
		}
	}
	return out, nil
}

func (r *autoResetTestAccountRepo) Update(_ context.Context, account *Account) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	copied := *account
	copied.Extra = cloneOpenAIAutoResetExtra(account.Extra)
	r.account = &copied
	return nil
}

func (r *autoResetTestAccountRepo) ListShadowsByParent(_ context.Context, _ int64) ([]*Account, error) {
	return nil, nil
}

func (r *autoResetTestAccountRepo) UpdateExtra(ctx context.Context, id int64, updates map[string]any) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.account.Extra == nil {
		r.account.Extra = make(map[string]any)
	}
	for key, value := range updates {
		r.account.Extra[key] = value
	}
	return nil
}

type autoResetTestQuota struct {
	usage        *OpenAIQuotaUsage
	resetCalls   atomic.Int32
	resetEntered chan struct{}
	releaseReset chan struct{}
	enterOnce    sync.Once
	mu           sync.Mutex
	resetArgs    [][2]string
	failFirst    bool
	queryCalls   atomic.Int32
	queryErr     error
	onQueryUsage func()
}

func (q *autoResetTestQuota) QueryUsage(context.Context, int64) (*OpenAIQuotaUsage, error) {
	q.queryCalls.Add(1)
	if q.onQueryUsage != nil {
		q.onQueryUsage()
	}
	if q.queryErr != nil {
		return nil, q.queryErr
	}
	copy := *q.usage
	return &copy, nil
}

func (q *autoResetTestQuota) CacheResetCreditsSnapshot(context.Context, int64, *OpenAIRateLimitResetCredits) error {
	return nil
}

func (q *autoResetTestQuota) CachePostResetSnapshot(context.Context, int64, *OpenAIQuotaUsage) error {
	return nil
}

func (q *autoResetTestQuota) ResetCreditTargeted(_ context.Context, _ int64, creditID, redeemRequestID string) (*OpenAIQuotaResetResult, error) {
	if creditID == "" || redeemRequestID == "" {
		panic("targeted reset identifiers must be present")
	}
	call := q.resetCalls.Add(1)
	q.mu.Lock()
	q.resetArgs = append(q.resetArgs, [2]string{creditID, redeemRequestID})
	q.mu.Unlock()
	if q.failFirst && call == 1 {
		return nil, context.DeadlineExceeded
	}
	if q.resetEntered != nil {
		q.enterOnce.Do(func() { close(q.resetEntered) })
	}
	if q.releaseReset != nil {
		<-q.releaseReset
	}
	return &OpenAIQuotaResetResult{Code: "ok", WindowsReset: 2}, nil
}

type autoResetTestRecoverer struct{}

func (autoResetTestRecoverer) RecoverAccountState(context.Context, int64, AccountRecoveryOptions) (*SuccessfulTestRecoveryResult, error) {
	return &SuccessfulTestRecoveryResult{ClearedRateLimit: true}, nil
}

func TestOpenAIQuotaAutoResetService_ConcurrentInstancesConsumeOnce(t *testing.T) {
	now := time.Now().UTC()
	account := &Account{
		ID: 99, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true,
		Extra: map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey:     true,
			OpenAIAutoResetCredit5hThresholdExtraKey: 1.0,
			OpenAIAutoResetCredit7dThresholdExtraKey: 1.0,
			"codex_7d_used_percent":                  100.0,
			"codex_usage_updated_at":                 now.Format(time.RFC3339),
			"codex_7d_reset_at":                      now.Add(time.Hour).Format(time.RFC3339),
		},
	}
	repo := &autoResetTestAccountRepo{account: account}
	usage := &OpenAIQuotaUsage{
		FetchedAt: now.Unix(),
		RateLimit: &OpenAIRateLimit{
			PrimaryWindow:   &OpenAIRateLimitWindow{UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAfterSeconds: 3600, ResetAt: now.Add(time.Hour).Unix()},
			SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAfterSeconds: 86400, ResetAt: now.Add(24 * time.Hour).Unix()},
		},
		RateLimitResetCredits: &OpenAIRateLimitResetCredits{
			AvailableCount: 1,
			Credits:        []OpenAIRateLimitResetCreditDetail{{ExpiresAt: now.Add(48 * time.Hour).Format(time.RFC3339)}},
		},
		autoResetCandidates: []openAIAutoResetCreditCandidate{{ID: "credit-sensitive-id", ExpiresAt: now.Add(48 * time.Hour).Format(time.RFC3339)}},
	}
	quota := &autoResetTestQuota{usage: usage, resetEntered: make(chan struct{}), releaseReset: make(chan struct{})}
	idempotencyRepo := newInMemoryIdempotencyRepo()
	config := DefaultIdempotencyConfig()
	config.ObserveOnly = false
	config.ProcessingTimeout = time.Second
	serviceA := NewOpenAIQuotaAutoResetService(repo, quota, autoResetTestRecoverer{}, NewIdempotencyCoordinator(idempotencyRepo, config), nil, nil, nil)
	serviceB := NewOpenAIQuotaAutoResetService(repo, quota, autoResetTestRecoverer{}, NewIdempotencyCoordinator(idempotencyRepo, config), nil, nil, nil)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = serviceA.evaluateAccount(context.Background(), account.ID)
	}()
	<-quota.resetEntered
	go func() {
		defer wg.Done()
		_ = serviceB.evaluateAccount(context.Background(), account.ID)
	}()
	time.Sleep(50 * time.Millisecond)
	close(quota.releaseReset)
	wg.Wait()

	require.Equal(t, int32(1), quota.resetCalls.Load())
	repo.mu.Lock()
	state := openAIAutoResetStateFromExtra(repo.account.Extra)
	repo.mu.Unlock()
	require.NotNil(t, state)
	require.Equal(t, OpenAIAutoResetStatusSuccess, state.Status)
	encodedState, err := json.Marshal(state)
	require.NoError(t, err)
	require.NotContains(t, string(encodedState), "credit-sensitive-id")
}

func TestOpenAIQuotaAutoResetService_TimeoutRetryReusesRequestBody(t *testing.T) {
	now := time.Now().UTC()
	account := &Account{
		ID: 100, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true,
		Extra: map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey:     true,
			OpenAIAutoResetCredit5hThresholdExtraKey: 1.0,
			OpenAIAutoResetCredit7dThresholdExtraKey: 1.0,
			"codex_7d_used_percent":                  100.0,
			"codex_usage_updated_at":                 now.Format(time.RFC3339),
			"codex_7d_reset_at":                      now.Add(time.Hour).Format(time.RFC3339),
		},
	}
	repo := &autoResetTestAccountRepo{account: account}
	expiresAt := now.Add(48 * time.Hour).Format(time.RFC3339)
	quota := &autoResetTestQuota{
		failFirst: true,
		usage: &OpenAIQuotaUsage{
			FetchedAt: now.Unix(),
			RateLimit: &OpenAIRateLimit{
				PrimaryWindow: &OpenAIRateLimitWindow{UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAfterSeconds: 3600, ResetAt: now.Add(time.Hour).Unix()},
			},
			RateLimitResetCredits: &OpenAIRateLimitResetCredits{
				AvailableCount: 1,
				Credits:        []OpenAIRateLimitResetCreditDetail{{ExpiresAt: expiresAt}},
			},
			autoResetCandidates: []openAIAutoResetCreditCandidate{{ID: "retry-credit", ExpiresAt: expiresAt}},
		},
	}
	idempotencyConfig := DefaultIdempotencyConfig()
	idempotencyConfig.ObserveOnly = false
	idempotencyConfig.FailedRetryBackoff = 0
	service := NewOpenAIQuotaAutoResetService(
		repo,
		quota,
		autoResetTestRecoverer{},
		NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), idempotencyConfig),
		nil, nil, nil,
	)

	require.Error(t, service.evaluateAccount(context.Background(), account.ID))
	require.NoError(t, service.evaluateAccount(context.Background(), account.ID))
	require.Equal(t, int32(1), quota.resetCalls.Load(), "cooldown must suppress immediate retry")
	state := repo.stateForTest()
	state.RetryAfter = time.Now().Add(-time.Second).Format(time.RFC3339Nano)
	repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, state)
	require.NoError(t, service.evaluateAccount(context.Background(), account.ID))
	quota.mu.Lock()
	args := append([][2]string(nil), quota.resetArgs...)
	quota.mu.Unlock()
	require.Len(t, args, 2)
	require.Equal(t, args[0], args[1], "超时重试必须复用相同 credit_id 与 redeem_request_id")
}

// newResetThresholdTestFixture 构造一个 7d 用量已过用卡阈值、处于停调中的账号。
func newResetThresholdTestFixture(t *testing.T, state *OpenAIAutoResetCreditState, availableCredits int) (*OpenAIQuotaAutoResetService, *autoResetTestAccountRepo, *autoResetTestQuota) {
	t.Helper()
	now := time.Now().UTC()
	extra := map[string]any{
		OpenAIAutoResetCreditEnabledExtraKey:     true,
		OpenAIAutoResetCredit5hThresholdExtraKey: 0.95,
		OpenAIAutoResetCredit7dThresholdExtraKey: 0.95,
		"codex_7d_used_percent":                  99.0,
		"codex_usage_updated_at":                 now.Format(time.RFC3339),
		"codex_7d_reset_at":                      now.Add(48 * time.Hour).Format(time.RFC3339),
	}
	if state != nil {
		extra[OpenAIAutoResetCreditStateExtraKey] = state
	}
	account := &Account{ID: 501, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Extra: extra}
	repo := &autoResetTestAccountRepo{account: account}
	quota := &autoResetTestQuota{usage: &OpenAIQuotaUsage{
		FetchedAt: now.Unix(),
		RateLimit: &OpenAIRateLimit{
			SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 99, LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAfterSeconds: 48 * 3600, ResetAt: now.Add(48 * time.Hour).Unix()},
		},
		RateLimitResetCredits: &OpenAIRateLimitResetCredits{AvailableCount: availableCredits},
	}}
	idempotencyConfig := DefaultIdempotencyConfig()
	idempotencyConfig.ObserveOnly = false
	service := NewOpenAIQuotaAutoResetService(repo, quota, autoResetTestRecoverer{},
		NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), idempotencyConfig), nil, nil, nil)
	return service, repo, quota
}

// CompareAndSwapExtraKey mirrors the repository's conditional JSONB update under
// the mutex: canonical JSON equality, nil expected matching a missing key or null.
func (r *autoResetTestAccountRepo) CompareAndSwapExtraKey(ctx context.Context, id int64, key string, expected, next any) (bool, error) {
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.casHook != nil {
		hook := r.casHook
		r.casHook = nil
		r.mu.Unlock()
		hook()
		r.mu.Lock()
	}
	if r.account == nil || r.account.ID != id {
		return false, nil
	}
	current, err := canonicalAutoResetTestJSON(r.account.Extra[key])
	if err != nil {
		return false, err
	}
	if expected == nil {
		if current != nil {
			return false, nil
		}
	} else {
		want, err := canonicalAutoResetTestJSON(expected)
		if err != nil {
			return false, err
		}
		if !reflect.DeepEqual(current, want) {
			return false, nil
		}
	}
	stored, err := canonicalAutoResetTestJSON(next)
	if err != nil {
		return false, err
	}
	if r.account.Extra == nil {
		r.account.Extra = make(map[string]any)
	}
	r.account.Extra[key] = stored
	r.casCalls++
	return true, nil
}

func canonicalAutoResetTestJSON(value any) (any, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}

func (r *autoResetTestAccountRepo) setExtraForTest(key string, value any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.account.Extra[key] = value
}

func (r *autoResetTestAccountRepo) stateForTest() *OpenAIAutoResetCreditState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return openAIAutoResetStateFromExtra(r.account.Extra)
}

func TestAutoResetCreditRequiresExplicitBooleanOptIn(t *testing.T) {
	for _, enabled := range []any{nil, false, "true", "1", 1, float64(1), json.Number("1"), true} {
		svc, repo, quota := newResetThresholdTestFixture(t, nil, 1)
		quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "credit", ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339)}}
		repo.setExtraForTest(OpenAIAutoResetCreditEnabledExtraKey, enabled)
		require.NoError(t, svc.evaluateAccount(t.Context(), 501))
		if enabled == true {
			require.EqualValues(t, 1, quota.resetCalls.Load())
		} else {
			require.Zero(t, quota.resetCalls.Load(), "UI shows auto-reset off for %T(%v)", enabled, enabled)
		}
	}
}

func TestOpenAIQuotaAutoResetService_ResetThresholdSkipsRequeryWhileNoCreditIsFresh(t *testing.T) {
	now := time.Now().UTC()
	service, repo, quota := newResetThresholdTestFixture(t, &OpenAIAutoResetCreditState{
		Status: OpenAIAutoResetStatusNoCredit, TriggerWindow: "7d", CheckedAt: now.Format(time.RFC3339), ErrorCode: "NO_RESET_CREDIT",
	}, 0)

	for i := 0; i < 3; i++ {
		require.NoError(t, service.evaluateAccount(context.Background(), 501))
	}
	require.Zero(t, quota.queryCalls.Load(), "10 分钟内已确认无卡，调度通知不应再触发上游查询")

	stale := now.Add(-openAIAutoResetSnapshotTTL - time.Minute).Format(time.RFC3339)
	repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, &OpenAIAutoResetCreditState{
		Status: OpenAIAutoResetStatusNoCredit, TriggerWindow: "7d", CheckedAt: stale, ErrorCode: "NO_RESET_CREDIT",
	})
	repo.setExtraForTest("codex_usage_updated_at", stale)
	require.NoError(t, service.evaluateAccount(context.Background(), 501))
	require.Equal(t, int32(1), quota.queryCalls.Load(), "无卡结论过期后应重新查询，以便发现新发放的卡")
	require.Equal(t, OpenAIAutoResetStatusNoCredit, repo.stateForTest().Status)
}

func TestOpenAIQuotaAutoResetService_ResetThresholdStillQueriesWhenCreditAvailable(t *testing.T) {
	now := time.Now().UTC()
	service, _, quota := newResetThresholdTestFixture(t, &OpenAIAutoResetCreditState{
		Status: OpenAIAutoResetStatusAvailable, AvailableCount: 1, TriggerWindow: "7d", CheckedAt: now.Format(time.RFC3339),
	}, 0)

	require.NoError(t, service.evaluateAccount(context.Background(), 501))
	require.Equal(t, int32(1), quota.queryCalls.Load(), "有卡时到达用卡阈值必须立即查询并进入用卡流程")
}

func TestOpenAIQuotaAutoResetService_QueryFailureBacksOffBeforeRetry(t *testing.T) {
	service, repo, quota := newResetThresholdTestFixture(t, nil, 0)
	quota.queryErr = errors.New("upstream EOF")

	require.Error(t, service.evaluateAccount(context.Background(), 501))
	require.Equal(t, int32(1), quota.queryCalls.Load())
	state := repo.stateForTest()
	require.Equal(t, OpenAIAutoResetStatusFailed, state.Status)
	require.Equal(t, "RESET_CREDIT_QUERY_FAILED", state.ErrorCode)

	for i := 0; i < 3; i++ {
		require.NoError(t, service.evaluateAccount(context.Background(), 501))
	}
	require.Equal(t, int32(1), quota.queryCalls.Load(), "查询失败后一分钟内不应重复打上游")

	state.LastResultAt = time.Now().UTC().Add(-openAIAutoResetQueryFailureRetryAfter - time.Second).Format(time.RFC3339)
	repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, state)
	quota.queryErr = nil
	require.NoError(t, service.evaluateAccount(context.Background(), 501))
	require.Equal(t, int32(2), quota.queryCalls.Load(), "重试间隔过后应恢复查询")
	require.Equal(t, OpenAIAutoResetStatusNoCredit, repo.stateForTest().Status)
}

type autoResetTrackingRecoverer struct {
	calls               atomic.Int32
	quotaRateLimitClear atomic.Int32
	quotaClearErr       error
}

func (r *autoResetTrackingRecoverer) RecoverAccountState(context.Context, int64, AccountRecoveryOptions) (*SuccessfulTestRecoveryResult, error) {
	r.calls.Add(1)
	return &SuccessfulTestRecoveryResult{ClearedRateLimit: true}, nil
}

func (r *autoResetTrackingRecoverer) ClearObservedOpenAIQuotaRateLimit(context.Context, *Account) error {
	r.quotaRateLimitClear.Add(1)
	return r.quotaClearErr
}

func TestOpenAIQuotaAutoResetService_RejectsUnknownOutcomeAndRecoversTimeout429(t *testing.T) {
	now := time.Now().UTC()
	rateLimitedAt := now.Add(-5 * time.Minute)
	svc, repo, quota := newResetThresholdTestFixture(t, nil, 1)
	quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "credit-1", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)}}
	svc.quota = &reservationOutcomeQuota{autoResetTestQuota: quota, outcome: "unexpected_code"}
	recoverer := &autoResetTrackingRecoverer{quotaClearErr: errors.New("db unavailable")}
	svc.recoverer = recoverer

	err := svc.evaluateAccount(context.Background(), 501)
	require.Error(t, err)
	require.Zero(t, recoverer.calls.Load())
	require.Zero(t, recoverer.quotaRateLimitClear.Load())
	require.Equal(t, OpenAIAutoResetStatusFailed, repo.stateForTest().Status)

	repo.mu.Lock()
	repo.account.RateLimitedAt = &rateLimitedAt
	repo.account.Extra[OpenAIAutoResetCreditStateExtraKey] = &OpenAIAutoResetCreditState{
		Status:    OpenAIAutoResetStatusResetting,
		CheckedAt: now.Add(-time.Hour).Format(time.RFC3339),
	}
	repo.mu.Unlock()
	quota.usage.RateLimit.Allowed = true
	quota.usage.RateLimit.LimitReached = false
	quota.usage.RateLimit.SecondaryWindow.UsedPercent = 0
	quota.usage.RateLimitResetCredits.AvailableCount = 0
	quota.usage.autoResetCandidates = nil
	svc.quota = quota

	// Missing or empty zero-horizon windows must NOT confirm schedulability.
	savedPrimary := quota.usage.RateLimit.PrimaryWindow
	savedSecondary := quota.usage.RateLimit.SecondaryWindow
	quota.usage.RateLimit.PrimaryWindow = nil
	quota.usage.RateLimit.SecondaryWindow = nil
	require.False(t, openAIUsageConfirmsSchedulable(quota.usage, false, now))
	quota.usage.RateLimit.SecondaryWindow = &OpenAIRateLimitWindow{}
	require.False(t, openAIUsageConfirmsSchedulable(quota.usage, false, now))
	quota.usage.RateLimit.PrimaryWindow = savedPrimary
	quota.usage.RateLimit.SecondaryWindow = savedSecondary

	// Transient recovery failure keeps AttemptUnconfirmed and TriggerWindow intact during 1m backoff.
	repo.mu.Lock()
	repo.account.Extra[OpenAIAutoResetCreditStateExtraKey] = &OpenAIAutoResetCreditState{
		Status:            OpenAIAutoResetStatusResetting,
		TriggerWindow:     "7d",
		AttemptCreditHash: "hash-credit-1",
		CheckedAt:         now.Add(-time.Hour).Format(time.RFC3339),
	}
	repo.mu.Unlock()
	err = svc.evaluateAccount(context.Background(), 501)
	require.ErrorContains(t, err, "db unavailable")
	require.Equal(t, int32(1), recoverer.quotaRateLimitClear.Load())
	failedState := repo.stateForTest()
	require.Equal(t, OpenAIAutoResetStatusFailed, failedState.Status)
	require.Equal(t, OpenAIQuotaResetWarningAccountRecoveryFailed, failedState.ErrorCode)
	require.True(t, failedState.AttemptUnconfirmed)
	require.Equal(t, "hash-credit-1", failedState.AttemptCreditHash)

	// Hot notification during active backoff when !pauseReached must NOT overwrite StatusFailed.
	repo.mu.Lock()
	repo.account.Extra["codex_7d_used_percent"] = 0.0
	repo.account.Extra["codex_usage_updated_at"] = now.Add(-time.Hour).Format(time.RFC3339)
	repo.mu.Unlock()
	require.NoError(t, svc.evaluateAccount(context.Background(), 501))
	require.Equal(t, OpenAIAutoResetStatusFailed, repo.stateForTest().Status)
	require.True(t, repo.stateForTest().AttemptUnconfirmed)

	// Next cycle after backoff succeeds and clears 429 once.
	recoverer.quotaClearErr = nil
	repo.mu.Lock()
	failedState.LastResultAt = now.Add(-2 * time.Minute).Format(time.RFC3339)
	repo.account.Extra[OpenAIAutoResetCreditStateExtraKey] = failedState
	repo.mu.Unlock()
	require.NoError(t, svc.evaluateAccount(context.Background(), 501))
	require.Zero(t, recoverer.calls.Load(), "must not run broad RecoverAccountState")
	require.Equal(t, int32(2), recoverer.quotaRateLimitClear.Load())
	require.Equal(t, OpenAIAutoResetStatusNoCredit, repo.stateForTest().Status)
	require.False(t, repo.stateForTest().AttemptUnconfirmed)

	// Settled StatusSuccess -> transient QueryUsage failure -> QueryUsage success must NOT re-arm recovery.
	for _, settled := range []string{OpenAIAutoResetStatusSuccess, OpenAIAutoResetStatusNoCredit} {
		repo.mu.Lock()
		repo.account.Extra[OpenAIAutoResetCreditStateExtraKey] = &OpenAIAutoResetCreditState{
			Status:            settled,
			AttemptCreditHash: "hash-credit-1",
			CheckedAt:         now.Add(-time.Hour).Format(time.RFC3339),
		}
		repo.account.Extra["codex_usage_updated_at"] = now.Add(-time.Hour).Format(time.RFC3339)
		repo.mu.Unlock()
		quota.queryErr = errors.New("temporary query failure")
		require.Error(t, svc.evaluateAccount(context.Background(), 501))
		require.Equal(t, OpenAIAutoResetStatusFailed, repo.stateForTest().Status)
		require.False(t, repo.stateForTest().AttemptUnconfirmed)

		quota.queryErr = nil
		s := repo.stateForTest()
		s.LastResultAt = now.Add(-2 * time.Minute).Format(time.RFC3339)
		repo.mu.Lock()
		repo.account.Extra[OpenAIAutoResetCreditStateExtraKey] = s
		repo.mu.Unlock()
		require.NoError(t, svc.evaluateAccount(context.Background(), 501))
		require.Zero(t, recoverer.calls.Load())
		require.Equal(t, int32(2), recoverer.quotaRateLimitClear.Load())
	}
}

type openAIObservedClearRepoStub struct {
	AccountRepository
	calls   int
	cleared bool
	err     error
}

type openAIObservedBlockRecorder struct {
	cleared []int64
}

func (b *openAIObservedBlockRecorder) BlockAccountScheduling(*Account, time.Time, string) {}
func (b *openAIObservedBlockRecorder) ClearAccountSchedulingBlock(id int64) {
	b.cleared = append(b.cleared, id)
}

func (r *openAIObservedClearRepoStub) ClearRateLimit(context.Context, int64) error {
	panic("ClearRateLimit must not be called by ClearObservedOpenAIQuotaRateLimit")
}

func (r *openAIObservedClearRepoStub) ClearTempUnschedulable(context.Context, int64) error {
	panic("ClearTempUnschedulable must not be called by ClearObservedOpenAIQuotaRateLimit")
}

func (r *openAIObservedClearRepoStub) ClearModelRateLimits(context.Context, int64) error {
	panic("ClearModelRateLimits must not be called by ClearObservedOpenAIQuotaRateLimit")
}

func (r *openAIObservedClearRepoStub) ClearError(context.Context, int64) error {
	panic("ClearError must not be called by ClearObservedOpenAIQuotaRateLimit")
}

func (r *openAIObservedClearRepoStub) ClearOpenAIRateLimitIfObserved(_ context.Context, _ int64, _, _ *time.Time) (bool, error) {
	r.calls++
	return r.cleared, r.err
}

func TestClearObservedOpenAIQuotaRateLimit_PreservesNonQuotaRuntimeState(t *testing.T) {
	now := time.Now().UTC()
	limitedAt := now.Add(-5 * time.Minute)
	resetAt := now.Add(time.Hour)
	overloadUntil := now.Add(30 * time.Minute)
	tempUnschedUntil := now.Add(20 * time.Minute)

	repo := &openAIObservedClearRepoStub{cleared: true}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	blocker := &openAIObservedBlockRecorder{}
	svc.runtimeBlocker = blocker

	account := &Account{
		ID:                     88,
		Platform:               PlatformOpenAI,
		Status:                 StatusActive,
		RateLimitedAt:          &limitedAt,
		RateLimitResetAt:       &resetAt,
		OverloadUntil:          &overloadUntil,
		TempUnschedulableUntil: &tempUnschedUntil,
		Extra:                  map[string]any{modelRateLimitsKey: map[string]any{"image": map[string]any{"rate_limit_reset_at": resetAt.Format(time.RFC3339)}}},
	}

	require.NoError(t, svc.ClearObservedOpenAIQuotaRateLimit(context.Background(), account))
	require.Equal(t, 1, repo.calls)
	require.Equal(t, []int64{88}, blocker.cleared)
	require.NotNil(t, account.OverloadUntil)
	require.NotNil(t, account.TempUnschedulableUntil)

	// Rearmed 429 generation (repository returns false) must not notify scheduler.
	repo.cleared = false
	blocker.cleared = nil
	require.NoError(t, svc.ClearObservedOpenAIQuotaRateLimit(context.Background(), account))
	require.Equal(t, 2, repo.calls)
	require.Empty(t, blocker.cleared)

	// StatusError accounts must never be touched.
	account.Status = StatusError
	require.NoError(t, svc.ClearObservedOpenAIQuotaRateLimit(context.Background(), account))
	require.Equal(t, 2, repo.calls)
}

func TestOpenAIQuotaAutoResetAndSparkUpdatesFallbackToResetAt(t *testing.T) {
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	future := now.Add(3 * time.Hour)
	usage := &OpenAIQuotaUsage{
		RateLimit: &OpenAIRateLimit{
			PrimaryWindow: &OpenAIRateLimitWindow{
				UsedPercent: 80, LimitWindowSeconds: 604800, ResetAfterSeconds: 0, ResetAt: future.Unix(),
			},
		},
		AdditionalRateLimits: []OpenAIAdditionalRateLimit{{
			MeteredFeature: "codex_bengalfox",
			RateLimit: &OpenAIRateLimit{
				PrimaryWindow: &OpenAIRateLimitWindow{
					UsedPercent: 90, LimitWindowSeconds: 18000, ResetAfterSeconds: 0, ResetAt: future.Unix(),
				},
			},
		}},
	}
	overall := buildOpenAIAutoResetUsageUpdates(usage, now)
	require.Equal(t, int(3*time.Hour/time.Second), overall["codex_7d_reset_after_seconds"])
	spark := buildCodexSparkWindowExtraUpdates(usage, now)
	require.Equal(t, int(3*time.Hour/time.Second), spark["codex_5h_reset_after_seconds"])
}

type autoResetFailThirdGetRepo struct {
	*autoResetTestAccountRepo
	getCalls atomic.Int32
	failCall int32
}

func (r *autoResetFailThirdGetRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	if r.getCalls.Add(1) == r.failCall {
		return nil, errors.New("pre-consume get failed")
	}
	return r.autoResetTestAccountRepo.GetByID(ctx, id)
}

type autoResetSwitchableRecoverer struct {
	calls               atomic.Int32
	quotaRateLimitClear atomic.Int32
	recoverErr          error
	onRecover           func()
}

func (r *autoResetSwitchableRecoverer) RecoverAccountState(context.Context, int64, AccountRecoveryOptions) (*SuccessfulTestRecoveryResult, error) {
	r.calls.Add(1)
	if r.onRecover != nil {
		r.onRecover()
	}
	if r.recoverErr != nil {
		return nil, r.recoverErr
	}
	return &SuccessfulTestRecoveryResult{ClearedRateLimit: true}, nil
}

func (r *autoResetSwitchableRecoverer) ClearObservedOpenAIQuotaRateLimit(context.Context, *Account) error {
	r.quotaRateLimitClear.Add(1)
	return nil
}

func TestOpenAIQuotaAutoReset_ReplayOutcomeAndPreConsumeGuards(t *testing.T) {
	t.Run("pre-consume GetByID failure never persists resetting or arms 429 clear", func(t *testing.T) {
		now := time.Now().UTC()
		rateLimitedAt := now.Add(-5 * time.Minute)
		svc, baseRepo, quota := newResetThresholdTestFixture(t, nil, 1)
		quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "credit-1", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)}}
		baseRepo.mu.Lock()
		baseRepo.account.RateLimitedAt = &rateLimitedAt
		baseRepo.mu.Unlock()

		recoverer := &autoResetSwitchableRecoverer{}
		wrappedRepo := &autoResetFailThirdGetRepo{autoResetTestAccountRepo: baseRepo, failCall: 3}
		svc.accountRepo = wrappedRepo
		svc.recoverer = recoverer

		err := svc.evaluateAccount(context.Background(), 501)
		require.ErrorContains(t, err, "pre-consume get failed")
		require.Zero(t, quota.resetCalls.Load(), "ResetCreditTargeted must not be called")
		state := baseRepo.stateForTest()
		require.NotNil(t, state)
		require.Equal(t, OpenAIAutoResetStatusChecking, state.Status)
		require.False(t, state.AttemptUnconfirmed)

		// Next evaluation with below-threshold schedulable usage must NOT clear 429.
		svc.accountRepo = baseRepo
		quota.usage.RateLimit.Allowed = true
		quota.usage.RateLimit.LimitReached = false
		quota.usage.RateLimit.SecondaryWindow.UsedPercent = 0
		require.NoError(t, svc.evaluateAccount(context.Background(), 501))
		require.Zero(t, recoverer.calls.Load())
		require.Zero(t, recoverer.quotaRateLimitClear.Load())
	})

	t.Run("idempotency replay preserves unredacted outcome and persists after parent ctx cancel", func(t *testing.T) {
		now := time.Now().UTC()
		svc, repo, quota := newResetThresholdTestFixture(t, nil, 1)
		quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "credit-1", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)}}
		idempCfg := DefaultIdempotencyConfig()
		idempCfg.ObserveOnly = false
		idempCfg.FailedRetryBackoff = 0
		svc.idempotency = NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), idempCfg)

		recoverer := &autoResetSwitchableRecoverer{recoverErr: errors.New("recover failed once")}
		svc.recoverer = recoverer

		// First attempt consumes upstream ("ok") and fails during post-processing.
		err := svc.evaluateAccount(context.Background(), 501)
		require.ErrorContains(t, err, OpenAIQuotaResetWarningAccountRecoveryFailed)
		require.Equal(t, int32(1), quota.resetCalls.Load())
		require.Equal(t, OpenAIAutoResetStatusFailed, repo.stateForTest().Status)
		require.True(t, repo.stateForTest().AttemptUnconfirmed)

		// Clear RetryAfter, allow recovery to succeed, and cancel outer ctx during post-processing.
		recoverer.recoverErr = nil
		evalCtx, cancelEval := context.WithCancel(context.Background())
		recoverer.onRecover = cancelEval
		state := repo.stateForTest()
		state.RetryAfter = now.Add(-time.Second).Format(time.RFC3339Nano)
		state.LastResultAt = now.Add(-2 * time.Minute).Format(time.RFC3339)
		repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, state)

		require.NoError(t, svc.evaluateAccount(evalCtx, 501))
		require.Equal(t, int32(1), quota.resetCalls.Load(), "replay must reuse stored outcome without second consume")
		finalState := repo.stateForTest()
		require.Equal(t, OpenAIAutoResetStatusSuccess, finalState.Status)
		require.False(t, finalState.AttemptUnconfirmed)
	})

	t.Run("real OpenAIQuotaService pre-POST client error keeps AttemptUnconfirmed false", func(t *testing.T) {
		now := time.Now().UTC()
		rateLimitedAt := now.Add(-5 * time.Minute)
		svc, repo, quota := newResetThresholdTestFixture(t, nil, 1)
		quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "credit-1", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)}}
		quota.usage.AccountID = "acct-501"
		repo.mu.Lock()
		repo.account.RateLimitedAt = &rateLimitedAt
		repo.account.Credentials = map[string]any{
			"chatgpt_account_id": "acct-501",
			"access_token":       "tok-valid",
			"expires_at":         now.Add(time.Hour).Format(time.RFC3339),
		}
		repo.mu.Unlock()

		realQuota := NewOpenAIQuotaService(
			repo,
			nil,
			NewOpenAITokenProvider(repo, nil, nil),
			func(string) (*req.Client, error) {
				return nil, errors.New("proxy client init failed")
			},
			nil,
		)
		recoverer := &autoResetSwitchableRecoverer{}
		svc.quota = &autoResetRealClientErrorQuota{
			autoResetTestQuota: quota,
			real:               realQuota,
		}
		svc.recoverer = recoverer

		err := svc.evaluateAccount(context.Background(), 501)
		require.Error(t, err)
		require.Equal(t, "OPENAI_QUOTA_CLIENT_ERROR", infraerrors.Reason(err))
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.Equal(t, OpenAIAutoResetStatusFailed, state.Status)
		require.Equal(t, "OPENAI_QUOTA_CLIENT_ERROR", state.ErrorCode)
		require.False(t, state.AttemptUnconfirmed)

		// Next schedulable evaluation must NOT clear 429 because no POST was dispatched.
		quota.usage.RateLimit.Allowed = true
		quota.usage.RateLimit.LimitReached = false
		quota.usage.RateLimit.SecondaryWindow.UsedPercent = 0
		require.NoError(t, svc.evaluateAccount(context.Background(), 501))
		require.Zero(t, recoverer.calls.Load())
		require.Zero(t, recoverer.quotaRateLimitClear.Load())
	})

	t.Run("unconfirmed attempt followed by no_credit still clears stale 429 once schedulable", func(t *testing.T) {
		now := time.Now().UTC()
		rateLimitedAt := now.Add(-5 * time.Minute)
		svc, repo, quota := newResetThresholdTestFixture(t, nil, 1)
		quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "credit-1", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)}}
		quota.failFirst = true
		repo.mu.Lock()
		repo.account.RateLimitedAt = &rateLimitedAt
		repo.account.RateLimitResetAt = ptrTime(now.Add(24 * time.Hour))
		repo.mu.Unlock()

		// Step 1: redemption times out -> AttemptUnconfirmed=true.
		err := svc.evaluateAccount(context.Background(), 501)
		require.Error(t, err)
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.True(t, state.AttemptUnconfirmed)

		// Step 2: subsequent quota read sees 0 credits while weekly usage is still 100% -> no_credit must keep AttemptUnconfirmed=true.
		quota.usage.RateLimitResetCredits.AvailableCount = 0
		quota.usage.autoResetCandidates = nil
		repo.mu.Lock()
		state.RetryAfter = now.Add(-time.Minute).Format(time.RFC3339Nano)
		repo.account.Extra[OpenAIAutoResetCreditStateExtraKey] = state
		repo.account.Extra["codex_usage_updated_at"] = now.Add(-time.Hour).Format(time.RFC3339)
		repo.mu.Unlock()

		recoverer := &autoResetSwitchableRecoverer{}
		svc.recoverer = recoverer

		require.NoError(t, svc.evaluateAccount(context.Background(), 501))
		noCreditState := repo.stateForTest()
		require.Equal(t, OpenAIAutoResetStatusNoCredit, noCreditState.Status)
		require.True(t, noCreditState.AttemptUnconfirmed)
		require.Zero(t, recoverer.quotaRateLimitClear.Load())

		// Step 3: later quota read confirms schedulable usage -> must run QueryUsage, clear 429 once, and drop AttemptUnconfirmed.
		quota.usage.RateLimit.Allowed = true
		quota.usage.RateLimit.LimitReached = false
		quota.usage.RateLimit.SecondaryWindow.UsedPercent = 0
		repo.mu.Lock()
		repo.account.Extra["codex_usage_updated_at"] = now.Format(time.RFC3339)
		repo.account.Extra["codex_7d_used_percent"] = 0.0
		repo.mu.Unlock()

		require.NoError(t, svc.evaluateAccount(context.Background(), 501))
		require.Equal(t, int32(1), recoverer.quotaRateLimitClear.Load())
		require.Equal(t, OpenAIAutoResetStatusNoCredit, repo.stateForTest().Status)
		require.False(t, repo.stateForTest().AttemptUnconfirmed)
	})

	t.Run("passive low Extra sample never erases cycle credit fence", func(t *testing.T) {
		now := time.Now().UTC()
		ctx := context.Background()
		svc, repo, quota := newResetThresholdTestFixture(t, nil, 2)
		quota.failFirst = true
		a := openAIAutoResetCreditCandidate{ID: "A", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)}
		b := openAIAutoResetCreditCandidate{ID: "B", ExpiresAt: now.Add(2 * time.Hour).Format(time.RFC3339)}
		quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{a, b}

		require.Error(t, svc.evaluateAccount(ctx, 501))
		state := repo.stateForTest()
		require.True(t, state.AttemptUnconfirmed)
		require.NotEmpty(t, state.AttemptCycleHash)
		require.NotEmpty(t, state.AttemptCreditHash)

		// A fresh passive Extra sample below threshold (!needsQuery) must keep AttemptCycleHash/AttemptCreditHash.
		repo.mu.Lock()
		state.RetryAfter = now.Add(-time.Minute).Format(time.RFC3339Nano)
		repo.account.Extra[OpenAIAutoResetCreditStateExtraKey] = state
		repo.account.Extra["codex_7d_used_percent"] = 0.0
		repo.account.Extra["codex_usage_updated_at"] = now.Format(time.RFC3339)
		repo.mu.Unlock()
		require.NoError(t, svc.evaluateAccount(ctx, 501))
		require.EqualValues(t, 1, quota.queryCalls.Load())
		afterIdle := repo.stateForTest()
		require.Equal(t, state.AttemptCycleHash, afterIdle.AttemptCycleHash)
		require.Equal(t, state.AttemptCreditHash, afterIdle.AttemptCreditHash)

		// When usage climbs back in the same cycle and only credit B is visible, Refuse switching credits.
		repo.setExtraForTest("codex_7d_used_percent", 99.0)
		quota.usage.RateLimitResetCredits.AvailableCount = 1
		quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{b}
		err := svc.evaluateAccount(ctx, 501)
		require.Error(t, err)
		require.Equal(t, "OPENAI_AUTO_RESET_ORIGINAL_CREDIT_UNAVAILABLE", infraerrors.Reason(err))
		require.Len(t, quota.resetArgs, 1)
	})

	t.Run("weekly reset while 5h still full preserves AttemptUnconfirmed until both windows schedulable", func(t *testing.T) {
		now := time.Now().UTC()
		ctx := context.Background()
		svc, repo, quota := newResetThresholdTestFixture(t, nil, 1)
		quota.failFirst = true
		recoverer := &autoResetSwitchableRecoverer{}
		svc.recoverer = recoverer
		repo.mu.Lock()
		repo.account.RateLimitedAt = ptrTime(now.Add(-time.Minute))
		repo.account.RateLimitResetAt = ptrTime(now.Add(24 * time.Hour))
		repo.mu.Unlock()
		quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "A", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)}}

		require.Error(t, svc.evaluateAccount(ctx, 501))
		state := repo.stateForTest()
		require.True(t, state.AttemptUnconfirmed)
		state.RetryAfter = now.Add(-time.Minute).Format(time.RFC3339Nano)
		repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, state)

		// Weekly dropped to 0%, but 5h is still 100% paused -> AttemptUnconfirmed stays true, 429 stays intact.
		quota.usage.RateLimitResetCredits.AvailableCount = 0
		quota.usage.autoResetCandidates = nil
		quota.usage.RateLimit.PrimaryWindow = &OpenAIRateLimitWindow{UsedPercent: 100, LimitWindowSeconds: 5 * 3600, ResetAt: now.Add(2 * time.Hour).Unix()}
		quota.usage.RateLimit.SecondaryWindow.UsedPercent = 0
		quota.usage.RateLimit.Allowed = false
		quota.usage.RateLimit.LimitReached = true
		repo.setExtraForTest("codex_usage_updated_at", now.Add(-time.Hour).Format(time.RFC3339))

		require.NoError(t, svc.evaluateAccount(ctx, 501))
		require.True(t, repo.stateForTest().AttemptUnconfirmed)
		require.Zero(t, recoverer.quotaRateLimitClear.Load())

		// Later both windows are usable -> clears 429 once and drops AttemptUnconfirmed.
		quota.usage.RateLimit.PrimaryWindow.UsedPercent = 0
		quota.usage.RateLimit.Allowed = true
		quota.usage.RateLimit.LimitReached = false
		repo.setExtraForTest("codex_usage_updated_at", now.Add(-time.Hour).Format(time.RFC3339))

		require.NoError(t, svc.evaluateAccount(ctx, 501))
		require.EqualValues(t, 1, recoverer.quotaRateLimitClear.Load())
		require.False(t, repo.stateForTest().AttemptUnconfirmed)
	})

	t.Run("retry returning BUSY or NOTHING_TO_RESET preserves prior AttemptUnconfirmed for later 429 recovery", func(t *testing.T) {
		retryErrors := []error{
			infraerrors.Conflict("OPENAI_RESET_BUSY", "another reset is in progress"),
			openAIResetNoopError(),
		}
		for _, retryErr := range retryErrors {
			t.Run(infraerrors.Reason(retryErr), func(t *testing.T) {
				now := time.Now().UTC()
				ctx := context.Background()
				svc, repo, quota := newResetThresholdTestFixture(t, nil, 1)
				quota.failFirst = true
				recoverer := &autoResetSwitchableRecoverer{}
				svc.recoverer = recoverer
				cfg := DefaultIdempotencyConfig()
				cfg.ObserveOnly = false
				cfg.FailedRetryBackoff = 0
				svc.idempotency = NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), cfg)
				repo.mu.Lock()
				repo.account.RateLimitedAt = ptrTime(now.Add(-time.Minute))
				repo.account.RateLimitResetAt = ptrTime(now.Add(24 * time.Hour))
				repo.mu.Unlock()
				quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "A", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)}}

				// First attempt dispatches and fails ambiguously -> AttemptUnconfirmed=true.
				require.Error(t, svc.evaluateAccount(ctx, 501))
				state := repo.stateForTest()
				require.True(t, state.AttemptUnconfirmed)

				// Retry gets BUSY or NOTHING_TO_RESET -> AttemptUnconfirmed must stay true.
				state.RetryAfter = now.Add(-time.Minute).Format(time.RFC3339Nano)
				repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, state)
				svc.quota = &autoResetRetryErrQuota{autoResetTestQuota: quota, retryErr: retryErr}
				require.NoError(t, svc.evaluateAccount(ctx, 501))
				state = repo.stateForTest()
				require.True(t, state.AttemptUnconfirmed)
				require.Equal(t, infraerrors.Reason(retryErr), state.ErrorCode)

				// Subsequent schedulable check clears the stale 429 once and drops AttemptUnconfirmed.
				state.RetryAfter = now.Add(-time.Minute).Format(time.RFC3339Nano)
				repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, state)
				repo.setExtraForTest("codex_usage_updated_at", now.Add(-time.Hour).Format(time.RFC3339))
				quota.usage.RateLimit.Allowed = true
				quota.usage.RateLimit.LimitReached = false
				quota.usage.RateLimit.SecondaryWindow.UsedPercent = 0
				require.NoError(t, svc.evaluateAccount(ctx, 501))
				require.EqualValues(t, 1, recoverer.quotaRateLimitClear.Load())
				require.False(t, repo.stateForTest().AttemptUnconfirmed)
			})
		}
	})
}

type autoResetRealClientErrorQuota struct {
	*autoResetTestQuota
	real *OpenAIQuotaService
}

func (q *autoResetRealClientErrorQuota) ResetCreditTargeted(ctx context.Context, accountID int64, creditID, redeemRequestID string) (*OpenAIQuotaResetResult, error) {
	return q.real.ResetCreditTargeted(ctx, accountID, creditID, redeemRequestID)
}

type autoResetRetryErrQuota struct {
	*autoResetTestQuota
	retryErr error
}

func (q *autoResetRetryErrQuota) ResetCreditTargeted(ctx context.Context, accountID int64, creditID, redeemRequestID string) (*OpenAIQuotaResetResult, error) {
	if q.resetCalls.Load() == 0 {
		return q.autoResetTestQuota.ResetCreditTargeted(ctx, accountID, creditID, redeemRequestID)
	}
	return nil, q.retryErr
}

func TestOpenAIQuotaAutoResetService_CancelsRedeemWhenTriggerWindowDisabledMidFlight(t *testing.T) {
	// Fork 策略只允许 7d 授权用卡，因此夹具通过 7d 触发，并在查询期间关闭 7d 条件。
	newFixture := func() (*OpenAIQuotaAutoResetService, *autoResetTestAccountRepo, *autoResetTestQuota) {
		now := time.Now().UTC()
		expiresAt := now.Add(48 * time.Hour).Format(time.RFC3339)
		account := &Account{
			ID: 502, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Status: StatusActive, Schedulable: true,
			Extra: map[string]any{
				OpenAIAutoResetCreditEnabledExtraKey:     true,
				OpenAIAutoResetCredit5hThresholdExtraKey: 1.0,
				OpenAIAutoResetCredit7dThresholdExtraKey: 1.0,
				"codex_5h_used_percent":                  20.0,
				"codex_7d_used_percent":                  100.0,
				"codex_usage_updated_at":                 now.Format(time.RFC3339),
				"codex_5h_reset_at":                      now.Add(time.Hour).Format(time.RFC3339),
				"codex_7d_reset_at":                      now.Add(48 * time.Hour).Format(time.RFC3339),
			},
		}
		repo := &autoResetTestAccountRepo{account: account}
		quota := &autoResetTestQuota{usage: &OpenAIQuotaUsage{
			FetchedAt: now.Unix(),
			RateLimit: &OpenAIRateLimit{
				PrimaryWindow:   &OpenAIRateLimitWindow{UsedPercent: 20, LimitWindowSeconds: 5 * 60 * 60, ResetAfterSeconds: 3600, ResetAt: now.Add(time.Hour).Unix()},
				SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAfterSeconds: 48 * 3600, ResetAt: now.Add(48 * time.Hour).Unix()},
			},
			RateLimitResetCredits: &OpenAIRateLimitResetCredits{
				AvailableCount: 1,
				Credits:        []OpenAIRateLimitResetCreditDetail{{ExpiresAt: expiresAt}},
			},
			autoResetCandidates: []openAIAutoResetCreditCandidate{{ID: "credit-1", ExpiresAt: expiresAt}},
		}}
		idempotencyConfig := DefaultIdempotencyConfig()
		idempotencyConfig.ObserveOnly = false
		service := NewOpenAIQuotaAutoResetService(repo, quota, autoResetTestRecoverer{},
			NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), idempotencyConfig), nil, nil, nil)
		return service, repo, quota
	}

	t.Run("查询期间关闭7d条件时取消兑换且不残留Attempt指纹", func(t *testing.T) {
		service, repo, quota := newFixture()
		quota.onQueryUsage = func() {
			repo.setExtraForTest(OpenAIAutoResetCredit7dDisabledExtraKey, true)
		}
		require.NoError(t, service.evaluateAccount(context.Background(), 502))
		require.Zero(t, quota.resetCalls.Load())
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.Equal(t, OpenAIAutoResetStatusAvailable, state.Status)
		require.Equal(t, 1, state.AvailableCount)
		require.Empty(t, state.TriggerWindow)
		require.Empty(t, state.AttemptCreditHash)
		require.Empty(t, state.AttemptCycleHash)
	})

	t.Run("查询期间另一实例已成功兑换且管理员关闭7d条件时不得覆写成功态", func(t *testing.T) {
		service, repo, quota := newFixture()
		quota.onQueryUsage = func() {
			repo.setExtraForTest(OpenAIAutoResetCredit7dDisabledExtraKey, true)
			repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, &OpenAIAutoResetCreditState{
				Status:            OpenAIAutoResetStatusSuccess,
				TriggerWindow:     "7d",
				AvailableCount:    0,
				CheckedAt:         time.Now().UTC().Format(time.RFC3339),
				AttemptCycleHash:  "cycle-a",
				AttemptCreditHash: "credit-a",
			})
		}
		require.NoError(t, service.evaluateAccount(context.Background(), 502))
		require.Zero(t, quota.resetCalls.Load())
		state := repo.stateForTest()
		require.Equal(t, OpenAIAutoResetStatusSuccess, state.Status)
		require.Zero(t, state.AvailableCount)
		require.Equal(t, "credit-a", state.AttemptCreditHash)
	})

	t.Run("查询期间另一实例进入resetting且管理员关闭7d条件时不得抹除原卡指纹", func(t *testing.T) {
		service, repo, quota := newFixture()
		quota.onQueryUsage = func() {
			repo.setExtraForTest(OpenAIAutoResetCredit7dDisabledExtraKey, true)
			repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, &OpenAIAutoResetCreditState{
				Status:            OpenAIAutoResetStatusResetting,
				TriggerWindow:     "7d",
				AvailableCount:    2,
				CheckedAt:         time.Now().UTC().Format(time.RFC3339),
				AttemptCycleHash:  "cycle-a",
				AttemptCreditHash: "credit-a",
			})
		}
		require.NoError(t, service.evaluateAccount(context.Background(), 502))
		require.Zero(t, quota.resetCalls.Load())
		state := repo.stateForTest()
		require.Equal(t, OpenAIAutoResetStatusResetting, state.Status)
		require.Equal(t, "credit-a", state.AttemptCreditHash)
	})

	t.Run("查询期间关闭总开关时取消兑换并收尾状态不滞留checking", func(t *testing.T) {
		service, repo, quota := newFixture()
		quota.onQueryUsage = func() {
			repo.setExtraForTest(OpenAIAutoResetCreditEnabledExtraKey, false)
		}
		require.NoError(t, service.evaluateAccount(context.Background(), 502))
		require.Zero(t, quota.resetCalls.Load())
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.Equal(t, OpenAIAutoResetStatusAvailable, state.Status)
		require.Equal(t, 1, state.AvailableCount)
		require.Empty(t, state.TriggerWindow)
		require.Empty(t, state.AttemptCreditHash)
	})

	t.Run("查询期间关闭调度时取消兑换并收尾状态不滞留checking", func(t *testing.T) {
		service, repo, quota := newFixture()
		quota.onQueryUsage = func() {
			repo.mu.Lock()
			repo.account.Schedulable = false
			repo.mu.Unlock()
		}
		require.NoError(t, service.evaluateAccount(context.Background(), 502))
		require.Zero(t, quota.resetCalls.Load())
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.Equal(t, OpenAIAutoResetStatusAvailable, state.Status)
		require.Empty(t, state.TriggerWindow)
		require.Empty(t, state.AttemptCreditHash)
	})

	t.Run("无可用卡写入no_credit时仍保留已有Attempt指纹", func(t *testing.T) {
		service, repo, quota := newFixture()
		repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, &OpenAIAutoResetCreditState{
			Status:            OpenAIAutoResetStatusFailed,
			TriggerWindow:     "7d",
			AvailableCount:    1,
			CheckedAt:         time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339),
			LastResultAt:      time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339),
			ErrorCode:         "OPENAI_AUTO_RESET_FAILED",
			AttemptCycleHash:  "cycle-prev",
			AttemptCreditHash: "credit-prev",
		})
		quota.usage.RateLimitResetCredits.AvailableCount = 0
		quota.usage.RateLimitResetCredits.Credits = nil
		quota.usage.autoResetCandidates = nil
		require.NoError(t, service.evaluateAccount(context.Background(), 502))
		require.Zero(t, quota.resetCalls.Load())
		state := repo.stateForTest()
		require.Equal(t, OpenAIAutoResetStatusNoCredit, state.Status)
		require.Equal(t, "cycle-prev", state.AttemptCycleHash)
		require.Equal(t, "credit-prev", state.AttemptCreditHash)
	})

	t.Run("查询期间账号切离OAuth后不回写自动用卡运行态", func(t *testing.T) {
		service, repo, quota := newFixture()
		quota.onQueryUsage = func() {
			repo.mu.Lock()
			repo.account.Type = AccountTypeAPIKey
			stripOpenAIAutoResetCreditManagedExtra(repo.account.Extra, true)
			repo.mu.Unlock()
		}
		require.NoError(t, service.evaluateAccount(context.Background(), 502))
		require.Zero(t, quota.resetCalls.Load())
		require.Nil(t, repo.stateForTest())
	})

	t.Run("选卡失败遇到并发resetting时不覆写状态与原卡指纹", func(t *testing.T) {
		service, repo, quota := newFixture()
		cycleHash := shortOpenAIAutoResetHash(openAIAutoResetCycleSeed(quota.usage))
		credit1Hash := shortOpenAIAutoResetHash("credit-other")
		quota.onQueryUsage = func() {
			repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, &OpenAIAutoResetCreditState{
				Status:            OpenAIAutoResetStatusResetting,
				TriggerWindow:     "7d",
				AvailableCount:    1,
				CheckedAt:         time.Now().UTC().Format(time.RFC3339),
				AttemptCycleHash:  cycleHash,
				AttemptCreditHash: credit1Hash,
			})
		}
		require.NoError(t, service.evaluateAccount(context.Background(), 502))
		require.Zero(t, quota.resetCalls.Load())
		state := repo.stateForTest()
		require.Equal(t, OpenAIAutoResetStatusResetting, state.Status)
		require.Equal(t, credit1Hash, state.AttemptCreditHash)
	})

	t.Run("选卡失败遇到并发failed原卡指纹时不擦除指纹并继续拒绝切卡", func(t *testing.T) {
		service, repo, quota := newFixture()
		cycleHash := shortOpenAIAutoResetHash(openAIAutoResetCycleSeed(quota.usage))
		credit1Hash := shortOpenAIAutoResetHash("credit-other")
		quota.onQueryUsage = func() {
			repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, &OpenAIAutoResetCreditState{
				Status:            OpenAIAutoResetStatusFailed,
				TriggerWindow:     "7d",
				AvailableCount:    1,
				CheckedAt:         time.Now().UTC().Format(time.RFC3339),
				LastResultAt:      time.Now().UTC().Format(time.RFC3339),
				ErrorCode:         "OPENAI_AUTO_RESET_FAILED",
				AttemptCycleHash:  cycleHash,
				AttemptCreditHash: credit1Hash,
			})
		}
		require.Error(t, service.evaluateAccount(context.Background(), 502))
		state := repo.stateForTest()
		require.Equal(t, OpenAIAutoResetStatusFailed, state.Status)
		require.Equal(t, cycleHash, state.AttemptCycleHash)
		require.Equal(t, credit1Hash, state.AttemptCreditHash)

		// 下一轮评估不得因指纹丢失而切到另一张卡 credit-1。
		quota.onQueryUsage = nil
		require.Error(t, service.evaluateAccount(context.Background(), 502))
		require.Zero(t, quota.resetCalls.Load())
	})

	t.Run("新周期瞬态详情缺失不污染AttemptCycleHash恢复后正常换卡", func(t *testing.T) {
		service, repo, quota := newFixture()
		oldCycleHash := shortOpenAIAutoResetHash("5h:1|7d:1")
		oldCreditHash := shortOpenAIAutoResetHash("credit-old")
		repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, &OpenAIAutoResetCreditState{
			Status:            OpenAIAutoResetStatusSuccess,
			TriggerWindow:     "7d",
			AvailableCount:    1,
			CheckedAt:         time.Now().UTC().Format(time.RFC3339),
			AttemptCycleHash:  oldCycleHash,
			AttemptCreditHash: oldCreditHash,
		})
		savedCandidates := quota.usage.autoResetCandidates
		quota.usage.autoResetCandidates = nil

		require.Error(t, service.evaluateAccount(context.Background(), 502))
		state := repo.stateForTest()
		require.Equal(t, OpenAIAutoResetStatusFailed, state.Status)
		require.Equal(t, oldCycleHash, state.AttemptCycleHash, "不得将旧卡指纹绑定到新周期哈希")
		require.Equal(t, oldCreditHash, state.AttemptCreditHash)

		quota.usage.autoResetCandidates = savedCandidates
		require.NoError(t, service.evaluateAccount(context.Background(), 502))
		require.Equal(t, int32(1), quota.resetCalls.Load())
		require.Equal(t, OpenAIAutoResetStatusSuccess, repo.stateForTest().Status)
	})
}

func TestOpenAIQuotaAutoResetService_DisablingFailedWindowDoesNotMarkFreshNoCredit(t *testing.T) {
	now := time.Now().UTC()
	expiresAt := now.Add(48 * time.Hour).Format(time.RFC3339)
	account := &Account{
		ID: 503, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true,
		Extra: map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey:     true,
			OpenAIAutoResetCredit5hDisabledExtraKey:  true,
			OpenAIAutoResetCredit5hThresholdExtraKey: 1.0,
			OpenAIAutoResetCredit7dThresholdExtraKey: 1.0,
			"codex_5h_used_percent":                  100.0,
			"codex_7d_used_percent":                  95.0,
			"codex_usage_updated_at":                 now.Format(time.RFC3339),
			"codex_5h_reset_at":                      now.Add(time.Hour).Format(time.RFC3339),
			"codex_7d_reset_at":                      now.Add(48 * time.Hour).Format(time.RFC3339),
			OpenAIAutoResetCreditStateExtraKey: &OpenAIAutoResetCreditState{
				Status:         OpenAIAutoResetStatusFailed,
				TriggerWindow:  "5h",
				AvailableCount: 0,
				CheckedAt:      now.Add(-2 * time.Minute).Format(time.RFC3339),
				LastResultAt:   now.Add(-2 * time.Minute).Format(time.RFC3339),
				ErrorCode:      "RESET_CREDIT_QUERY_FAILED",
			},
		},
	}
	repo := &autoResetTestAccountRepo{account: account}
	quota := &autoResetTestQuota{usage: &OpenAIQuotaUsage{
		FetchedAt: now.Unix(),
		RateLimit: &OpenAIRateLimit{
			PrimaryWindow:   &OpenAIRateLimitWindow{UsedPercent: 100, LimitWindowSeconds: 5 * 60 * 60, ResetAfterSeconds: 3600, ResetAt: now.Add(time.Hour).Unix()},
			SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAfterSeconds: 48 * 3600, ResetAt: now.Add(48 * time.Hour).Unix()},
		},
		RateLimitResetCredits: &OpenAIRateLimitResetCredits{
			AvailableCount: 1,
			Credits:        []OpenAIRateLimitResetCreditDetail{{ExpiresAt: expiresAt}},
		},
		autoResetCandidates: []openAIAutoResetCreditCandidate{{ID: "credit-7d", ExpiresAt: expiresAt}},
	}}
	idempotencyConfig := DefaultIdempotencyConfig()
	idempotencyConfig.ObserveOnly = false
	service := NewOpenAIQuotaAutoResetService(repo, quota, autoResetTestRecoverer{},
		NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), idempotencyConfig), nil, nil, nil)

	// 5h 已关闭、7d 未满：不应将未确认无卡的 failed 伪造成新鲜 no_credit。
	require.NoError(t, service.evaluateAccount(context.Background(), 503))
	require.Zero(t, quota.queryCalls.Load())
	require.Equal(t, OpenAIAutoResetStatusFailed, repo.stateForTest().Status)

	// 7d 达到 100% 后必须立即查询并兑换重置卡（消费前查询 1 次 + 消费后刷新 1 次）。
	repo.setExtraForTest("codex_7d_used_percent", 100.0)
	repo.setExtraForTest("codex_usage_updated_at", now.Format(time.RFC3339))
	require.NoError(t, service.evaluateAccount(context.Background(), 503))
	require.Equal(t, int32(2), quota.queryCalls.Load())
	require.Equal(t, int32(1), quota.resetCalls.Load())
	require.Equal(t, OpenAIAutoResetStatusSuccess, repo.stateForTest().Status)
	require.Equal(t, "7d", repo.stateForTest().TriggerWindow)
}

func TestOpenAIQuotaAutoResetService_Only7dEndToEnd(t *testing.T) {
	now := time.Now().UTC()
	expiresAt := now.Add(48 * time.Hour).Format(time.RFC3339)
	account := &Account{
		ID: 504, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true,
		Extra: map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey:     true,
			OpenAIAutoResetCredit5hDisabledExtraKey:  true,
			OpenAIAutoResetCredit5hThresholdExtraKey: 1.0,
			OpenAIAutoResetCredit7dThresholdExtraKey: 1.0,
			"codex_5h_used_percent":                  100.0,
			"codex_7d_used_percent":                  50.0,
			"codex_usage_updated_at":                 now.Add(-time.Hour).Format(time.RFC3339),
			"codex_5h_reset_at":                      now.Add(time.Hour).Format(time.RFC3339),
			"codex_7d_reset_at":                      now.Add(48 * time.Hour).Format(time.RFC3339),
		},
	}
	repo := &autoResetTestAccountRepo{account: account}
	quota := &autoResetTestQuota{usage: &OpenAIQuotaUsage{
		FetchedAt: now.Unix(),
		RateLimit: &OpenAIRateLimit{
			PrimaryWindow:   &OpenAIRateLimitWindow{UsedPercent: 100, LimitWindowSeconds: 5 * 60 * 60, ResetAfterSeconds: 3600, ResetAt: now.Add(time.Hour).Unix()},
			SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 50, LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAfterSeconds: 48 * 3600, ResetAt: now.Add(48 * time.Hour).Unix()},
		},
		RateLimitResetCredits: &OpenAIRateLimitResetCredits{
			AvailableCount: 1,
			Credits:        []OpenAIRateLimitResetCreditDetail{{ExpiresAt: expiresAt}},
		},
		autoResetCandidates: []openAIAutoResetCreditCandidate{{ID: "credit-only-7d", ExpiresAt: expiresAt}},
	}}
	idempotencyConfig := DefaultIdempotencyConfig()
	idempotencyConfig.ObserveOnly = false
	service := NewOpenAIQuotaAutoResetService(repo, quota, autoResetTestRecoverer{},
		NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), idempotencyConfig), nil, nil, nil)

	require.NoError(t, service.evaluateAccount(context.Background(), 504))
	require.Zero(t, quota.resetCalls.Load(), "仅选 7d 时 5h 满额不得用卡")
	require.Equal(t, OpenAIAutoResetStatusAvailable, repo.stateForTest().Status)

	quota.usage.RateLimit.SecondaryWindow.UsedPercent = 100
	repo.setExtraForTest("codex_7d_used_percent", 100.0)
	require.NoError(t, service.evaluateAccount(context.Background(), 504))
	require.Equal(t, int32(1), quota.resetCalls.Load(), "7d 满额后即使 5h 已满也应兑换一张卡")
	require.Equal(t, OpenAIAutoResetStatusSuccess, repo.stateForTest().Status)
	require.Equal(t, "7d", repo.stateForTest().TriggerWindow)
}

// Upstream lets 5h trigger reset credits. The fork's spending policy only lets the
// overall 7d window authorize one, so a stored 5h-only config (7d condition off)
// must never spend a credit — not even when both windows are full.
func TestOpenAIQuotaAutoResetService_Only5hConfigNeverSpendsResetCredit(t *testing.T) {
	now := time.Now().UTC()
	expiresAt := now.Add(48 * time.Hour).Format(time.RFC3339)
	account := &Account{
		ID: 505, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true,
		Extra: map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey:     true,
			OpenAIAutoResetCredit7dDisabledExtraKey:  true,
			OpenAIAutoResetCredit5hThresholdExtraKey: 1.0,
			OpenAIAutoResetCredit7dThresholdExtraKey: 1.0,
			"codex_5h_used_percent":                  50.0,
			"codex_7d_used_percent":                  100.0,
			"codex_usage_updated_at":                 now.Add(-time.Hour).Format(time.RFC3339),
			"codex_5h_reset_at":                      now.Add(time.Hour).Format(time.RFC3339),
			"codex_7d_reset_at":                      now.Add(48 * time.Hour).Format(time.RFC3339),
		},
	}
	repo := &autoResetTestAccountRepo{account: account}
	quota := &autoResetTestQuota{usage: &OpenAIQuotaUsage{
		FetchedAt: now.Unix(),
		RateLimit: &OpenAIRateLimit{
			PrimaryWindow:   &OpenAIRateLimitWindow{UsedPercent: 50, LimitWindowSeconds: 5 * 60 * 60, ResetAfterSeconds: 3600, ResetAt: now.Add(time.Hour).Unix()},
			SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAfterSeconds: 48 * 3600, ResetAt: now.Add(48 * time.Hour).Unix()},
		},
		RateLimitResetCredits: &OpenAIRateLimitResetCredits{
			AvailableCount: 1,
			Credits:        []OpenAIRateLimitResetCreditDetail{{ExpiresAt: expiresAt}},
		},
		autoResetCandidates: []openAIAutoResetCreditCandidate{{ID: "credit-only-5h", ExpiresAt: expiresAt}},
	}}
	idempotencyConfig := DefaultIdempotencyConfig()
	idempotencyConfig.ObserveOnly = false
	service := NewOpenAIQuotaAutoResetService(repo, quota, autoResetTestRecoverer{},
		NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), idempotencyConfig), nil, nil, nil)

	require.NoError(t, service.evaluateAccount(context.Background(), 505))
	require.Zero(t, quota.resetCalls.Load(), "7d 条件关闭时 7d 满额不得用卡")
	require.Equal(t, OpenAIAutoResetStatusAvailable, repo.stateForTest().Status)

	quota.usage.RateLimit.PrimaryWindow.UsedPercent = 100
	repo.setExtraForTest("codex_5h_used_percent", 100.0)
	repo.setExtraForTest("codex_usage_updated_at", time.Now().UTC().Add(-time.Hour).Format(time.RFC3339))
	require.NoError(t, service.evaluateAccount(context.Background(), 505))
	require.Zero(t, quota.resetCalls.Load(), "5h 满额也不得授权用卡")
	require.Equal(t, OpenAIAutoResetStatusAvailable, repo.stateForTest().Status)
	require.Empty(t, repo.stateForTest().TriggerWindow)
}

func TestAdminUpdateAccount_StripsAutoResetCreditKeysWhenTypeChangesOffOAuth(t *testing.T) {
	account := &Account{
		ID: 506, Name: "openai-oauth", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true,
		Extra: map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey:     true,
			OpenAIAutoResetCredit5hDisabledExtraKey:  true,
			OpenAIAutoResetCredit7dDisabledExtraKey:  false,
			OpenAIAutoResetCredit5hThresholdExtraKey: 0.9,
			OpenAIAutoResetCredit7dThresholdExtraKey: 1.0,
			OpenAIAutoResetCreditStateExtraKey:       map[string]any{"status": OpenAIAutoResetStatusAvailable},
			"custom_keep":                            "ok",
		},
	}
	repo := &autoResetTestAccountRepo{account: account}
	adminSvc := &adminServiceImpl{accountRepo: repo}

	updated, err := adminSvc.UpdateAccount(context.Background(), 506, &UpdateAccountInput{
		Type: AccountTypeAPIKey,
	})
	require.NoError(t, err)
	require.Equal(t, AccountTypeAPIKey, updated.Type)
	require.Equal(t, "ok", updated.Extra["custom_keep"])
	for _, key := range []string{
		OpenAIAutoResetCreditEnabledExtraKey,
		OpenAIAutoResetCredit5hDisabledExtraKey,
		OpenAIAutoResetCredit7dDisabledExtraKey,
		OpenAIAutoResetCredit5hThresholdExtraKey,
		OpenAIAutoResetCredit7dThresholdExtraKey,
		OpenAIAutoResetCreditStateExtraKey,
	} {
		require.NotContains(t, updated.Extra, key)
	}
}

type autoResetCooldownQuota struct {
	*autoResetTestQuota
	calls   atomic.Int32
	onReset func()
}

func (q *autoResetCooldownQuota) ResetCreditTargeted(context.Context, int64, string, string) (*OpenAIQuotaResetResult, error) {
	q.calls.Add(1)
	if q.onReset != nil {
		q.onReset()
	}
	return nil, infraerrors.Conflict("OPENAI_RESET_COOLDOWN", "reset is cooling down")
}

func TestOpenAIQuotaAutoResetService_CooldownRefusalPreservesConcurrentAttempt(t *testing.T) {
	newFixture := func(t *testing.T) (*OpenAIQuotaAutoResetService, *autoResetTestAccountRepo, *autoResetTestQuota, *autoResetCooldownQuota, string, string) {
		t.Helper()
		service, repo, quota := newResetThresholdTestFixture(t, nil, 1)
		quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "credit-a", ExpiresAt: time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)}}
		cooldown := &autoResetCooldownQuota{autoResetTestQuota: quota}
		service.quota = cooldown
		creditHash := shortOpenAIAutoResetHash("credit-a")
		cycleHash := shortOpenAIAutoResetHash(openAIAutoResetCycleSeed(quota.usage))
		return service, repo, quota, cooldown, creditHash, cycleHash
	}

	t.Run("another worker's live retry deadline recorded during the query is honored", func(t *testing.T) {
		service, repo, quota, cooldown, _, _ := newFixture(t)
		concurrent := &OpenAIAutoResetCreditState{
			Status: OpenAIAutoResetStatusFailed, TriggerWindow: "7d", AvailableCount: 1,
			CheckedAt: time.Now().UTC().Format(time.RFC3339), ErrorCode: "OPENAI_RESET_RESULT_UNCONFIRMED",
			AttemptCreditHash: "other-credit", AttemptCycleHash: "other-cycle", AttemptUnconfirmed: true,
			RetryAfter: time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339Nano),
		}
		quota.onQueryUsage = func() { repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, concurrent) }

		require.NoError(t, service.evaluateAccount(context.Background(), 501))
		require.Zero(t, cooldown.calls.Load(), "a live RetryAfter from another attempt must not be claimed")
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.Equal(t, *concurrent, *state)
	})

	t.Run("cooldown refusal keeps the binding and unconfirmed flag observed after the query", func(t *testing.T) {
		service, repo, quota, cooldown, creditHash, cycleHash := newFixture(t)
		expiredRetry := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
		quota.onQueryUsage = func() {
			repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, &OpenAIAutoResetCreditState{
				Status: OpenAIAutoResetStatusFailed, TriggerWindow: "7d", AvailableCount: 1,
				CheckedAt: time.Now().UTC().Format(time.RFC3339), ErrorCode: "OPENAI_RESET_RESULT_UNCONFIRMED",
				AttemptCreditHash: creditHash, AttemptCycleHash: cycleHash, AttemptUnconfirmed: true,
				RetryAfter: expiredRetry,
			})
		}

		require.NoError(t, service.evaluateAccount(context.Background(), 501))
		require.Equal(t, int32(1), cooldown.calls.Load())
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.Equal(t, OpenAIAutoResetStatusAvailable, state.Status)
		require.Equal(t, "OPENAI_RESET_COOLDOWN", state.ErrorCode)
		require.Equal(t, creditHash, state.AttemptCreditHash)
		require.Equal(t, cycleHash, state.AttemptCycleHash)
		require.True(t, state.AttemptUnconfirmed)
		retryAt, err := time.Parse(time.RFC3339Nano, state.RetryAfter)
		require.NoError(t, err)
		require.True(t, retryAt.After(time.Now()), "the refusal must still back off")
	})

	t.Run("cooldown refusal does not overwrite an attempt recorded after the local claim", func(t *testing.T) {
		service, repo, _, cooldown, _, _ := newFixture(t)
		newer := &OpenAIAutoResetCreditState{
			Status: OpenAIAutoResetStatusFailed, TriggerWindow: "7d", AvailableCount: 1,
			CheckedAt: time.Now().UTC().Format(time.RFC3339), ErrorCode: "OPENAI_RESET_RESULT_UNCONFIRMED",
			AttemptCreditHash: "newer-credit", AttemptCycleHash: "newer-cycle", AttemptUnconfirmed: true,
			RetryAfter: time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339Nano),
		}
		cooldown.onReset = func() { repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, newer) }

		require.NoError(t, service.evaluateAccount(context.Background(), 501))
		require.Equal(t, int32(1), cooldown.calls.Load())
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.Equal(t, *newer, *state)
	})
}

type autoResetNoCreditQuota struct {
	*autoResetTestQuota
	calls atomic.Int32
}

func (q *autoResetNoCreditQuota) ResetCreditTargeted(context.Context, int64, string, string) (*OpenAIQuotaResetResult, error) {
	q.calls.Add(1)
	return &OpenAIQuotaResetResult{Code: "no_credit"}, nil
}

// TestOpenAIQuotaAutoResetService_StateWritesAreCompareAndSwap covers the three
// Stage 1 R2 probes: every no-spend state write after the claim or the query is
// conditional on the state this worker observed, so a concurrent winner survives.
func TestOpenAIQuotaAutoResetService_StateWritesAreCompareAndSwap(t *testing.T) {
	candidates := func(quota *autoResetTestQuota) (string, string) {
		quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "credit-a", ExpiresAt: time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)}}
		return shortOpenAIAutoResetHash("credit-a"), shortOpenAIAutoResetHash(openAIAutoResetCycleSeed(quota.usage))
	}
	unconfirmedWinner := func(creditHash, cycleHash string, retryAfter time.Time) *OpenAIAutoResetCreditState {
		return &OpenAIAutoResetCreditState{
			Status: OpenAIAutoResetStatusFailed, TriggerWindow: "7d", AvailableCount: 1,
			CheckedAt: time.Now().UTC().Format(time.RFC3339), ErrorCode: "OPENAI_RESET_RESULT_UNCONFIRMED",
			AttemptCreditHash: creditHash, AttemptCycleHash: cycleHash, AttemptUnconfirmed: true,
			RetryAfter: retryAfter.UTC().Format(time.RFC3339Nano),
		}
	}

	t.Run("winner replacing the claim before the cooldown write is preserved", func(t *testing.T) {
		service, repo, quota := newResetThresholdTestFixture(t, nil, 1)
		candidates(quota)
		cooldown := &autoResetCooldownQuota{autoResetTestQuota: quota}
		service.quota = cooldown
		winner := unconfirmedWinner("winner-credit", "winner-cycle", time.Now().Add(10*time.Minute))
		hookRan := false
		// Land the winner at the atomic point of this worker's post-refusal write,
		// i.e. after any snapshot comparison a non-atomic guard could make.
		cooldown.onReset = func() {
			repo.mu.Lock()
			repo.casHook = func() {
				hookRan = true
				repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, winner)
			}
			repo.mu.Unlock()
		}

		require.NoError(t, service.evaluateAccount(context.Background(), 501))
		require.Equal(t, int32(1), cooldown.calls.Load())
		require.True(t, hookRan, "the cooldown exit must write through compare-and-swap")
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.Equal(t, *winner, *state, "the stale cooldown write must not replace the winner")
	})

	t.Run("winner recorded during a failing query is preserved", func(t *testing.T) {
		service, repo, quota := newResetThresholdTestFixture(t, nil, 1)
		creditHash, cycleHash := candidates(quota)
		winner := unconfirmedWinner(creditHash, cycleHash, time.Now().Add(10*time.Minute))
		quota.onQueryUsage = func() { repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, winner) }
		quota.queryErr = errors.New("upstream EOF")

		_ = service.evaluateAccount(context.Background(), 501)
		require.Zero(t, quota.resetCalls.Load())
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.NotEqual(t, "RESET_CREDIT_QUERY_FAILED", state.ErrorCode)
		require.Equal(t, *winner, *state, "the stale checking write must not replace the winner")
	})

	t.Run("no_credit after an elapsed unconfirmed binding keeps the uncertainty", func(t *testing.T) {
		service, repo, quota := newResetThresholdTestFixture(t, nil, 1)
		creditHash, cycleHash := candidates(quota)
		noCredit := &autoResetNoCreditQuota{autoResetTestQuota: quota}
		service.quota = noCredit
		quota.onQueryUsage = func() {
			repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, unconfirmedWinner(creditHash, cycleHash, time.Now().Add(-time.Minute)))
		}

		require.NoError(t, service.evaluateAccount(context.Background(), 501))
		require.Equal(t, int32(1), noCredit.calls.Load(), "the elapsed binding is retried with the same credit")
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.Equal(t, OpenAIAutoResetStatusNoCredit, state.Status)
		require.Equal(t, creditHash, state.AttemptCreditHash)
		require.Equal(t, cycleHash, state.AttemptCycleHash)
		require.True(t, state.AttemptUnconfirmed, "no_credit must not resolve the earlier unconfirmed attempt")
	})
}

// TestOpenAIQuotaAutoResetService_PreClaimWritesCompareAgainstObservedState covers
// the Stage 1 R3 probes: the entry into checking and the no-query cleanup are
// conditional on the raw state subkey this worker read, so a concurrent winner
// landing just before either write survives.
func TestOpenAIQuotaAutoResetService_PreClaimWritesCompareAgainstObservedState(t *testing.T) {
	liveWinner := func() *OpenAIAutoResetCreditState {
		return &OpenAIAutoResetCreditState{
			Status: OpenAIAutoResetStatusFailed, TriggerWindow: "7d", AvailableCount: 1,
			CheckedAt: time.Now().UTC().Format(time.RFC3339), ErrorCode: "OPENAI_RESET_RESULT_UNCONFIRMED",
			AttemptCreditHash: "winner-credit", AttemptCycleHash: "winner-cycle", AttemptUnconfirmed: true,
			RetryAfter: time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339Nano),
		}
	}
	landBeforeNextCAS := func(repo *autoResetTestAccountRepo, winner *OpenAIAutoResetCreditState) *bool {
		ran := false
		repo.casHook = func() {
			ran = true
			repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, winner)
		}
		return &ran
	}

	t.Run("winner landing before the checking write aborts before the query", func(t *testing.T) {
		service, repo, quota := newResetThresholdTestFixture(t, nil, 1)
		winner := liveWinner()
		hookRan := landBeforeNextCAS(repo, winner)
		// Even a failing query must not get the chance to overwrite the winner.
		quota.queryErr = errors.New("upstream EOF")

		require.NoError(t, service.evaluateAccount(context.Background(), 501))
		require.True(t, *hookRan, "entering checking must write through compare-and-swap")
		require.Zero(t, quota.queryCalls.Load(), "a lost checking claim must stop before QueryUsage")
		require.Zero(t, quota.resetCalls.Load())
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.Equal(t, *winner, *state)
	})

	newCleanupFixture := func(t *testing.T) (*OpenAIQuotaAutoResetService, *autoResetTestAccountRepo, *autoResetTestQuota) {
		t.Helper()
		service, repo, quota := newResetThresholdTestFixture(t, &OpenAIAutoResetCreditState{
			Status: OpenAIAutoResetStatusAvailable, TriggerWindow: "7d", AvailableCount: 1,
			CheckedAt: time.Now().UTC().Format(time.RFC3339), ErrorCode: "OPENAI_RESET_COOLDOWN",
		}, 1)
		// Usage well below every threshold with a fresh snapshot: no query is needed
		// and only the stale trigger window is cleaned up.
		repo.setExtraForTest("codex_7d_used_percent", 10.0)
		return service, repo, quota
	}

	t.Run("no-query cleanup clears the stale trigger", func(t *testing.T) {
		service, repo, quota := newCleanupFixture(t)
		require.NoError(t, service.evaluateAccount(context.Background(), 501))
		require.Zero(t, quota.queryCalls.Load())
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.Equal(t, OpenAIAutoResetStatusAvailable, state.Status)
		require.Empty(t, state.TriggerWindow)
		require.Empty(t, state.ErrorCode)
	})

	t.Run("winner landing before the no-query cleanup is preserved", func(t *testing.T) {
		service, repo, quota := newCleanupFixture(t)
		winner := liveWinner()
		hookRan := landBeforeNextCAS(repo, winner)

		require.NoError(t, service.evaluateAccount(context.Background(), 501))
		require.True(t, *hookRan, "the cleanup must write through compare-and-swap")
		require.Zero(t, quota.queryCalls.Load())
		state := repo.stateForTest()
		require.NotNil(t, state)
		require.Equal(t, *winner, *state, "the stale cleanup must not replace the winner")
	})

	initialStates := map[string]func(*autoResetTestAccountRepo){
		"missing key": func(repo *autoResetTestAccountRepo) {
			repo.mu.Lock()
			delete(repo.account.Extra, OpenAIAutoResetCreditStateExtraKey)
			repo.mu.Unlock()
		},
		"JSON null": func(repo *autoResetTestAccountRepo) {
			repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, nil)
		},
		"legacy row with unknown fields": func(repo *autoResetTestAccountRepo) {
			repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, map[string]any{
				"status": OpenAIAutoResetStatusAvailable, "available_count": 1.0,
				"checked_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), "legacy_field": "kept until replaced",
			})
		},
	}
	for name, setup := range initialStates {
		t.Run("checking initializes from "+name, func(t *testing.T) {
			service, repo, quota := newResetThresholdTestFixture(t, nil, 1)
			quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "credit-a", ExpiresAt: time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)}}
			setup(repo)
			var atQuery *OpenAIAutoResetCreditState
			quota.onQueryUsage = func() {
				if atQuery == nil {
					atQuery = repo.stateForTest()
				}
			}

			require.NoError(t, service.evaluateAccount(context.Background(), 501))
			require.NotZero(t, quota.queryCalls.Load())
			require.NotNil(t, atQuery)
			require.Equal(t, OpenAIAutoResetStatusChecking, atQuery.Status)
			require.Equal(t, int32(1), quota.resetCalls.Load(), "the evaluation must proceed normally after a clean checking entry")
			state := repo.stateForTest()
			require.NotNil(t, state)
			require.Equal(t, OpenAIAutoResetStatusSuccess, state.Status)
		})
	}
}

type autoResetCodeQuota struct {
	*autoResetTestQuota
	code    string
	calls   atomic.Int32
	onReset func()
}

func (q *autoResetCodeQuota) ResetCreditTargeted(context.Context, int64, string, string) (*OpenAIQuotaResetResult, error) {
	q.calls.Add(1)
	if q.onReset != nil {
		q.onReset()
	}
	return &OpenAIQuotaResetResult{Code: q.code}, nil
}

// A final write after a dispatched request replaces only this worker's claim.
func TestOpenAIQuotaAutoResetService_FinalWriteAfterDispatchIsCompareAndSwap(t *testing.T) {
	service, repo, quota := newResetThresholdTestFixture(t, nil, 1)
	quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "credit-a", ExpiresAt: time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)}}
	ambiguous := &autoResetCodeQuota{autoResetTestQuota: quota, code: "unexpected_code"}
	service.quota = ambiguous
	winner := &OpenAIAutoResetCreditState{
		Status: OpenAIAutoResetStatusFailed, TriggerWindow: "7d", AvailableCount: 1,
		CheckedAt: time.Now().UTC().Format(time.RFC3339), ErrorCode: "OPENAI_RESET_RESULT_UNCONFIRMED",
		AttemptCreditHash: "winner-credit", AttemptCycleHash: "winner-cycle", AttemptUnconfirmed: true,
		RetryAfter: time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339Nano),
	}
	hookRan := false
	ambiguous.onReset = func() {
		repo.mu.Lock()
		repo.casHook = func() {
			hookRan = true
			repo.setExtraForTest(OpenAIAutoResetCreditStateExtraKey, winner)
		}
		repo.mu.Unlock()
	}

	require.NoError(t, service.evaluateAccount(context.Background(), 501))
	require.Equal(t, int32(1), ambiguous.calls.Load())
	require.True(t, hookRan, "the post-dispatch final write must go through compare-and-swap")
	state := repo.stateForTest()
	require.NotNil(t, state)
	require.Equal(t, *winner, *state)
}
