package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	alertTitle     = "⚠️ Find-Score 监控异常"
	riskTitle      = "⚠️ Find-Score 风控告警"
	recoveryTitle  = "🟢 Find-Score 恢复正常"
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
		fmt.Fprintf(a.stdout, "连续失败 %d 次 · %s\n最近异常: %s\n", st.Failures, st.ErrorAt, *st.LastError)
	}
	if st.PendingRecovery != "" {
		fmt.Fprintln(a.stdout, "恢复通知待补发，将在下次查询成功时重试")
	}
	return ok, nil
}

func (st status) alert(kind string) notification {
	title, action := alertTitle, "可执行 find-score check --manual 重试。"
	if kind == alertKindRisk {
		title, action = riskTitle, "请在浏览器完成登录，再执行 find-score cookie -i 导入 Cookie。"
	}
	body := fmt.Sprintf("%s\n连续失败 %d 次", *st.LastError, st.Failures)
	if st.LastSuccess != "" {
		body += " · 上次成功 " + st.LastSuccess
	}
	return notification{Title: title, Body: body + "\n\n" + action, Urgent: true}
}

func (st status) recoveryBody(stamp string) string {
	body := "恢复时间 " + stamp
	if st.Failures > 0 {
		body += fmt.Sprintf("\n此前连续失败 %d 次", st.Failures)
	}
	if st.LastError != nil {
		first, _, _ := strings.Cut(*st.LastError, "\n")
		body += " · " + inline(first, 180)
	}
	return body
}

func (st *status) update(ctx context.Context, c config, failure error, now time.Time, send notifyFunc, logf func(string, ...any)) {
	stamp := now.Format(time.DateTime)
	seconds := float64(now.Unix())
	var msg notification
	kind := alertKindError
	if failure == nil {
		body := st.PendingRecovery
		if st.State == "UNHEALTHY" && st.Notified > 0 {
			body = st.recoveryBody(stamp)
		}
		*st = status{State: "HEALTHY", LastSuccess: stamp, ErrorAt: st.ErrorAt, Account: st.Account, PendingRecovery: body}
		if body == "" {
			return
		}
		msg = notification{Title: recoveryTitle, Body: body}
	} else {
		if st.State != "UNHEALTHY" {
			st.Failures, st.Notified, st.AlertKind = 0, 0, ""
		}
		reason, _, _ := strings.Cut(failure.Error(), "\n")
		if errors.Is(failure, verification) {
			kind, reason = alertKindRisk, "教务系统需要人工验证"
		} else if isPathError(failure) {
			reason = "本地数据文件读写失败，请检查运行目录和文件权限"
		} else if _, ok := errors.AsType[*os.LinkError](failure); ok {
			reason = "本地数据文件更新失败，请检查运行目录和磁盘空间"
		}
		reason = inline(reason, 240)
		st.State, st.ErrorAt, st.LastError = "UNHEALTHY", stamp, &reason
		st.Failures++
		if !st.shouldAlert(c, kind, seconds) {
			return
		}
		msg = st.alert(kind)
	}

	if err := send(ctx, msg); err != nil {
		if logf != nil && ctx.Err() == nil {
			logf("%s发送失败: %v", msg.Title, err)
		}
		return
	}
	st.PendingRecovery = ""
	if failure != nil {
		st.Notified, st.AlertKind = seconds, kind
	}
	if logf != nil {
		logf("已发送%s", msg.Title)
	}
}

func (st status) shouldAlert(c config, kind string, seconds float64) bool {
	if kind == alertKindRisk && (st.Notified <= 0 || st.AlertKind != alertKindRisk) {
		return true
	}
	if st.Notified <= 0 {
		return st.Failures >= c.Threshold
	}
	// A large backward clock change must not mute future alerts indefinitely.
	elapsed := seconds - st.Notified
	return elapsed < -maxFutureSkew.Seconds() || elapsed >= c.Cooldown*3600
}
