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

type notification struct {
	Title  string
	Body   string
	Urgent bool
}

func defaultNotifyClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	return &http.Client{Timeout: 13 * time.Second, Transport: t, CheckRedirect: noRedirect}
}

func (a *app) deliver(ctx context.Context, raw string, payload map[string]any) error {
	if !validHTTPS(raw, true) {
		return errors.New("通知地址必须是有效的 https 地址")
	}
	method, attempts := http.MethodGet, 2
	var body []byte
	if payload != nil {
		method, attempts = http.MethodPost, 3
		body, _ = json.Marshal(payload)
	}
	client := a.notifyClient
	if client == nil {
		client = defaultNotifyClient()
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			if err := sleepCtx(ctx, time.Second<<(i-1)); err != nil {
				return err
			}
		}
		var bodyReader io.Reader
		if body != nil {
			bodyReader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, raw, bodyReader)
		if err != nil {
			return errors.New("构造通知请求失败")
		}
		req.Header.Set("User-Agent", "Find-Score/"+version)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		r, err := client.Do(req)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return context.Canceled
			}
			lastErr = errors.New(safeNetErr(err))
			if isPermanentTLSErr(err) {
				break
			}
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(r.Body, 65537))
		r.Body.Close()
		if r.StatusCode >= 300 && r.StatusCode < 500 && r.StatusCode != http.StatusTooManyRequests {
			return fmt.Errorf("HTTP %d", r.StatusCode)
		}
		if r.StatusCode == http.StatusTooManyRequests || r.StatusCode >= 500 {
			lastErr = fmt.Errorf("HTTP %d", r.StatusCode)
			continue
		}
		if r.StatusCode/100 == 2 {
			if readErr != nil {
				if errors.Is(readErr, context.Canceled) {
					return context.Canceled
				}
				lastErr = errors.New(safeNetErr(readErr))
				continue
			}
			if payload == nil {
				return nil
			}
			if len(data) > 65536 {
				lastErr = errors.New("响应体过大")
				continue
			}
			var reply struct{ Code int }
			if json.Unmarshal(data, &reply) != nil {
				lastErr = errors.New("响应 JSON 无效")
				continue
			}
			if reply.Code == 200 {
				return nil
			}
			lastErr = fmt.Errorf("Bark 返回异常 (code=%d)", reply.Code)
			if reply.Code >= 400 && reply.Code < 500 && reply.Code != http.StatusTooManyRequests {
				return lastErr
			}
			continue
		}
		lastErr = fmt.Errorf("HTTP %d", r.StatusCode)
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
