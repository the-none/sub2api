package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/google/uuid"
)

const (
	openAIAutoResetScanInterval  = time.Minute
	openAIAutoResetSnapshotTTL   = openAIProbeCacheTTL
	openAIAutoResetBatchSize     = 100
	openAIAutoResetWorkerCount   = 4
	openAIAutoResetQueueCapacity = 1024
	openAIAutoResetAttemptTTL    = 8 * 24 * time.Hour
	openAIAutoResetLeaderLockKey = "jobs:openai-auto-reset-credit"
	// 查询阶段失败后的最短重试间隔。调度热路径和扫描都会触发评估，不设间隔时上游
	// 故障期间同一账号会被十几秒重查一次；兑换阶段另以 RetryAfter 等待 10 分钟，
	// 然后使用同一幂等键重试。
	openAIAutoResetQueryFailureRetryAfter = time.Minute
	// 调度热路径每次过滤候选都会评估暂停，对同一账号的通知按此冷却合并；
	// 后台每分钟全量扫描兜底，冷却不会让账号漏检。
	openAIAutoResetSchedulerNotifyCooldown = 30 * time.Second
)

const (
	OpenAIAutoResetStatusChecking  = "checking"
	OpenAIAutoResetStatusAvailable = "available"
	OpenAIAutoResetStatusResetting = "resetting"
	OpenAIAutoResetStatusSuccess   = "success"
	OpenAIAutoResetStatusNoCredit  = "no_credit"
	OpenAIAutoResetStatusFailed    = "failed"
)

// OpenAIAutoResetCreditState 是可返回管理端的脱敏运行态。Attempt* 仅保存不可逆
// 指纹，用于重启后拒绝切换到另一张卡；不会保存卡 ID 或兑换 ID。
type OpenAIAutoResetCreditState struct {
	Status             string `json:"status"`
	TriggerWindow      string `json:"trigger_window,omitempty"`
	AvailableCount     int    `json:"available_count"`
	CheckedAt          string `json:"checked_at,omitempty"`
	LastResultAt       string `json:"last_result_at,omitempty"`
	ErrorCode          string `json:"error_code,omitempty"`
	AttemptCycleHash   string `json:"attempt_cycle_hash,omitempty"`
	AttemptCreditHash  string `json:"attempt_credit_hash,omitempty"`
	AttemptUnconfirmed bool   `json:"attempt_unconfirmed,omitempty"`
	RetryAfter         string `json:"retry_after,omitempty"`
}

type openAIAutoResetQuota interface {
	QueryUsage(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error)
	CacheResetCreditsSnapshot(ctx context.Context, accountID int64, credits *OpenAIRateLimitResetCredits) error
	CachePostResetSnapshot(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage) error
	ResetCreditTargeted(ctx context.Context, accountID int64, creditID, redeemRequestID string) (*OpenAIQuotaResetResult, error)
}

// openAIAutoResetStateCASRepo is the optional atomic conditional write used for
// auto-reset state transitions. It replaces one extra key only while its stored
// value still equals expected (nil matches a missing key), so a stale worker can
// never overwrite the attempt evidence a newer worker has recorded.
type openAIAutoResetStateCASRepo interface {
	CompareAndSwapExtraKey(ctx context.Context, id int64, key string, expected, next any) (bool, error)
}

type openAIQuotaUsageAlertObserver interface {
	ObserveQuotaUsage(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage)
}

type openAIAutoResetContextKey struct{}

func withOpenAIAutoResetContext(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, openAIAutoResetContextKey{}, true)
}

func isOpenAIAutoResetContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	value, _ := ctx.Value(openAIAutoResetContextKey{}).(bool)
	return value
}

type openAIAutoResetRecovery interface {
	RecoverAccountState(ctx context.Context, accountID int64, options AccountRecoveryOptions) (*SuccessfulTestRecoveryResult, error)
}

// OpenAIQuotaAutoResetService 通过小型去重队列承接实时信号，并用分钟扫描补偿
// 重启、漏事件和多实例读取；真正消费仍由 PostgreSQL 幂等记录串行化。
type OpenAIQuotaAutoResetService struct {
	reservations *OpenAIResetReservationService
	accountRepo  AccountRepository
	quota        openAIAutoResetQuota
	recoverer    openAIAutoResetRecovery
	idempotency  *IdempotencyCoordinator
	audit        *AuditLogService
	settings     *SettingService
	leaderLock   LeaderLockCache

	ctx     context.Context
	cancel  context.CancelFunc
	queue   chan int64
	pending sync.Map
	owner   string
	start   sync.Once
	stop    sync.Once
	wg      sync.WaitGroup
}

func NewOpenAIQuotaAutoResetService(
	accountRepo AccountRepository,
	quota openAIAutoResetQuota,
	recoverer openAIAutoResetRecovery,
	idempotency *IdempotencyCoordinator,
	audit *AuditLogService,
	settings *SettingService,
	leaderLock LeaderLockCache,
) *OpenAIQuotaAutoResetService {
	ctx, cancel := context.WithCancel(context.Background())
	return &OpenAIQuotaAutoResetService{
		accountRepo: accountRepo,
		quota:       quota,
		recoverer:   recoverer,
		idempotency: idempotency,
		audit:       audit,
		settings:    settings,
		leaderLock:  leaderLock,
		ctx:         ctx,
		cancel:      cancel,
		queue:       make(chan int64, openAIAutoResetQueueCapacity),
		owner:       uuid.NewString(),
	}
}

func (s *OpenAIQuotaAutoResetService) Start() {
	if s == nil || s.accountRepo == nil || s.quota == nil || s.idempotency == nil {
		return
	}
	s.start.Do(func() {
		setOpenAIAutoResetNotifier(s)
		for range openAIAutoResetWorkerCount {
			s.wg.Add(1)
			go s.runWorker()
		}
		s.wg.Add(1)
		go s.runScanner()
	})
}

func (s *OpenAIQuotaAutoResetService) Stop() {
	if s == nil {
		return
	}
	s.stop.Do(func() {
		clearOpenAIAutoResetNotifier(s)
		s.cancel()
		s.wg.Wait()
	})
}

