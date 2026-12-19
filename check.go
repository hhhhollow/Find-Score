package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"time"
)

type checkOptions struct {
	manual, list, always bool
}

func (a *app) check(ctx context.Context, c config, opts checkOptions) error {
	opts.manual = opts.manual || opts.list
	var wait time.Duration
	if opts.manual {
		wait = 15 * time.Second
	}
	f, err := a.lock(ctx, wait)
	if isWouldBlock(err) {
		if opts.manual {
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
	err = a.poll(ctx, c, opts)
	if errors.Is(err, context.Canceled) {
		a.logf("收到中断信号，已取消本次查询")
	} else if err != nil {
		a.logError(err)
	}
	return err
}

func (a *app) poll(ctx context.Context, c config, opts checkOptions) error {
	if err := a.switchAccount(ctx, c.JWXT.Username, true); err != nil {
		return err
	}
	st, err := a.loadStatusForCheck()
	if err != nil {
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
		summary, err = s.compare(ctx, c, gs, opts, send)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	st.update(ctx, c, err, time.Now(), send, a.logf)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	st.Account = accountID(c.JWXT.Username)
	if err := errors.Join(err, saveJSON(a.path(statusFile), st)); err != nil {
		return err
	}
	if c.Heartbeat != "" {
		host := displayHTTPSHost(c.Heartbeat)
		if hbErr := a.deliver(ctx, c.Heartbeat, nil); hbErr == nil {
			a.logf("已发送外部心跳 (%s)", host)
		} else if ctx.Err() != nil {
			return ctx.Err()
		} else {
			a.logf("外部心跳发送失败 (%s): %v", host, hbErr)
		}
	}
	if opts.manual {
		fmt.Fprintln(a.stdout, summary)
	}
	if opts.list {
		fmt.Fprintln(a.stdout, gradeList(c.JWXT.Username, gs))
	}
	return nil
}

func (s *session) loadGradeCache(cachePath string) (map[string]string, error) {
	var old map[string]string
	if err := readJSON(cachePath, &old); err != nil {
		if isPathError(err) {
			return nil, err
		}
		if !errors.Is(err, os.ErrNotExist) {
			s.app.logf("成绩缓存损坏，将重新建立基线")
		}
		return nil, nil
	}
	return old, nil
}

func (s *session) compare(ctx context.Context, c config, gs []grade, opts checkOptions, send notifyFunc) (string, error) {
	if len(gs) == 0 {
		return "", errors.New("成绩接口返回空列表")
	}
	a := s.app
	path := a.path(cacheFile)
	old, err := s.loadGradeCache(path)
	if err != nil {
		return "", err
	}
	next, changes := diffGrades(gs, old)
	for i := range changes {
		if err := s.details(ctx, &changes[i].grade); err != nil {
			return "", err
		}
	}

	var msgs []notification
	switch {
	case old == nil:
		msgs = []notification{initMessage(gs)}
	case len(changes) > 0:
		msgs = gradeMessages(c.JWXT.Username, gs, changes)
	}

	if len(msgs) > 0 {
		if err := a.sendGradeBatches(ctx, c, msgs, send); err != nil {
			return "", err
		}
	}
	if !maps.Equal(old, next) {
		if err := saveJSON(path, next); err != nil {
			return "", fmt.Errorf("保存成绩缓存失败: %w", err)
		}
	}
	_ = os.Remove(a.path(progressFile))
	if len(msgs) > 0 {
		a.logf("已确认 %d 条成绩通知，共查询 %d 门课程", len(msgs), len(gs))
		return messageText(msgs, "\n\n"), nil
	}
	a.logf("没有成绩变化")
	if !opts.manual && !opts.always {
		return "", nil
	}
	msg := receiptMessage(gs)
	// An optional receipt failure must not turn a successful poll into an outage.
	if opts.always {
		if err := send(ctx, msg); err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			a.logf("回执通知发送失败: %v", err)
			msg.Body += "\n⚠️ Bark 回执推送失败"
		}
	}
	return msg.text(), nil
}
