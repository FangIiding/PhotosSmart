package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultRPCLimit        = 400
	minRPCLimit            = 60
	maxRPCLimit            = 480
	rpcWindowDuration      = 60 * time.Second
	defaultRPCCooldownBase = 15 * time.Second
	defaultRPCCooldownMax  = 120 * time.Second
	maxRetryAfter          = 10 * time.Minute
	rpcLatencyRingSize     = 128
	defaultRecoverSuccess  = 20
)

type rpcKind int

const (
	rpcCheck  rpcKind = iota // Pre-upload hash dedupe; yields to reserved commit/album share.
	rpcVerify                // Post-failure reconciliation lookup; uses reserved share.
	rpcCommit                // CreateMediaItems batch or single/LivePhoto commit.
	rpcAlbum                 // CreateAlbum / AddMediaToAlbum.
)

var (
	errRateLimited      = errors.New("触发服务端限流 (HTTP 429)")
	errServerTransient  = errors.New("服务端暂时异常")
	errRPCNotDispatched = errors.New("RPC 请求尚未发出")
)

type apiError struct {
	Status     int
	RetryAfter time.Duration
	Message    string
	Base       error
}

func (e *apiError) Error() string { return e.Message }
func (e *apiError) Unwrap() error { return e.Base }

func classifyHTTPStatus(status int, retryAfter time.Duration) error {
	switch {
	case status == http.StatusTooManyRequests:
		msg := "触发服务端限流 (HTTP 429)，已自动冷却等待"
		if retryAfter > 0 {
			secs := int(retryAfter.Round(time.Second) / time.Second)
			if secs > 0 {
				msg = fmt.Sprintf("触发服务端限流 (HTTP 429)，冷却约 %d 秒", secs)
			}
		}
		return &apiError{Status: status, RetryAfter: retryAfter, Base: errRateLimited, Message: msg}
	case status == http.StatusConflict:
		return &apiError{Status: status, Base: errConflict, Message: "提交冲突 (HTTP 409)，正在核对入库状态"}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return &apiError{Status: status, Message: fmt.Sprintf("账号授权失效或权限不足 (HTTP %d)，请检查账号状态", status)}
	case status == http.StatusNotFound:
		return &apiError{Status: status, Message: "目标资源不存在 (HTTP 404)"}
	case status >= 500:
		return &apiError{Status: status, Base: errServerTransient, Message: fmt.Sprintf("服务端暂时异常 (HTTP %d)，稍后重试", status)}
	default:
		return &apiError{Status: status, Message: fmt.Sprintf("请求被服务端拒绝 (HTTP %d)", status)}
	}
}

func parseRetryAfter(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	if secs, err := strconv.Atoi(header); err == nil {
		if secs <= 0 {
			return 0
		}
		d := time.Duration(secs) * time.Second
		if d > maxRetryAfter {
			return maxRetryAfter
		}
		return d
	}
	if ts, err := http.ParseTime(header); err == nil && ts.After(now) {
		d := ts.Sub(now)
		if d > maxRetryAfter {
			return maxRetryAfter
		}
		return d
	}
	return 0
}

type rpcClock interface {
	Now() time.Time
	Wait(ctx context.Context, until time.Time) error
}

type realRPCClock struct{}

func (realRPCClock) Now() time.Time { return time.Now() }