// Notify 是请求热路径的非阻塞入口。同一账号尚在队列时只保留一个任务；队列
// 满时丢弃本次信号，分钟扫描仍会补偿，因此不会反向拖慢网关请求。
func (s *OpenAIQuotaAutoResetService) Notify(accountID int64) {
	if s == nil || accountID <= 0 {
		return
	}
	if _, loaded := s.pending.LoadOrStore(accountID, struct{}{}); loaded {
		return
	}
	select {
	case <-s.ctx.Done():
		s.pending.Delete(accountID)
	case s.queue <- accountID:
	default:
		s.pending.Delete(accountID)
		slog.Warn("openai_auto_reset_queue_full", "account_id", accountID)
	}
}

func (s *OpenAIQuotaAutoResetService) runWorker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case accountID := <-s.queue:
			ctx, cancel := context.WithTimeout(s.ctx, 50*time.Second)
			if err := s.evaluateAccount(ctx, accountID); err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("openai_auto_reset_evaluate_failed", "account_id", accountID, "error_code", infraerrors.Reason(err))
			}
			cancel()
			s.pending.Delete(accountID)
		}
	}
}

func (s *OpenAIQuotaAutoResetService) runScanner() {
	defer s.wg.Done()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-s.ctx.Done():
		return
	case <-timer.C:
		s.scanEnabledAccounts(s.ctx)
	}
	ticker := time.NewTicker(openAIAutoResetScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.scanEnabledAccounts(s.ctx)
		}
	}
}

func (s *OpenAIQuotaAutoResetService) scanEnabledAccounts(ctx context.Context) {
	release, scan := s.tryAcquireScanLock(ctx)
	if !scan {
		return
	}
	if release != nil {
		defer release()
	}
	if s.reservations != nil {
		for after := int64(0); ; {
			ids, err := s.reservations.repo.ListRunnable(ctx, after, openAIAutoResetBatchSize)
			if err != nil {
				slog.Warn("openai_reset_reservation_scan_failed", "error", err)
				break
			}
			for _, id := range ids {
				s.Notify(id)
				after = id
			}
			if len(ids) < openAIAutoResetBatchSize {
				break
			}
		}
	}
	for page := 1; ; page++ {
		accounts, pageInfo, err := s.accountRepo.ListWithFilters(ctx, pagination.PaginationParams{
			Page: page, PageSize: openAIAutoResetBatchSize,
		}, PlatformOpenAI, AccountTypeOAuth, StatusActive, "", 0, "")
		if err != nil {
			slog.Warn("openai_auto_reset_scan_failed", "page", page, "error", err)
			return
		}
		for i := range accounts {
			account := &accounts[i]
			if account.Schedulable && ResolveOpenAIAutoResetCreditConfig(account).Enabled {
				s.Notify(account.ID)
			}
		}
		if len(accounts) < openAIAutoResetBatchSize || pageInfo == nil || page >= pageInfo.Pages {
			return
		}
	}
}

// Redis 锁异常时允许重复扫描，避免协调设施故障导致所有实例同时停止补偿；
// 消费唯一性由数据库幂等记录负责，扫描锁只用于削减重复查询。
func (s *OpenAIQuotaAutoResetService) tryAcquireScanLock(ctx context.Context) (func(), bool) {
	if s.leaderLock == nil {
		return func() {}, true
	}
	ok, err := s.leaderLock.TryAcquireLeaderLock(ctx, openAIAutoResetLeaderLockKey, s.owner, 55*time.Second)
	if err != nil {
		slog.Warn("openai_auto_reset_leader_lock_unavailable", "error", err)
		return func() {}, true
	}
	if !ok {
		return nil, false
	}
	return func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.leaderLock.ReleaseLeaderLock(releaseCtx, openAIAutoResetLeaderLockKey, s.owner)
	}, true
}

type openAIAutoResetAssessment struct {
	triggerWindow string
	resetReached  bool
	pauseReached  bool
	utilization5h float64
	utilization7d float64
	threshold5h   float64
	threshold7d   float64
}

