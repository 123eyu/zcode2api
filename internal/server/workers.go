package server

import (
	"context"
	"fmt"
	rand "math/rand/v2"
	"time"
	"zcode2api/internal/server/fault"
	"zcode2api/internal/server/shared"
)

func (a *App) startWorkers() {
	for i, v := range a.rows("SELECT id FROM accounts ORDER BY created_at") {
		a.scheduleNext(shared.Str(shared.Obj(v)["id"]), time.Duration(i)*300*time.Millisecond)
	}
	a.restoreOAuth()
	a.startDailyClaims()
	a.startProxyHealthProbes()
	a.startBalanceSnapshotCleanup()
	a.startUsageLogCleanup()
	a.startUpdateBackupCleanup()
	a.background(func() {
		t := time.NewTimer(0)
		defer t.Stop()
		for {
			select {
			case <-a.ctx.Done():
				return
			case <-a.pollWake:
			case <-t.C:
			}
			t.Stop()
			limit := max(1, int(shared.Integer(a.configValue("poll_concurrency"))))
			now, next := shared.NowMS(), int64(0)
			a.mu.Lock()
			active := len(a.polling)
			ids := []string{}
			for id, due := range a.pollDue {
				if a.polling[id] {
					continue
				}
				if due <= now && active < limit {
					a.polling[id] = true
					delete(a.pollDue, id)
					ids = append(ids, id)
					active++
				} else if next == 0 || due < next {
					next = due
				}
			}
			a.mu.Unlock()
			// Full workers wake us when they finish; an empty queue needs no timer.
			if active < limit && next > 0 {
				t.Reset(max(time.Until(time.UnixMilli(next)), time.Millisecond))
			}
			for _, id := range ids {
				a.background(func() {
					defer func() { a.mu.Lock(); delete(a.polling, id); a.mu.Unlock(); shared.Wake(a.pollWake) }()
					a.pollAccount(a.ctx, id)
				})
			}
		}
	})
}

func (a *App) pollAccount(ctx context.Context, id string) {
	r := a.account(id)
	if r == nil || r["status"] == "disabled" {
		return
	}
	tokens := a.accountTokens(r)
	a.cookieNotice(r, tokens)
	if r["status"] == "web_only" {
		defer a.scheduleNext(id, max(time.Second, time.Duration(shared.Num(a.configValue("web_only_ping_min"))*float64(time.Minute))))
		if res, e := a.customer(ctx, r, tokens["web_jwt"]); e == nil && res.OK {
			a.updateAccountStatusIfCurrent(r, nil, shared.M{"last_ok_at": shared.NowMS(), "last_error": nil})
		} else {
			a.updateAccountStatusIfCurrent(r, nil, shared.M{"last_error": "网页会话检查失败"})
		}
		return
	}
	if tokens["zcode_jwt"] == "" {
		a.scheduleNext(id, a.balancePollInterval())
		return
	}
	_, _ = a.checkAccountBalance(ctx, r, false)
}

func (a *App) balancePollInterval() time.Duration {
	cfg := a.config("poll_interval_sec", "poll_jitter_sec")
	return max(time.Second, time.Duration((shared.Num(cfg["poll_interval_sec"])+rand.Float64()*shared.Num(cfg["poll_jitter_sec"]))*float64(time.Second)))
}

// Manual verification bypasses the short balance cache. Both entry points
// apply the same evidence and schedule the next balance check.
func (a *App) checkAccountBalance(ctx context.Context, r shared.M, fresh bool) (shared.M, error) {
	id := shared.Str(r["id"])
	a.mu.Lock()
	previousDue := a.pollDue[id]
	a.mu.Unlock()
	delay := a.balancePollInterval()
	defer func() {
		if ctx.Err() != nil {
			return
		}
		a.mu.Lock()
		// Preserve explicit refreshes queued while the balance call was in flight.
		if a.pollDue[id] == previousDue {
			a.pollDue[id] = shared.NowMS() + delay.Milliseconds()
			shared.Wake(a.pollWake)
		}
		a.mu.Unlock()
	}()
	b, err := a.sharedBalance(ctx, r, fresh)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	changed := func() shared.M {
		return shared.M{"ok": false, "status": a.account(id)["status"], "reason": "账号已更新，请重新验证"}
	}
	if err == nil && shared.Truth(b["ok"]) {
		if !a.applyBalance(r, b, true) {
			return changed(), nil
		}
		result := shared.M{"ok": true, "status": "active"}
		if fresh {
			delete(b, "_balance_scope")
			delete(b, "_balance_generation")
			delete(b, "_balance_sequence")
			result["balance"] = b
		}
		return result, nil
	}
	failure := &fault.Failure{Kind: shared.Str(b["failure_kind"]), Code: shared.Str(b["error_code"]), Status: int(shared.Integer(b["httpStatus"])), RetryAfter: shared.Ms(b["retry_after_ms"])}
	if err != nil {
		failure = upstreamRequestFailure(ctx, err)
		if failure.Code == "balance_context_changed" {
			delay = time.Second
			return changed(), nil
		}
	}
	reason := shared.Str(shared.Fallback(b["reason"], fault.ConciseFailureMessage(failure)))
	if failure.Status > 0 && !shared.Truth(b["authFailed"]) {
		reason = fmt.Sprintf("余额检查 HTTP %d（%s）：%s", failure.Status, failure.Code, reason)
	}
	fields := shared.M{"last_error": reason}
	streak := shared.Integer(r["fail_streak"]) + 1
	switch {
	case shared.Truth(b["authFailed"]):
		fields["status"], fields["fail_streak"] = "needs_relogin", streak
	case failure.Kind == "rate_limit" || failure.Kind == "account_risk":
		delay = max(delay, failure.RetryAfter)
	default:
		fields["fail_streak"] = streak
		delay = max(failure.RetryAfter, min(time.Hour, delay*time.Duration(1<<min(streak, 6))))
	}
	if !a.updateAccountStatusIfCurrent(r, b, fields) {
		return changed(), nil
	}
	if !fresh && fields["status"] == "needs_relogin" {
		_, _ = a.startOAuth(ctx, a.accountLoginProvider(r), id, false)
	}
	if fresh {
		return shared.M{"ok": false, "status": a.account(id)["status"], "reason": reason}, nil
	}
	return nil, nil
}

func (a *App) cookieNotice(r shared.M, tokens map[string]string) {
	expiry := shared.Integer(r["web_cookie_expires_at"])
	if expiry <= 0 || tokens["web_jwt"] == "" {
		return
	}
	left := expiry - shared.NowMS()
	stage := ""
	switch {
	case left <= 0:
		stage = "expired"
	case left <= 86400000:
		stage = "day"
	case left <= 7*86400000:
		stage = "week"
	}
	if stage == "" {
		return
	}
	key := "cookie_notice:" + shared.Str(r["id"])
	state := shared.Obj(a.setting(key, shared.M{}))
	if shared.Integer(state["expiry"]) != expiry {
		state = shared.M{"expiry": expiry}
	}
	if state[stage] == nil {
		state[stage] = shared.NowMS()
		_ = a.setSetting(key, state)
		a.log.Printf("账号 %s 的网页会话到期提醒: %s", shared.Str(r["label"]), stage)
	}
}
