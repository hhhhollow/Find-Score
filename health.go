package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	alertTitle     = "⚠️ Find-Score 监控异常"
	riskTitle      = "⚠️ Find-Score 风控告警"
	alertKindError = "error"
	alertKindRisk  = "risk"
	maxFutureSkew  = 5 * time.Minute
)

var statusTimeLayouts = []string{
	time.DateTime,
	time.RFC3339,
	"2006-01-02T15:04:05",
}

type status struct {
	State           string  `json:"status"`
	LastSuccess     string  `json:"last_success_at,omitempty"`
	LastError       *string `json:"last_error"`
	ErrorAt         string  `json:"last_error_at,omitempty"`
	Failures        int     `json:"consecutive_failures"`
	Notified        float64 `json:"last_error_notified_at"`
	AlertKind       string  `json:"last_alert_type,omitempty"`
	PendingRecovery string  `json:"pending_recovery,omitempty"`
	Account         string  `json:"account,omitempty"`
}

func (a *app) loadStatus() (status, error) {
	var st status
	err := readJSON(a.path(statusFile), &st)
	if errors.Is(err, os.ErrNotExist) {
		return status{}, nil
	}
	if err != nil {
		return status{}, err
	}
	if st.State != "HEALTHY" && st.State != "UNHEALTHY" {
		return status{}, errors.New("健康状态文件缺少有效 status 字段")
	}
	if st.Failures < 0 {
		return status{}, errors.New("健康状态文件包含无效连续失败次数")
	}
	return st, nil
}

func (a *app) loadStatusForCheck() (status, error) {
	st, err := a.loadStatus()
	if err != nil && !isPathError(err) {
		a.logf("健康状态文件损坏，将重新建立记录")
		return status{}, nil
	}
	return st, err
}

func parseStatusTime(raw string) time.Time {
	for _, layout := range statusTimeLayouts {
		if t, err := time.ParseInLocation(layout, raw, time.Local); err == nil {
			return t
		}
	}
	return time.Time{}
}

func (st status) health(interval int, now time.Time) (string, bool) {
	state := st.State
	if state == "" {
		return "⚪ 尚无查询记录", true
	}
	if interval <= 0 {
		interval = defaultInterval
	}
	ts := parseStatusTime(st.LastSuccess)
	elapsed := now.Sub(ts)
	detail := ""
	switch {
	case ts.IsZero():
		if state == "HEALTHY" {
			return "🟡 STALE（缺少有效的上次成功时间）", false
		}
	case elapsed < -maxFutureSkew:
		return fmt.Sprintf("🟡 INVALID（上次成功时间位于未来：%s）", st.LastSuccess), false
	case elapsed.Minutes() >= float64(3*interval):
		detail = fmt.Sprintf("（距上次成功已 %.0f 分钟，阈值 %d 分钟）", elapsed.Minutes(), 3*interval)
	}
	if state != "HEALTHY" {
		return "🔴 " + state + detail, false
	}
	if detail != "" {
		return "🟡 STALE" + detail, false
	}
	return "🟢 HEALTHY", true
}

func (a *app) printHealthFor(interval int, username string) (bool, error) {
	if want := accountID(username); want != "" {
		owner, err := a.currentAccountOwner()
		if err != nil {
			fmt.Fprintln(a.stdout, "健康状态: 🔴 INVALID", err)
			return false, err
		}
		if owner != "" && owner != want {
			fmt.Fprintln(a.stdout, "健康状态: 🟡 账号已变更，等待首次查询")
			return false, nil
		}
	}
	st, err := a.loadStatus()
	if err != nil {
		fmt.Fprintf(a.stdout, "健康状态: 🔴 INVALID（%v）\n", err)
		return false, err
	}
	summary, ok := st.health(interval, time.Now())
	fmt.Fprintln(a.stdout, "健康状态:", summary)
	if st.LastSuccess != "" {
		fmt.Fprintln(a.stdout, "上次成功:", st.LastSuccess)
	}
	if st.LastError != nil {
		fmt.Fprintln(a.stdout, "最近异常:", *st.LastError)
	}
	return ok, nil
}

func recoveryBody(lastErr *string, failures int) string {
	body := "教务系统查询已恢复正常。"
	if lastErr != nil {
		first, _, _ := strings.Cut(*lastErr, "\n")
		r := []rune(first)
		body += "\n已恢复异常：" + string(r[:min(len(r), 80)])
	}
	if failures > 1 {
		body += fmt.Sprintf("\n持续异常次数：%d 次", failures)
	}
	return body
}

