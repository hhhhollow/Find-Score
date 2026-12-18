package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	notifyTimeout       = 13 * time.Second
	maxNotifyReplyBytes = 65536
)

type notification struct {
	Title  string
	Body   string
	Urgent bool
}

func defaultNotifyClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	return &http.Client{Timeout: notifyTimeout, Transport: t, CheckRedirect: noRedirect}
}

func parseBarkReply(data []byte) (error, bool) {
	if len(data) > maxNotifyReplyBytes {
		return errors.New("响应体过大"), true
	}
	var reply struct{ Code int }
	if json.Unmarshal(data, &reply) != nil {
		return errors.New("响应 JSON 无效"), true
	}
	if reply.Code == 200 {
		return nil, false
	}
	err := fmt.Errorf("Bark 返回异常 (code=%d)", reply.Code)
	retry := !(reply.Code >= 400 && reply.Code < 500 && reply.Code != http.StatusTooManyRequests)
	return err, retry
}

func deliverOnce(ctx context.Context, client *http.Client, method, raw string, body []byte) (error, bool) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, raw, bodyReader)
	if err != nil {
		return errors.New("构造通知请求失败"), false
	}
	req.Header.Set("User-Agent", "Find-Score/"+version)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	r, err := client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr, false
		}
		if errors.Is(err, context.Canceled) {
			return context.Canceled, false
		}
		if isPermanentTLSErr(err) {
			return errTLSVerify, false
		}
		return errors.New(safeNetErr(err)), true
	}
	data, readErr := io.ReadAll(io.LimitReader(r.Body, maxNotifyReplyBytes+1))
	r.Body.Close()
	if r.StatusCode >= 300 && r.StatusCode < 500 && r.StatusCode != http.StatusTooManyRequests {
		return fmt.Errorf("HTTP %d", r.StatusCode), false
	}
	if r.StatusCode == http.StatusTooManyRequests || r.StatusCode >= 500 {
		return fmt.Errorf("HTTP %d", r.StatusCode), true
	}
	if r.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d", r.StatusCode), true
	}
	if readErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr, false
		}
		if errors.Is(readErr, context.Canceled) {
			return context.Canceled, false
		}
		return errors.New(safeNetErr(readErr)), true
	}
	if body == nil {
		return nil, false
	}
	return parseBarkReply(data)
}

func (a *app) deliver(ctx context.Context, raw string, payload map[string]any) error {
	if !validHTTPS(raw, true) {
		return errors.New("通知地址必须是有效的 https 地址")
	}
	method, attempts := http.MethodGet, 2
	var body []byte
	if payload != nil {
		method, attempts = http.MethodPost, 3
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return errors.New("序列化通知内容失败")
		}
	}
	client := a.notifyClient
	if client == nil {
		client = defaultNotifyClient()
		defer client.CloseIdleConnections()
	}
	var lastErr error
	for i := range attempts {
		if i > 0 {
			if err := sleepCtx(ctx, time.Second<<(i-1)); err != nil {
				return err
			}
		}
		err, retry := deliverOnce(ctx, client, method, raw, body)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retry {
			return err
		}
	}
	if lastErr == nil {
		return errors.New("请求失败")
	}
	return lastErr
}

func (a *app) send(ctx context.Context, c config, msg notification) error {
	b := c.Bark
	data := map[string]any{"title": msg.Title, "body": msg.Body, "group": b.Group, "sound": b.Sound}
	if b.TTL != nil {
		data["ttl"] = *b.TTL
	}
	if msg.Urgent {
		data["sound"] = "alarm"
		data["level"] = "timeSensitive"
	}
	return a.deliver(ctx, b.Server+"/"+url.PathEscape(b.Key)+"/", data)
}