func (s *OpenAIQuotaAutoResetService) evaluateAccount(ctx context.Context, accountID int64) error {
	ctx = withOpenAIAutoResetContext(ctx)
	if s.reservations != nil {
		handled, err := s.reservations.Process(ctx, accountID)
		if handled || err != nil {
			return err
		}
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return err
	}
	if account.IsShadow() {
		if account.ParentAccountID != nil {
			s.Notify(*account.ParentAccountID)
		}
		return nil
	}
	config := ResolveOpenAIAutoResetCreditConfig(account)
	if !config.Enabled || !account.IsActive() || !account.Schedulable {
		return nil
	}

	now := time.Now()
	assessment := s.assessExtra(account, config, now)
	state := openAIAutoResetStateFromExtra(account.Extra)
	// Every write before the claim is conditional on the state subkey exactly as
	// read here, so another worker's newer attempt (binding, RetryAfter) that lands
	// after this read is never replaced by this worker's stale view.
	expectedRaw := openAIAutoResetRawState(account.Extra)
	if state != nil {
		if retryAt, err := time.Parse(time.RFC3339Nano, state.RetryAfter); err == nil && now.Before(retryAt) {
			return nil
		}
	}
	// 达到用卡阈值本应立即查询以便用卡；但 10 分钟内已确认无卡时，重查不会改变结论，
	// 只会让调度热路径的通知把同一账号的上游额度接口打到十几秒一次。
	priorUnconfirmedAttempt := state != nil && (state.Status == OpenAIAutoResetStatusResetting || state.AttemptUnconfirmed)
	pendingRecovery := state != nil && state.Status == OpenAIAutoResetStatusFailed &&
		state.ErrorCode == OpenAIQuotaResetWarningAccountRecoveryFailed && state.AttemptUnconfirmed
	needsQuery := openAIAutoResetSnapshotStale(account.Extra, now) ||
		pendingRecovery ||
		(priorUnconfirmedAttempt && !assessment.resetReached && (!assessment.pauseReached || state.Status == OpenAIAutoResetStatusResetting) && account.Status != StatusError && (account.RateLimitedAt != nil || account.RateLimitResetAt != nil)) ||
		(assessment.resetReached && !openAIAutoResetNoCreditConfirmed(state, now))
	if assessment.pauseReached && !assessment.resetReached {
		needsQuery = needsQuery || state == nil || state.Status == OpenAIAutoResetStatusChecking || state.Status == OpenAIAutoResetStatusFailed || openAIAutoResetStateStale(state, now)
	}
	if needsQuery && openAIAutoResetQueryFailureBackoffActive(state, now) {
		return nil
	}
	if !needsQuery {
		if !assessment.pauseReached && state != nil && state.TriggerWindow != "" {
			switch state.Status {
			case OpenAIAutoResetStatusAvailable, OpenAIAutoResetStatusNoCredit, OpenAIAutoResetStatusSuccess:
				cleaned := *state
				cleaned.TriggerWindow = ""
				cleaned.ErrorCode = ""
				if cleaned.AvailableCount > 0 {
					cleaned.Status = OpenAIAutoResetStatusAvailable
				} else {
					cleaned.Status = OpenAIAutoResetStatusNoCredit
				}
				// On a miss another worker's newer row stands; nothing to clean up.
				_, err := s.persistStateCAS(ctx, accountID, expectedRaw, &cleaned)
				return err
			}
		}
		return nil
	}

	observedBeforeQuery := account

	checking := &OpenAIAutoResetCreditState{
		Status:         OpenAIAutoResetStatusChecking,
		TriggerWindow:  assessment.triggerWindow,
		AvailableCount: stateAvailableCount(state),
		CheckedAt:      now.UTC().Format(time.RFC3339),
	}
	copyOpenAIAutoResetAttempt(checking, state)
	// Enter checking only from the observed state (nil initializes a missing/null
	// key). Losing to another worker stops here, before querying or claiming.
	if swapped, err := s.persistStateCAS(ctx, accountID, expectedRaw, checking); err != nil || !swapped {
		return err
	}

	// Pre-claim failures replace only this worker's own checking snapshot; if another
	// worker recorded state during the query, that row wins and is left untouched.
	failChecking := func(code string, cause error) error {
		failed := *checking
		_, err := s.failStateCAS(ctx, accountID, checking, &failed, code, cause)
		return err
	}
	usage, err := s.quota.QueryUsage(ctx, accountID)
	if err != nil || usage == nil {
		return failChecking("RESET_CREDIT_QUERY_FAILED", err)
	}

	// 查询期间管理员可能关闭开关、调整触发窗口或改绑订阅；消费前重新读取账号，确保尚未发出的任务可取消。
	account, err = s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return err
	}
	// A sample of the previous subscription must neither be stored on the
	// rebound account nor authorize spending; the next pass samples afresh.
	if openAIResetUsageIdentity(usage) != openAIResetIdentity(account) {
		return failChecking(openAIResetAccountChangedReason, infraerrors.Conflict(openAIResetAccountChangedReason, "account changed while querying usage"))
	}
	if err := s.persistFreshUsage(ctx, accountID, usage, now); err != nil {
		return failChecking("USAGE_SNAPSHOT_WRITE_FAILED", err)
	}
	if usage.RateLimitResetCredits == nil {
		return failChecking("RESET_CREDIT_DETAILS_UNAVAILABLE", nil)
	}
	if !isOpenAIAutoResetCreditAccount(account) {
		return nil
	}
	config = ResolveOpenAIAutoResetCreditConfig(account)
	latestState := openAIAutoResetStateFromExtra(account.Extra)
	if latestState != nil {
		// This worker's checking snapshot never carries RetryAfter, so a live deadline
		// here belongs to another worker's attempt recorded during the query; honor its
		// backoff instead of claiming or overwriting that state.
		if retryAt, parseErr := time.Parse(time.RFC3339Nano, latestState.RetryAfter); parseErr == nil && time.Now().Before(retryAt) {
			return nil
		}
	}
	available := usage.RateLimitResetCredits.AvailableCount
	// Another instance may have progressed to resetting/success while this one was
	// querying; never overwrite that with a non-redeem result.
	latestStateOwnsAttempt := latestState != nil &&
		(latestState.Status == OpenAIAutoResetStatusResetting || latestState.Status == OpenAIAutoResetStatusSuccess)
	// Attempt evidence (credit/cycle binding and unconfirmed flag) must survive every
	// non-redeem write so a later cycle cannot switch to a different credit.
	attemptState := latestState
	if attemptState == nil {
		attemptState = checking
	}
	// Every write from here on is a compare-and-swap against the row observed by the
	// reread above; if another worker replaces it first, its row wins untouched.
	expectedState := attemptState
	finalizeWithoutRedeem := func(triggerWindow string, attemptConfirmed bool) error {
		if latestStateOwnsAttempt {
			return nil
		}
		status := OpenAIAutoResetStatusNoCredit
		if available > 0 {
			status = OpenAIAutoResetStatusAvailable
		}
		next := &OpenAIAutoResetCreditState{
			Status:         status,
			TriggerWindow:  triggerWindow,
			AvailableCount: available,
			CheckedAt:      now.UTC().Format(time.RFC3339),
		}
		copyOpenAIAutoResetAttempt(next, attemptState)
		if attemptConfirmed {
			next.AttemptUnconfirmed = false
		}
		_, err := s.persistStateCAS(ctx, accountID, expectedState, next)
		return err
	}
	if !config.Enabled || !account.IsActive() || !account.Schedulable {
		return finalizeWithoutRedeem("", false)
	}
	assessment = s.assessUsage(usage, account, config, now)
	if !assessment.resetReached {
		attemptConfirmed := false
		if priorUnconfirmedAttempt {
			if account.Status == StatusError {
				attemptConfirmed = true
			} else if openAIUsageConfirmsSchedulable(usage, assessment.pauseReached, now) {
				if err := maybeRecoverOpenAIQuotaBlocks(ctx, observedBeforeQuery, s.recoverer); err != nil {
					if latestStateOwnsAttempt {
						return err
					}
					failed := *checking
					copyOpenAIAutoResetAttempt(&failed, attemptState)
					_, casErr := s.failStateCAS(ctx, accountID, expectedState, &failed, OpenAIQuotaResetWarningAccountRecoveryFailed, err)
					return casErr
				}
				attemptConfirmed = true
			}
		}
		return finalizeWithoutRedeem(assessment.triggerWindow, attemptConfirmed)
	}
	if available <= 0 {
		if latestStateOwnsAttempt {
			return nil
		}
		noCredit := &OpenAIAutoResetCreditState{
			Status:         OpenAIAutoResetStatusNoCredit,
			TriggerWindow:  assessment.triggerWindow,
			AvailableCount: 0,
			CheckedAt:      now.UTC().Format(time.RFC3339),
			LastResultAt:   now.UTC().Format(time.RFC3339),
			ErrorCode:      "NO_RESET_CREDIT",
		}
		copyOpenAIAutoResetAttempt(noCredit, attemptState)
		_, err := s.persistStateCAS(ctx, accountID, expectedState, noCredit)
		return err
	}

	cycleSeed := openAIAutoResetCycleSeed(usage)
	// Fork spending policy: only real overall-7d usage above 20% may spend a credit.
	if !openAIResetUsageEligible(usage, now) {
		if latestStateOwnsAttempt {
			return nil
		}
		tooLow := *checking
		copyOpenAIAutoResetAttempt(&tooLow, attemptState)
		tooLow.Status = OpenAIAutoResetStatusAvailable
		tooLow.AvailableCount = available
		tooLow.ErrorCode = "OPENAI_RESET_USAGE_TOO_LOW"
		tooLow.RetryAfter = now.Add(openAIResetRetryInterval).UTC().Format(time.RFC3339Nano)
		_, err := s.persistStateCAS(ctx, accountID, expectedState, &tooLow)
		return err
	}
	cycleHash := shortOpenAIAutoResetHash(cycleSeed)
	candidate, selectErr := selectOpenAIAutoResetCandidate(usage.autoResetCandidates, available, attemptState, cycleHash)
	if selectErr != nil {
		if latestStateOwnsAttempt {
			return nil
		}
		failed := &OpenAIAutoResetCreditState{
			TriggerWindow:  assessment.triggerWindow,
			AvailableCount: available,
			CheckedAt:      now.UTC().Format(time.RFC3339),
		}
		copyOpenAIAutoResetAttempt(failed, attemptState)
		if failed.AttemptCreditHash == "" || failed.AttemptCycleHash == cycleHash {
			failed.AttemptCycleHash = cycleHash
		}
		_, err := s.failStateCAS(ctx, accountID, expectedState, failed, infraerrors.Reason(selectErr), selectErr)
		return err
	}
	creditHash := shortOpenAIAutoResetHash(candidate.ID)
	stableKey := fmt.Sprintf("oarc:%d:%s:%s", accountID, creditHash, cycleHash)
	redeemRequestID := uuid.NewSHA1(uuid.NameSpaceURL, []byte(stableKey)).String()

	account, err = s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil || !ResolveOpenAIAutoResetCreditConfig(account).Enabled {
		return err
	}
	resetting := &OpenAIAutoResetCreditState{
		Status:             OpenAIAutoResetStatusResetting,
		TriggerWindow:      assessment.triggerWindow,
		AvailableCount:     available,
		CheckedAt:          now.UTC().Format(time.RFC3339),
		AttemptCycleHash:   cycleHash,
		AttemptCreditHash:  creditHash,
		AttemptUnconfirmed: true,
		RetryAfter:         now.Add(openAIResetRetryInterval).UTC().Format(time.RFC3339Nano),
	}
	// Keep an immutable copy of the claimed snapshot: no-spend exits only write while
	// the stored state is still exactly this claim.
	claimed := *resetting
	// The checking -> resetting claim is atomic: losing it to another worker aborts
	// before anything is dispatched.
	if swapped, err := s.persistStateCAS(ctx, accountID, expectedState, &claimed); err != nil || !swapped {
		return err
	}

	sent := false
	result, err := s.idempotency.Execute(ctx, IdempotencyExecuteOptions{
		Scope:          "openai_auto_reset_credit",
		ActorScope:     fmt.Sprintf("account:%d", accountID),
		Method:         http.MethodPost,
		Route:          "/system/openai/reset-credit/auto",
		IdempotencyKey: stableKey,
		Payload: map[string]any{
			"account_id":  accountID,
			"credit_hash": creditHash,
			"cycle_hash":  cycleHash,
		},
		TTL:              openAIAutoResetAttemptTTL,
		RequireKey:       true,
		ExecutionTimeout: openAIResetIdempotencyExecutionTimeout,
	}, func(execCtx context.Context) (any, error) {
		sent = true
		dispatchCtx := withOpenAIResetDispatchTracker(withOpenAIResetUsage(execCtx, accountID, usage), &sent)
		resetResult, resetErr := s.quota.ResetCreditTargeted(dispatchCtx, accountID, candidate.ID, redeemRequestID)
		if resetErr != nil {
			if openAIResetNotSent(resetErr) {
				sent = false
			}
			return nil, resetErr
		}
		if resetResult == nil {
			return nil, infraerrors.InternalServer("OPENAI_AUTO_RESET_EMPTY_RESULT", "automatic reset returned an empty result")
		}
		switch openAIResetOutcome(resetResult.Code) {
		case "ok":
			// 幂等表只保存脱敏结果，避免 "code" 字段被脱敏，同时避免保存卡 ID。
			return openAIAutoResetConsumeResult{Outcome: "ok", WindowsReset: resetResult.WindowsReset}, nil
		case "no_credit":
			return openAIAutoResetConsumeResult{Outcome: "no_credit", WindowsReset: resetResult.WindowsReset}, nil
		case "nothing_to_reset":
			return nil, openAIResetNoopError()
		default:
			return nil, infraerrors.Conflict("OPENAI_RESET_RESULT_UNCONFIRMED", "unexpected upstream reset result")
		}
	})
	// Final writes after the claim also replace only this worker's own claim: a newer
	// row written by another worker is preserved. Confirmed provider receipts stay
	// durable in the idempotency store regardless of this state subkey.
	persistFinal := func(target *OpenAIAutoResetCreditState) error {
		stateCtx, cancelState := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelState()
		_, casErr := s.persistStateCAS(stateCtx, accountID, &claimed, target)
		return casErr
	}
	failFinal := func(target *OpenAIAutoResetCreditState, code string, cause error) error {
		stateCtx, cancelState := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelState()
		_, casErr := s.failStateCAS(stateCtx, accountID, &claimed, target, code, cause)
		return casErr
	}
	// Exits where this worker spent nothing restore the attempt evidence observed
	// after the query (not the pre-query checking snapshot) and replace the claim
	// only atomically: if another worker has replaced it, that row is preserved and
	// skipped is returned. A non-empty failCode records the exit as a failure.
	noSpendFinal := func(target *OpenAIAutoResetCreditState, failCode string, skipped error) error {
		copyOpenAIAutoResetAttempt(target, attemptState)
		stateCtx, cancelState := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelState()
		var swapped bool
		var casErr error
		if failCode != "" {
			swapped, casErr = s.failStateCAS(stateCtx, accountID, &claimed, target, failCode, skipped)
		} else {
			swapped, casErr = s.persistStateCAS(stateCtx, accountID, &claimed, target)
		}
		if casErr == nil && !swapped {
			return skipped
		}
		return casErr
	}
	if err != nil {
		resetting.RetryAfter = time.Now().Add(openAIResetRetryInterval).UTC().Format(time.RFC3339Nano)
		// 另一个实例已持有同一周期的兑换时保持 resetting，等待下一轮读取同一
		// 幂等结果；不能把并发冲突误报成上游消费失败，更不能改选下一张卡。
		reason := infraerrors.Reason(err)
		if openAIResetNotSent(err) || reason == "OPENAI_RESET_NOTHING_TO_RESET" {
			resetting.Status = OpenAIAutoResetStatusAvailable
			resetting.ErrorCode = reason
			resetting.LastResultAt = time.Now().UTC().Format(time.RFC3339)
			return noSpendFinal(resetting, "", nil)
		}
		if reason == infraerrors.Reason(ErrIdempotencyInProgress) {
			if state != nil && state.Status == OpenAIAutoResetStatusResetting {
				if startedAt, parseErr := time.Parse(time.RFC3339, state.CheckedAt); parseErr == nil && time.Since(startedAt) > 2*time.Minute {
					s.recordAudit(accountID, assessment, available, "failed", 0, "RESET_RESULT_UNCONFIRMED")
					return failFinal(resetting, "RESET_RESULT_UNCONFIRMED", err)
				}
			}
			return nil
		}
		if reason == infraerrors.Reason(ErrIdempotencyRetryBackoff) {
			if !priorUnconfirmedAttempt {
				resetting.Status = OpenAIAutoResetStatusFailed
				resetting.ErrorCode = reason
				resetting.LastResultAt = time.Now().UTC().Format(time.RFC3339)
				return noSpendFinal(resetting, "", nil)
			}
			return nil
		}
		s.recordAudit(accountID, assessment, available, "failed", 0, reason)
		if !sent {
			return noSpendFinal(resetting, reason, err)
		}
		// The request may have reached upstream: always record this ambiguous attempt.
		return failFinal(resetting, reason, err)
	}

	consumeResult := decodeOpenAIAutoResetConsumeResult(result.Data)
	switch openAIResetOutcome(consumeResult.Outcome) {
	case "no_credit":
		noCreditAt := time.Now().UTC().Format(time.RFC3339)
		noCredit := &OpenAIAutoResetCreditState{
			Status:            OpenAIAutoResetStatusNoCredit,
			TriggerWindow:     assessment.triggerWindow,
			AvailableCount:    0,
			CheckedAt:         noCreditAt,
			LastResultAt:      noCreditAt,
			ErrorCode:         "NO_RESET_CREDIT",
			AttemptCycleHash:  cycleHash,
			AttemptCreditHash: creditHash,
			// A no-credit reply to this attempt does not resolve an earlier unconfirmed
			// one; carry the uncertainty observed after the query, not before it.
			AttemptUnconfirmed: attemptState.AttemptUnconfirmed || attemptState.Status == OpenAIAutoResetStatusResetting,
		}
		s.recordAudit(accountID, assessment, available, "no_credit", 0, noCredit.ErrorCode)
		stateCtx, cancelState := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelState()
		_, casErr := s.persistStateCAS(stateCtx, accountID, &claimed, noCredit)
		return casErr
	case "ok":
	default:
		s.recordAudit(accountID, assessment, available, "failed", 0, "OPENAI_RESET_RESULT_UNCONFIRMED")
		return failFinal(resetting, "OPENAI_RESET_RESULT_UNCONFIRMED", nil)
	}
	postCtx, cancelPost := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	post := RunOpenAIQuotaResetPostProcess(postCtx, accountID, s.quota, s.recoverer, s.accountRepo.GetByID)
	cancelPost()
	if !post.AccountStateRecovered || post.WarningCode != "" {
		code := post.WarningCode
		if code == "" {
			code = OpenAIQuotaResetWarningAccountRecoveryFailed
		}
		s.recordAudit(accountID, assessment, available, "recovery_failed", consumeResult.WindowsReset, code)
		return failFinal(resetting, code, nil)
	}

	successAt := time.Now().UTC().Format(time.RFC3339)
	success := &OpenAIAutoResetCreditState{
		Status:            OpenAIAutoResetStatusSuccess,
		TriggerWindow:     assessment.triggerWindow,
		AvailableCount:    max(0, available-1),
		CheckedAt:         successAt,
		LastResultAt:      successAt,
		AttemptCycleHash:  cycleHash,
		AttemptCreditHash: creditHash,
	}
	if post.Quota != nil && post.Quota.RateLimitResetCredits != nil {
		success.AvailableCount = post.Quota.RateLimitResetCredits.AvailableCount
	}
	if err := persistFinal(success); err != nil {
		return err
	}
	s.recordAudit(accountID, assessment, available, "success", consumeResult.WindowsReset, "")
	slog.Info("openai_auto_reset_credit_success",
		"account_id", accountID,
		"trigger_window", assessment.triggerWindow,
		"threshold_5h", assessment.threshold5h,
		"threshold_7d", assessment.threshold7d,
		"utilization_5h", assessment.utilization5h,
		"utilization_7d", assessment.utilization7d,
		"windows_reset", consumeResult.WindowsReset,
	)
	return nil
}