func (realRPCClock) Wait(ctx context.Context, until time.Time) error {
	d := time.Until(until)
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// RPCStats exposes anonymous per-account RPC rate-limiting metrics for the UI.
type RPCStats struct {
	Used          int    `json:"used"`
	Limit         int    `json:"limit"`
	Effective     int    `json:"effective"`
	Reserve       int    `json:"reserve"`
	Waiting       int    `json:"waiting"`
	CooldownUntil int64  `json:"cooldownUntil"`
	WaitReason    string `json:"waitReason"`
	RateLimits    int64  `json:"rateLimits"`
	P50Ms         int64  `json:"p50Ms"`
	P95Ms         int64  `json:"p95Ms"`
}

type rpcBudget struct {
	mu              sync.Mutex
	clock           rpcClock
	window          time.Duration
	limit           int
	effective       int
	reserveRatio    int // denominator (4 means 25% reserved)
	baseCooldown    time.Duration
	maxCooldown     time.Duration
	recoverEvery    int
	stamps          []time.Time
	nextCheck       time.Time
	nextPriority    time.Time
	cooldownUntil   time.Time
	last429Episode  time.Time
	consecutive429  int
	successSince429 int
	rateLimitHits   int64
	waiting         int
	waitReason      string
	latencies       [rpcLatencyRingSize]int64
	latIdx          int
	latCount        int
}

func newRPCBudget(limit int, clock rpcClock) *rpcBudget {
	if limit <= 0 {
		limit = defaultRPCLimit
	}
	if clock == nil {
		clock = realRPCClock{}
	}
	return &rpcBudget{
		clock:        clock,
		window:       rpcWindowDuration,
		limit:        limit,
		effective:    limit,
		reserveRatio: 10,
		baseCooldown: defaultRPCCooldownBase,
		maxCooldown:  defaultRPCCooldownMax,
		recoverEvery: defaultRecoverSuccess,
	}
}

func (b *rpcBudget) setLimit(limit int) {
	if limit <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	wasAtCap := b.effective == b.limit
	b.limit = limit
	if wasAtCap || b.effective > limit {
		b.effective = limit
	}
}

func (b *rpcBudget) effectiveReserveLocked() int {
	if b.reserveRatio <= 0 || b.effective < 4 {
		return 0
	}
	return max(1, b.effective/b.reserveRatio)
}

func (b *rpcBudget) pruneLocked(now time.Time) {
	cutoff := now.Add(-b.window)
	keep := 0
	for keep < len(b.stamps) && !b.stamps[keep].After(cutoff) {
		keep++
	}
	if keep > 0 {
		copy(b.stamps, b.stamps[keep:])
		b.stamps = b.stamps[:len(b.stamps)-keep]
	}
}

func (b *rpcBudget) waitCooldown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	isWaiting := false
	defer func() {
		if isWaiting {
			b.mu.Lock()
			b.waiting--
			if b.waiting == 0 && !b.clock.Now().Before(b.cooldownUntil) {
				b.waitReason = ""
			}
			b.mu.Unlock()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		b.mu.Lock()
		now := b.clock.Now()
		if !now.Before(b.cooldownUntil) {
			b.mu.Unlock()
			return nil
		}
		until := b.cooldownUntil
		b.waitReason = "触发 429 限流，冷却等待中"
		if !isWaiting {
			b.waiting++
			isWaiting = true
		}
		b.mu.Unlock()
		if err := b.clock.Wait(ctx, until); err != nil {
			return err
		}
	}
}

func (b *rpcBudget) acquire(ctx context.Context, kind rpcKind) (time.Time, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	isWaiting := false
	defer func() {
		if isWaiting {
			b.mu.Lock()
			b.waiting--
			if b.waiting == 0 && !b.clock.Now().Before(b.cooldownUntil) {
				b.waitReason = ""
			}
			b.mu.Unlock()
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return time.Time{}, err
		}
		b.mu.Lock()
		now := b.clock.Now()
		b.pruneLocked(now)

		if now.Before(b.cooldownUntil) {
			until := b.cooldownUntil
			b.waitReason = "触发 429 限流，冷却等待中"
			if !isWaiting {
				b.waiting++
				isWaiting = true
			}
			b.mu.Unlock()
			if err := b.clock.Wait(ctx, until); err != nil {
				return time.Time{}, err
			}
			continue
		}

		eff := max(1, b.effective)
		effReserve := b.effectiveReserveLocked()
		capForKind := eff
		reason := "RPC 滚动配额已满，等待释放"
		if kind == rpcCheck {
			capForKind = max(1, eff-effReserve)
			if len(b.stamps) >= capForKind && len(b.stamps) < eff {
				reason = "配额优先保留给提交与相册"
			}
		}
		if len(b.stamps) >= capForKind {
			expireAt := b.stamps[0].Add(b.window)
			if !expireAt.After(now) {
				expireAt = now.Add(time.Millisecond)
			}
			b.waitReason = reason
			if !isWaiting {
				b.waiting++
				isWaiting = true
			}
			b.mu.Unlock()
			if err := b.clock.Wait(ctx, expireAt); err != nil {
				return time.Time{}, err
			}
			continue
		}

		nextAt := b.nextPriority
		if kind == rpcCheck {
			nextAt = b.nextCheck
		}
		if now.Before(nextAt) {
			b.waitReason = "RPC 平滑调度排队中"
			if !isWaiting {
				b.waiting++
				isWaiting = true
			}
			b.mu.Unlock()
			if err := b.clock.Wait(ctx, nextAt); err != nil {
				return time.Time{}, err
			}
			continue
		}

		b.stamps = append(b.stamps, now)
		if kind == rpcCheck {
			checkCap := max(1, eff-effReserve)
			b.nextCheck = now.Add(b.window / time.Duration(checkCap))
		} else {
			b.nextPriority = now.Add(b.window / time.Duration(eff))
		}
		if isWaiting {
			b.waiting--
			isWaiting = false
		}
		if b.waiting == 0 {
			b.waitReason = ""
		}
		b.mu.Unlock()
		return now, nil
	}
}

func (b *rpcBudget) onRateLimit(dispatchedAt time.Time, retryAfter time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock.Now()
	b.rateLimitHits++

	if b.last429Episode.IsZero() || dispatchedAt.After(b.last429Episode) {
		b.last429Episode = now
		b.consecutive429++
		b.successSince429 = 0
		minEff := max(1, b.limit/4)
		b.effective = max(minEff, b.effective*3/4)
	}

	wait := retryAfter
	if wait <= 0 {
		shift := min(max(0, b.consecutive429-1), 3)
		wait = b.baseCooldown << shift
		if wait > b.maxCooldown {
			wait = b.maxCooldown
		}
	}
	if wait > maxRetryAfter {
		wait = maxRetryAfter
	}
	until := now.Add(wait)
	if until.After(b.cooldownUntil) {
		b.cooldownUntil = until
	}
	b.waitReason = "触发 429 限流，冷却等待中"
}

func (b *rpcBudget) onSuccess(latency time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ms := latency.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	b.latencies[b.latIdx] = ms
	b.latIdx = (b.latIdx + 1) % rpcLatencyRingSize
	if b.latCount < rpcLatencyRingSize {
		b.latCount++
	}

	now := b.clock.Now()
	if b.effective < b.limit && !now.Before(b.cooldownUntil) {
		b.successSince429++
		if b.successSince429 >= max(1, b.recoverEvery) {
			step := max(1, b.limit/10)
			b.effective = min(b.limit, b.effective+step)
			b.successSince429 = 0
			if b.effective >= b.limit {
				b.consecutive429 = 0
			}
		}
	}
}

func (b *rpcBudget) stats() RPCStats {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock.Now()
	b.pruneLocked(now)

	var cooldown int64
	reason := b.waitReason
	if now.Before(b.cooldownUntil) {
		cooldown = b.cooldownUntil.Unix()
		if reason == "" {
			reason = "触发 429 限流，冷却等待中"
		}
	} else if b.waiting == 0 {
		reason = ""
	}

	var p50, p95 int64
	if b.latCount > 0 {
		samples := make([]int64, b.latCount)
		copy(samples, b.latencies[:b.latCount])
		sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
		p50 = samples[(len(samples)-1)*50/100]
		p95 = samples[(len(samples)-1)*95/100]
	}

	return RPCStats{
		Used:          len(b.stamps),
		Limit:         b.limit,
		Effective:     b.effective,
		Reserve:       b.effectiveReserveLocked(),
		Waiting:       b.waiting,
		CooldownUntil: cooldown,
		WaitReason:    reason,
		RateLimits:    b.rateLimitHits,
		P50Ms:         p50,
		P95Ms:         p95,
	}
}

type rpcBudgetRegistry struct {
	mu           sync.Mutex
	defaultLimit int
	accounts     map[string]*rpcBudget
}

var rpcRegistry = &rpcBudgetRegistry{
	defaultLimit: defaultRPCLimit,
	accounts:     map[string]*rpcBudget{},
}

func normalizeRPCAccount(account string) string {
	return strings.ToLower(strings.TrimSpace(account))
}

func rpcBudgetFor(account string) *rpcBudget {
	key := normalizeRPCAccount(account)
	if key == "" {
		return nil
	}
	rpcRegistry.mu.Lock()
	defer rpcRegistry.mu.Unlock()
	if b, ok := rpcRegistry.accounts[key]; ok {
		return b
	}
	limit := rpcRegistry.defaultLimit
	if limit <= 0 {
		limit = defaultRPCLimit
	}
	b := newRPCBudget(limit, nil)
	rpcRegistry.accounts[key] = b
	return b
}

func rpcStatsFor(account string) RPCStats {
	key := normalizeRPCAccount(account)
	rpcRegistry.mu.Lock()
	limit := rpcRegistry.defaultLimit
	if limit <= 0 {
		limit = defaultRPCLimit
	}
	b := rpcRegistry.accounts[key]
	rpcRegistry.mu.Unlock()
	if b == nil {
		reserve := 0
		if limit >= 4 {
			reserve = max(1, limit/10)
		}
		return RPCStats{
			Limit:     limit,
			Effective: limit,
			Reserve:   reserve,
		}
	}
	return b.stats()
}

func setGlobalRPCLimit(limit int) {
	if limit < minRPCLimit || limit > maxRPCLimit {
		return
	}
	rpcRegistry.mu.Lock()
	rpcRegistry.defaultLimit = limit
	budgets := make([]*rpcBudget, 0, len(rpcRegistry.accounts))
	for _, b := range rpcRegistry.accounts {
		budgets = append(budgets, b)
	}
	rpcRegistry.mu.Unlock()
	for _, b := range budgets {
		b.setLimit(limit)
	}
}
