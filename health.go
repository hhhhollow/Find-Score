package main

import (
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

const (
	alertTitle = "⚠️ Find-Score 监控异常"
	riskTitle  = "⚠️ Find-Score 风控告警"
)

type status struct {
	State       string  `json:"status"`
	LastSuccess string  `json:"last_success_at,omitempty"`
	LastError   *string `json:"last_error"`
	ErrorAt     string  `json:"last_error_at,omitempty"`
	Failures    int     `json:"consecutive_failures"`
	Notified    float64 `json:"last_error_notified_at"`
}

func loadStatus() (status, error) {
	var st status
	err := readJSON(statusFile, &st)
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && !os.IsNotExist(err) {
		return status{}, err
	}
	if err != nil {
		return status{}, nil
	}
	return st, nil
}

func (st status) health(interval int, now time.Time) (string, bool) {
	state := st.State
	if state == "" {
		return "⚪ 尚无查询记录", true
	}
	var ts time.Time
	for _, layout := range []string{time.DateTime, time.RFC3339, "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, st.LastSuccess, time.Local); err == nil {
			ts = t
			break
		}
	}
	detail := ""
	if ts.IsZero() && state == "HEALTHY" {
		detail = "（缺少有效的上次成功时间）"
	}
	if !ts.IsZero() && now.Sub(ts).Minutes() >= float64(3*interval) {
		detail = fmt.Sprintf("（距上次成功已 %.0f 分钟，阈值 %d 分钟）", now.Sub(ts).Minutes(), 3*interval)
	}
	if detail != "" && state != "UNHEALTHY" {
		return "🟡 STALE" + detail, false
	}
	if state == "HEALTHY" {
		return "🟢 HEALTHY", true
	}
	return "🔴 " + state + detail, false
}

func printHealth(interval int) (bool, error) {
	st, err := loadStatus()
	if err != nil {
		return false, err
	}
	summary, ok := st.health(interval, time.Now())
	fmt.Println("健康状态:", summary)
	if st.LastSuccess != "" {
		fmt.Println("上次成功:", st.LastSuccess)
	}
	if st.LastError != nil {
		fmt.Println("最近异常:", *st.LastError)
	}
	return ok, nil
}

func (st *status) update(c config, failure error, now time.Time, send func(string, string) bool) {
	stamp := now.Format(time.DateTime)
	if failure == nil {
		if st.State == "UNHEALTHY" && st.Notified > 0 {
			body := "教务系统查询已恢复正常。"
			if st.LastError != nil {
				first, _, _ := strings.Cut(*st.LastError, "\n")
				r := []rune(first)
				body += "\n已恢复异常：" + string(r[:min(len(r), 80)])
			}
			if st.Failures > 1 {
				body += fmt.Sprintf("\n持续异常次数：%d 次", st.Failures)
			}
			if !send("🟢 Find-Score 恢复正常", body) {
				log.Print("恢复通知发送失败")
			}
		}
		*st = status{State: "HEALTHY", LastSuccess: stamp, ErrorAt: st.ErrorAt}
		return
	}
	if st.State != "UNHEALTHY" {
		st.Failures = 0
		st.Notified = 0
	}
	msg := failure.Error()
	st.State = "UNHEALTHY"
	st.ErrorAt = stamp
	st.LastError = &msg
	st.Failures++
	risk := errors.Is(failure, verification)
	seconds := float64(now.Unix())
	if st.Notified > 0 {
		if seconds-st.Notified < c.Cooldown*3600 {
			return
		}
	} else if !risk && st.Failures < c.Threshold {
		return
	}
	title, body := alertTitle, "成绩监控运行失败："+msg+"\n若持续失败请检查网络或执行 find-score check 排查。"
	if risk {
		title, body = riskTitle, verification.Error()
	}
	if send(title, body) {
		st.Notified = seconds
		log.Print("已发送异常告警")
	} else {
		log.Print("异常告警发送失败")
	}
}

func check(c config, manual, always bool) error {
	wait := time.Duration(0)
	if manual {
		wait = 15 * time.Second
	}
	f, err := lock(wait)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		if manual {
			fmt.Println("⏳ 后台正在查询中，请稍后再试")
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	out, err := openLog()
	if err != nil {
		return err
	}
	defer out.Close()
	defer log.SetOutput(os.Stderr)
	st, err := loadStatus()
	if err != nil {
		return err
	}
	s := newSession(nil)
	defer s.CloseIdleConnections()
	gs, err := s.fetch(c)
	var summary string
	if err == nil {
		summary, err = s.compare(c, gs, always, c.send)
	}
	if err != nil {
		log.Print(err)
	}
	st.update(c, err, time.Now(), c.send)
	if saveErr := saveJSON(statusFile, st); saveErr != nil {
		log.Print(saveErr)
		return errors.Join(err, saveErr)
	}
	if err != nil {
		return err
	}
	if c.Heartbeat != "" {
		u, _ := url.Parse(c.Heartbeat)
		if deliver(c.Heartbeat, nil) {
			log.Printf("已发送外部心跳 (%s)", u.Hostname())
		} else {
			log.Printf("外部心跳发送失败 (%s)", u.Hostname())
		}
	}
	if manual {
		fmt.Println(summary)
	}
	return nil
}