// "code" is redacted by the generic idempotency store as an OAuth secret key.
// Store the verified, non-sensitive outcome under "outcome".
type openAIAutoResetConsumeResult struct {
	Outcome      string `json:"outcome"`
	WindowsReset int    `json:"windows_reset"`
}

func decodeOpenAIAutoResetConsumeResult(value any) openAIAutoResetConsumeResult {
	if typed, ok := value.(openAIAutoResetConsumeResult); ok {
		return typed
	}
	raw, _ := json.Marshal(value)
	var decoded openAIAutoResetConsumeResult
	_ = json.Unmarshal(raw, &decoded)
	return decoded
}

func (s *OpenAIQuotaAutoResetService) assessExtra(account *Account, config OpenAIAutoResetCreditConfig, now time.Time) openAIAutoResetAssessment {
	utilization5h, _ := resolveOpenAIQuotaUtilization(account.Extra, "5h", now)
	utilization7d, _ := resolveOpenAIQuotaUtilization(account.Extra, "7d", now)
	return s.buildAssessment(account, config, utilization5h, utilization7d)
}

func (s *OpenAIQuotaAutoResetService) assessUsage(usage *OpenAIQuotaUsage, account *Account, config OpenAIAutoResetCreditConfig, now time.Time) openAIAutoResetAssessment {
	updates := buildOpenAIAutoResetUsageUpdates(usage, now)
	utilization5h := readOpenAIQuotaUsedPercent(updates, "5h") / 100
	utilization7d := readOpenAIQuotaUsedPercent(updates, "7d") / 100
	return s.buildAssessment(account, config, utilization5h, utilization7d)
}

