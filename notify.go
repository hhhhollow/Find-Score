package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

type notifyFunc func(context.Context, notification) error

type notification struct {
	Title  string
	Body   string
	Urgent bool
}

func defaultNotifyClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	return &http.Client{Timeout: notifyTimeout, Transport: t, CheckRedirect: noRedirect}
}

func retryNotification(code int) bool {
	return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500
}

// A heartbeat only needs a successful HTTP status. Bark additionally confirms
// delivery with a JSON code, even when the HTTP status is 200.
func (a *app) deliver(ctx context.Context, raw string, body []byte) error {
	if !validHTTPS(raw, true) {
		return errors.New("通知地址必须是有效的 https 地址")
	}
	method, attempts := http.MethodGet, 2
	if body != nil {
		method, attempts = http.MethodPost, 3
	}
	return retryRequest(ctx, attempts, func() (error, bool) {
		req, err := http.NewRequestWithContext(ctx, method, raw, bytes.NewReader(body))
		if err != nil {
			return errors.New("构造通知请求失败"), false
		}
		req.Header.Set("User-Agent", "Find-Score/"+version)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		r, data, err := readResponse(a.notifyClient, req, maxNotifyReplyBytes)
		if r != nil && r.StatusCode/100 != 2 {
			return fmt.Errorf("HTTP %d", r.StatusCode), retryNotification(r.StatusCode)
		}
		if err != nil {
			return requestFailure(ctx, err)
		}
		if body != nil {
			var reply struct{ Code int }
			if len(data) > maxNotifyReplyBytes || json.Unmarshal(data, &reply) != nil || reply.Code == 0 {
				return errors.New("Bark 响应无效"), true
			}
			if reply.Code != http.StatusOK {
				return fmt.Errorf("Bark 返回异常 (code=%d)", reply.Code), retryNotification(reply.Code)
			}
		}
		return nil, false
	})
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
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return a.deliver(ctx, b.Server+"/"+url.PathEscape(b.Key)+"/", body)
}

type pushProgress struct {
	Hash string `json:"hash"`
	Sent int    `json:"sent"`
}

func batchFingerprint(c config, msgs []notification) string {
	h := sha256.New()
	// A different recipient has not received any part of this batch.
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00", c.JWXT.Username, c.Bark.Server, c.Bark.Key)
	for _, m := range msgs {
		fmt.Fprintf(h, "%s\x00%s\x00", m.Title, m.Body)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Retain even the final acknowledgement until the snapshot has been committed.
func (a *app) sendGradeBatches(ctx context.Context, c config, msgs []notification, send notifyFunc) error {
	path := a.path(progressFile)
	hash := batchFingerprint(c, msgs)
	var progress pushProgress
	if readJSON(path, &progress) != nil || progress.Hash != hash || progress.Sent < 0 || progress.Sent > len(msgs) {
		progress = pushProgress{Hash: hash}
	}
	for progress.Sent < len(msgs) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := send(ctx, msgs[progress.Sent]); err != nil {
			return fmt.Errorf("Bark 通知失败，缓存未更新，下次会重试: %w", err)
		}
		progress.Sent++
		if err := saveJSON(path, progress); err != nil {
			a.logf("保存推送进度失败，重试时可能重复通知: %v", err)
		}
	}
	return nil
}
