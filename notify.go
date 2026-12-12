package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"time"
)

var notifyClient = &http.Client{Timeout: 13 * time.Second, Transport: &http.Transport{}, CheckRedirect: noRedirect}

func deliver(raw string, payload map[string]any) bool {
	if !validHTTPS(raw, true) {
		return false
	}
	method, attempts := "GET", 2
	var body []byte
	if payload != nil {
		method, attempts = "POST", 3
		body, _ = json.Marshal(payload)
	}
	for i := 0; i < attempts; i++ {
		if i > 0 {
			time.Sleep(time.Second << (i - 1))
		}
		req, err := http.NewRequest(method, raw, bytes.NewReader(body))
		if err != nil {
			return false
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		r, err := notifyClient.Do(req)
		if err != nil {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, 65537))
		r.Body.Close()
		if r.StatusCode >= 300 && r.StatusCode < 500 {
			return false
		}
		if r.StatusCode/100 == 2 && err == nil {
			if payload == nil {
				return true
			}
			var reply struct{ Code int }
			if len(data) <= 65536 && json.Unmarshal(data, &reply) == nil && reply.Code == 200 {
				return true
			}
		}
	}
	return false
}

func (c config) send(title, body string) bool {
	b := c.Bark
	data := map[string]any{"title": title, "body": body, "group": b.Group, "sound": b.Sound}
	if b.TTL != nil {
		data["ttl"] = *b.TTL
	}
	if title == alertTitle || title == riskTitle {
		data["sound"] = "alarm"
		data["level"] = "timeSensitive"
	}
	return deliver(b.Server+"/"+url.PathEscape(b.Key)+"/", data)
}