func (s *OpenAIQuotaAutoResetService) buildAssessment(account *Account, config OpenAIAutoResetCreditConfig, utilization5h, utilization7d float64) openAIAutoResetAssessment {
	assessment := openAIAutoResetAssessment{
		utilization5h: utilization5h,
		utilization7d: utilization7d,
		threshold5h:   config.Threshold5h,
		threshold7d:   config.Threshold7d,
	}
	// Fork policy: 5h can never authorize a reset credit; auto_reset_credit_5h_disabled
	// only narrows when a 5h pause asks for a credit check.
	reset7d := !config.Disabled7d && openAIResetWeeklyThresholdReached(utilization7d, config.Threshold7d)
	assessment.resetReached = reset7d
	assessment.triggerWindow = joinOpenAIAutoResetWindows(false, reset7d)

	pause5h, pause7d := resolveOpenAIQuotaAutoPauseThresholds(context.Background(), account)
	if s.settings != nil {
		pause5h, pause7d = resolveOpenAIQuotaAutoPauseThresholds(
			withOpenAIQuotaAutoPauseSettings(context.Background(), s.settings.GetOpenAIQuotaAutoPauseSettings(context.Background())),
			account,
		)
	}
	pauseReached5h := !config.Disabled5h && !resolveAccountExtraBool(account.Extra, "auto_pause_5h_disabled") && pause5h > 0 && utilization5h >= pause5h
	pauseReached7d := !config.Disabled7d && !resolveAccountExtraBool(account.Extra, "auto_pause_7d_disabled") && pause7d > 0 && utilization7d >= pause7d
	assessment.pauseReached = pauseReached5h || pauseReached7d || assessment.resetReached
	if assessment.triggerWindow == "" {
		assessment.triggerWindow = joinOpenAIAutoResetWindows(pauseReached5h, pauseReached7d)
	}
	return assessment
}

