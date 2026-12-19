package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	retry := reply.Code/100 != 4 || reply.Code == http.StatusTooManyRequests
	return fmt.Errorf("Bark 返回异常 (code=%d)", reply.Code), retry
}

func deliverOnce(ctx context.Context, client *http.Client, method, raw string, body []byte) (error, bool) {
	req, err := http.NewRequestWithContext(ctx, method, raw, bytes.NewReader(body))
	if err != nil {
		return errors.New("构造通知请求失败"), false
	}
	req.Header.Set("User-Agent", "Find-Score/"+version)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	r, data, err := readResponse(client, req, maxNotifyReplyBytes)
	if r != nil && r.StatusCode/100 != 2 {
		retry := r.StatusCode == http.StatusTooManyRequests || r.StatusCode >= 500 || r.StatusCode < 300
		return fmt.Errorf("HTTP %d", r.StatusCode), retry
	}
	if err != nil {
		return requestFailure(ctx, err)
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
	for i := 0; ; i++ {
		err, retry := deliverOnce(ctx, a.notifyClient, method, raw, body)
		if !retry || i+1 == attempts {
			return err
		}
		if err := sleepCtx(ctx, time.Second<<i); err != nil {
			return err
		}
	}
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