func (st *status) update(ctx context.Context, c config, failure error, now time.Time, send func(context.Context, notification) error, logf func(string, ...any)) {
	stamp := now.Format(time.DateTime)
	if failure == nil {
		body := st.PendingRecovery
		if st.State == "UNHEALTHY" && st.Notified > 0 {
			body = recoveryBody(st.LastError, st.Failures)
		}
		*st = status{State: "HEALTHY", LastSuccess: stamp, ErrorAt: st.ErrorAt, Account: st.Account}
		if strings.TrimSpace(body) != "" {
			if err := send(ctx, notification{Title: "🟢 Find-Score 恢复正常", Body: body}); err != nil {
				st.PendingRecovery = body
				if ctx.Err() == nil && logf != nil {
					logf("恢复通知发送失败: %v", err)
				}
			} else if logf != nil {
				logf("已发送恢复通知")
			}
		}
		return
	}
	if st.State != "UNHEALTHY" {
		st.Failures = 0
		st.Notified = 0
		st.AlertKind = ""
	}
	msg := failure.Error()
	st.State = "UNHEALTHY"
	st.ErrorAt = stamp
	st.LastError = &msg
	st.Failures++
	risk := errors.Is(failure, verification)
	escalated := risk && st.AlertKind != alertKindRisk
	seconds := float64(now.Unix())
	if st.Notified > 0 {
		elapsed := seconds - st.Notified
		// Ignore far-future notified timestamps so clock skew cannot mute alerts indefinitely.
		if !escalated && elapsed >= -maxFutureSkew.Seconds() && elapsed < c.Cooldown*3600 {
			return
		}
	} else if !risk && st.Failures < c.Threshold {
		return
	}
	title, body := alertTitle, "成绩监控运行失败："+msg+"\n若持续失败请检查网络或执行 find-score check 排查。"
	kind := alertKindError
	if risk {
		title, body = riskTitle, verification.Error()
		kind = alertKindRisk
	}
	if err := send(ctx, notification{Title: title, Body: body, Urgent: true}); err == nil {
		st.Notified = seconds
		st.AlertKind = kind
		st.PendingRecovery = ""
		if logf != nil {
			logf("已发送异常告警")
		}
	} else if ctx.Err() == nil && logf != nil {
		logf("异常告警发送失败: %v", err)
	}
}

func (a *app) check(ctx context.Context, c config, manual, always bool) error {
	wait := time.Duration(0)
	if manual {
		wait = 15 * time.Second
	}
	f, err := a.lock(ctx, wait)
	if isWouldBlock(err) {
		if manual {
			fmt.Fprintln(a.stdout, "⏳ 后台正在查询中，请稍后再试")
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	closeLog, err := a.openLog()
	if err != nil {
		return err
	}
	defer closeLog()
	if err := a.switchAccount(ctx, c.JWXT.Username, true); err != nil {
		a.logError(err)
		return err
	}
	st, err := a.loadStatusForCheck()
	if err != nil {
		a.logError(err)
		return err
	}
	s := a.newSession(nil)
	defer s.CloseIdleConnections()
	send := func(sendCtx context.Context, msg notification) error {
		return a.send(sendCtx, c, msg)
	}
	gs, err := s.fetch(ctx, c)
	var summary string
	if err == nil && ctx.Err() == nil {
		summary, err = s.compare(ctx, c, gs, always, send)
	}
	if ctx.Err() != nil {
		a.logf("收到中断信号，已取消本次查询")
		return ctx.Err()
	}
	if err != nil {
		a.logError(err)
	}
	st.update(ctx, c, err, time.Now(), send, a.logf)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if acc := accountID(c.JWXT.Username); acc != "" {
		st.Account = acc
	}
	if saveErr := saveJSON(a.path(statusFile), st); saveErr != nil {
		a.logError(saveErr)
		return errors.Join(err, saveErr)
	}
	if err != nil {
		return err
	}
	if c.Heartbeat != "" {
		host := ""
		if u, parseErr := url.Parse(c.Heartbeat); parseErr == nil {
			host = u.Hostname()
		}
		if hbErr := a.deliver(ctx, c.Heartbeat, nil); hbErr == nil {
			a.logf("已发送外部心跳 (%s)", host)
		} else if ctx.Err() != nil {
			return ctx.Err()
		} else {
			a.logf("外部心跳发送失败 (%s): %v", host, hbErr)
		}
	}
	if manual {
		fmt.Fprintln(a.stdout, summary)
	}
	return nil
}