func joinOpenAIAutoResetWindows(fiveHour, sevenDay bool) string {
	switch {
	case fiveHour && sevenDay:
		return "5h+7d"
	case fiveHour:
		return "5h"
	case sevenDay:
		return "7d"
	default:
		return ""
	}
}

func buildOpenAIAutoResetUsageUpdates(usage *OpenAIQuotaUsage, now time.Time) map[string]any {
	if usage == nil || usage.RateLimit == nil {
		return nil
	}
	rateLimit := usage.RateLimit
	snapshot := &OpenAICodexUsageSnapshot{UpdatedAt: now.UTC().Format(time.RFC3339)}
	applyWindow := func(window *OpenAIRateLimitWindow, primary bool) {
		if window == nil {
			return
		}
		used := window.UsedPercent
		resetAfter := openAIRateLimitWindowResetAfterSeconds(window, now)
		var windowMinutes *int
		if window.LimitWindowSeconds > 0 {
			minutes := int(window.LimitWindowSeconds / 60)
			windowMinutes = &minutes
		}
		if primary {
			snapshot.PrimaryUsedPercent = &used
			snapshot.PrimaryResetAfterSeconds = &resetAfter
			snapshot.PrimaryWindowMinutes = windowMinutes
		} else {
			snapshot.SecondaryUsedPercent = &used
			snapshot.SecondaryResetAfterSeconds = &resetAfter
			snapshot.SecondaryWindowMinutes = windowMinutes
		}
	}
	applyWindow(rateLimit.PrimaryWindow, true)
	applyWindow(rateLimit.SecondaryWindow, false)
	return buildCodexUsageExtraUpdates(snapshot, now)
}

func (s *OpenAIQuotaAutoResetService) persistFreshUsage(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage, now time.Time) error {
	updates := buildOpenAIAutoResetUsageUpdates(usage, now)
	if len(updates) > 0 {
		if err := s.accountRepo.UpdateExtra(ctx, accountID, updates); err != nil {
			return err
		}
		if observer, ok := s.quota.(openAIQuotaUsageAlertObserver); ok {
			observer.ObserveQuotaUsage(ctx, accountID, usage)
		}
	}
	return s.quota.CacheResetCreditsSnapshot(ctx, accountID, usage.RateLimitResetCredits)
}

func selectOpenAIAutoResetCandidate(candidates []openAIAutoResetCreditCandidate, available int, previous *OpenAIAutoResetCreditState, cycleHash string) (openAIAutoResetCreditCandidate, error) {
	if available <= 0 {
		return openAIAutoResetCreditCandidate{}, infraerrors.Conflict("OPENAI_AUTO_RESET_NO_CREDIT", "no reset credit is available")
	}
	if len(candidates) < available {
		return openAIAutoResetCreditCandidate{}, infraerrors.Conflict("OPENAI_AUTO_RESET_CREDIT_DETAILS_INCOMPLETE", "reset credit details are incomplete")
	}
	for _, candidate := range candidates {
		if _, err := time.Parse(time.RFC3339, candidate.ExpiresAt); err != nil {
			return openAIAutoResetCreditCandidate{}, infraerrors.Conflict("OPENAI_AUTO_RESET_CREDIT_EXPIRY_INVALID", "reset credit expiration is invalid")
		}
	}
	sorted := append([]openAIAutoResetCreditCandidate(nil), candidates...)
	sort.SliceStable(sorted, func(i, j int) bool {
		left, leftErr := time.Parse(time.RFC3339, sorted[i].ExpiresAt)
		right, rightErr := time.Parse(time.RFC3339, sorted[j].ExpiresAt)
		if leftErr != nil {
			return false
		}
		if rightErr != nil {
			return true
		}
		return left.Before(right)
	})
	if previous != nil && previous.AttemptCycleHash == cycleHash && previous.AttemptCreditHash != "" {
		for _, candidate := range sorted {
			if shortOpenAIAutoResetHash(candidate.ID) == previous.AttemptCreditHash {
				if strings.TrimSpace(candidate.ID) == "" {
					break
				}
				return candidate, nil
			}
		}
		return openAIAutoResetCreditCandidate{}, infraerrors.Conflict("OPENAI_AUTO_RESET_ORIGINAL_CREDIT_UNAVAILABLE", "the original reset credit cannot be confirmed; refusing to switch credits")
	}
	if len(sorted) == 0 || strings.TrimSpace(sorted[0].ID) == "" {
		return openAIAutoResetCreditCandidate{}, infraerrors.Conflict("OPENAI_AUTO_RESET_CREDIT_ID_MISSING", "the earliest reset credit has no official id")
	}
	return sorted[0], nil
}

func openAIAutoResetCycleSeed(usage *OpenAIQuotaUsage) string {
	if usage == nil || usage.RateLimit == nil {
		return "5h:0|7d:0"
	}
	var fiveHour, sevenDay int64
	for _, window := range []*OpenAIRateLimitWindow{usage.RateLimit.PrimaryWindow, usage.RateLimit.SecondaryWindow} {
		if window == nil {
			continue
		}
		resetAt := window.ResetAt
		if resetAt <= 0 {
			resetAt = usage.FetchedAt + window.ResetAfterSeconds
		}
		if window.LimitWindowSeconds <= 6*60*60 {
			fiveHour = resetAt
		} else {
			sevenDay = resetAt
		}
	}
	return fmt.Sprintf("5h:%d|7d:%d", fiveHour, sevenDay)
}

func shortOpenAIAutoResetHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:12])
}

func openAIAutoResetSnapshotStale(extra map[string]any, now time.Time) bool {
	if len(extra) == 0 {
		return true
	}
	raw, ok := extra["codex_usage_updated_at"]
	if !ok {
		return true
	}
	updatedAt, err := parseTime(fmt.Sprint(raw))
	return err != nil || now.Sub(updatedAt) >= openAIAutoResetSnapshotTTL
}

func openAIAutoResetStateFromExtra(extra map[string]any) *OpenAIAutoResetCreditState {
	if len(extra) == 0 {
		return nil
	}
	raw, ok := extra[OpenAIAutoResetCreditStateExtraKey]
	if !ok || raw == nil {
		return nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var state OpenAIAutoResetCreditState
	if err := json.Unmarshal(encoded, &state); err != nil || state.Status == "" {
		return nil
	}
	return &state
}

// openAIAutoResetNoCreditConfirmed 报告账号在状态有效期内已被确认无卡。
func openAIAutoResetNoCreditConfirmed(state *OpenAIAutoResetCreditState, now time.Time) bool {
	return state != nil && state.Status == OpenAIAutoResetStatusNoCredit && !openAIAutoResetStateStale(state, now)
}

// openAIAutoResetQueryFailureBackoffActive 报告查询阶段刚失败、仍在重试间隔内。
// 只覆盖查询、快照写入、卡明细缺失；兑换阶段由 RetryAfter 限制重试间隔。
func openAIAutoResetQueryFailureBackoffActive(state *OpenAIAutoResetCreditState, now time.Time) bool {
	if state == nil || state.Status != OpenAIAutoResetStatusFailed {
		return false
	}
	switch state.ErrorCode {
	case "RESET_CREDIT_QUERY_FAILED", "USAGE_SNAPSHOT_WRITE_FAILED", "RESET_CREDIT_DETAILS_UNAVAILABLE", OpenAIQuotaResetWarningAccountRecoveryFailed:
	default:
		return false
	}
	failedAt, err := time.Parse(time.RFC3339, state.LastResultAt)
	if err != nil {
		return false
	}
	elapsed := now.Sub(failedAt)
	return elapsed >= 0 && elapsed < openAIAutoResetQueryFailureRetryAfter
}

func openAIAutoResetStateStale(state *OpenAIAutoResetCreditState, now time.Time) bool {
	if state == nil || state.CheckedAt == "" {
		return true
	}
	checkedAt, err := time.Parse(time.RFC3339, state.CheckedAt)
	return err != nil || now.Sub(checkedAt) >= openAIAutoResetSnapshotTTL
}

func stateAvailableCount(state *OpenAIAutoResetCreditState) int {
	if state == nil {
		return 0
	}
	return state.AvailableCount
}

func copyOpenAIAutoResetAttempt(target, source *OpenAIAutoResetCreditState) {
	if target == nil || source == nil {
		return
	}
	target.AttemptCycleHash = source.AttemptCycleHash
	target.AttemptCreditHash = source.AttemptCreditHash
	target.AttemptUnconfirmed = source.AttemptUnconfirmed || source.Status == OpenAIAutoResetStatusResetting
}

// openAIAutoResetRawState returns the stored state subkey exactly as read, so a
// compare-and-swap matches legacy rows carrying fields the struct does not know.
// A missing key or JSON null is reported as nil.
func openAIAutoResetRawState(extra map[string]any) any {
	if extra == nil {
		return nil
	}
	return normalizeOpenAIAutoResetExpected(extra[OpenAIAutoResetCreditStateExtraKey])
}

// normalizeOpenAIAutoResetExpected maps every spelling of "no state" (untyped nil,
// a typed nil pointer, anything encoding to JSON null) to an untyped nil, which
// CompareAndSwapExtraKey matches against a missing key or JSON null.
func normalizeOpenAIAutoResetExpected(expected any) any {
	if expected == nil {
		return nil
	}
	if typed, ok := expected.(*OpenAIAutoResetCreditState); ok && typed == nil {
		return nil
	}
	if encoded, err := json.Marshal(expected); err == nil && string(encoded) == "null" {
		return nil
	}
	return expected
}

// canonicalOpenAIAutoResetJSON decodes a value's JSON encoding into generic form so
// two spellings of the same document compare equal.
func canonicalOpenAIAutoResetJSON(value any) (any, error) {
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

// stateUnchanged rereads the account and reports whether the stored auto-reset state
// subkey still equals expected (canonical JSON; nil matches a missing key or null).
func (s *OpenAIQuotaAutoResetService) stateUnchanged(ctx context.Context, accountID int64, expected any) (bool, error) {
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return false, err
	}
	latest, err := canonicalOpenAIAutoResetJSON(openAIAutoResetRawState(account.Extra))
	if err != nil {
		return false, err
	}
	want, err := canonicalOpenAIAutoResetJSON(normalizeOpenAIAutoResetExpected(expected))
	if err != nil {
		return false, err
	}
	return reflect.DeepEqual(latest, want), nil
}

// persistStateCAS writes next only while the stored state still equals expected,
// as one repository operation. expected is either a state this worker observed or
// wrote, or the raw stored value (nil for a missing key or JSON null). It reports
// false (with a nil error) when another worker has replaced the state, in which
// case that newer row is preserved.
func (s *OpenAIQuotaAutoResetService) persistStateCAS(ctx context.Context, accountID int64, expected any, next *OpenAIAutoResetCreditState) (bool, error) {
	if next == nil {
		return false, nil
	}
	expected = normalizeOpenAIAutoResetExpected(expected)
	if cas, ok := s.accountRepo.(openAIAutoResetStateCASRepo); ok {
		return cas.CompareAndSwapExtraKey(ctx, accountID, OpenAIAutoResetCreditStateExtraKey, expected, next)
	}
	// Minimal repositories without CAS (test stubs) get a best-effort reread.
	owned, err := s.stateUnchanged(ctx, accountID, expected)
	if err != nil || !owned {
		return false, err
	}
	return true, s.persistState(ctx, accountID, next)
}

// failStateCAS records a failure guarded by persistStateCAS. On conflict it returns
// (false, nil) without logging a failure for the row it did not write.
func (s *OpenAIQuotaAutoResetService) failStateCAS(ctx context.Context, accountID int64, expected any, target *OpenAIAutoResetCreditState, code string, cause error) (bool, error) {
	if target == nil {
		target = &OpenAIAutoResetCreditState{}
	}
	if strings.TrimSpace(code) == "" {
		code = "OPENAI_AUTO_RESET_FAILED"
	}
	target.Status = OpenAIAutoResetStatusFailed
	target.ErrorCode = code
	target.LastResultAt = time.Now().UTC().Format(time.RFC3339)
	swapped, err := s.persistStateCAS(ctx, accountID, expected, target)
	if err != nil || !swapped {
		return swapped, err
	}
	slog.Warn("openai_auto_reset_credit_failed",
		"account_id", accountID,
		"trigger_window", target.TriggerWindow,
		"available_count", target.AvailableCount,
		"error_code", code,
	)
	if cause != nil {
		return true, cause
	}
	return true, infraerrors.Conflict(code, "automatic reset credit operation failed")
}

func (s *OpenAIQuotaAutoResetService) persistState(ctx context.Context, accountID int64, state *OpenAIAutoResetCreditState) error {
	if state == nil {
		return nil
	}
	return s.accountRepo.UpdateExtra(ctx, accountID, map[string]any{OpenAIAutoResetCreditStateExtraKey: state})
}

func (s *OpenAIQuotaAutoResetService) recordAudit(accountID int64, assessment openAIAutoResetAssessment, available int, resultCode string, windowsReset int, errorCode string) {
	if s.audit == nil {
		return
	}
	statusCode := http.StatusOK
	if resultCode != "success" {
		statusCode = http.StatusConflict
	}
	s.audit.Record(&AuditLog{
		ActorEmail: "system",
		ActorRole:  "system",
		AuthMethod: "system",
		Action:     "system.openai.reset_credit.auto",
		Method:     "SYSTEM",
		Path:       fmt.Sprintf("/system/openai/accounts/%d/auto-reset-credit", accountID),
		StatusCode: statusCode,
		Extra: map[string]any{
			"account_id":      accountID,
			"trigger_window":  assessment.triggerWindow,
			"threshold_5h":    assessment.threshold5h,
			"threshold_7d":    assessment.threshold7d,
			"utilization_5h":  assessment.utilization5h,
			"utilization_7d":  assessment.utilization7d,
			"available_count": available,
			"result_code":     resultCode,
			"windows_reset":   windowsReset,
			"error_code":      errorCode,
		},
	})
}

var openAIAutoResetNotifierRegistry struct {
	sync.RWMutex
	service *OpenAIQuotaAutoResetService
}

func setOpenAIAutoResetNotifier(service *OpenAIQuotaAutoResetService) {
	openAIAutoResetNotifierRegistry.Lock()
	openAIAutoResetNotifierRegistry.service = service
	openAIAutoResetNotifierRegistry.Unlock()
}

func clearOpenAIAutoResetNotifier(service *OpenAIQuotaAutoResetService) {
	openAIAutoResetNotifierRegistry.Lock()
	if openAIAutoResetNotifierRegistry.service == service {
		openAIAutoResetNotifierRegistry.service = nil
	}
	openAIAutoResetNotifierRegistry.Unlock()
}

func notifyOpenAIAutoReset(accountID int64) {
	openAIAutoResetNotifierRegistry.RLock()
	service := openAIAutoResetNotifierRegistry.service
	openAIAutoResetNotifierRegistry.RUnlock()
	if service != nil {
		service.Notify(accountID)
	}
}

// openAIAutoResetSchedulerNotifiedAt 记录调度热路径最近一次为某账号发出通知的时间。
var openAIAutoResetSchedulerNotifiedAt sync.Map // accountID(int64) -> time.Time

// notifyOpenAIAutoResetFromScheduler 供调度候选过滤使用。候选过滤按请求逐账号执行，
// 每条通知都会让后台读一次账号，不做冷却时无卡或待用卡的账号会持续占满后台协程。
func notifyOpenAIAutoResetFromScheduler(accountID int64) {
	notifyOpenAIAutoResetFromSchedulerAt(accountID, time.Now())
}

func notifyOpenAIAutoResetFromSchedulerAt(accountID int64, now time.Time) bool {
	if accountID <= 0 {
		return false
	}
	if last, ok := openAIAutoResetSchedulerNotifiedAt.Load(accountID); ok {
		if lastAt, ok := last.(time.Time); ok {
			elapsed := now.Sub(lastAt)
			if elapsed >= 0 && elapsed < openAIAutoResetSchedulerNotifyCooldown {
				return false
			}
		}
	}
	openAIAutoResetSchedulerNotifiedAt.Store(accountID, now)
	notifyOpenAIAutoReset(accountID)
	return true
}
