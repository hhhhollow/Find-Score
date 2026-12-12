package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

type config struct {
	JWXT struct{ Username, Password string }
	Bark struct {
		Key, Server, Group, Sound string
		TTL                       *int
	}
	Interval  int
	Threshold int
	Cooldown  float64
	Heartbeat string
}

func validHTTPS(raw string, query bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.Contains(raw, "#") || strings.IndexFunc(raw, unicode.IsSpace) >= 0 || (!query && (u.RawQuery != "" || u.ForceQuery)) {
		return false
	}
	if u.Port() != "" {
		port, err := strconv.Atoi(u.Port())
		return err == nil && port > 0 && port <= 65535
	}
	return !strings.HasSuffix(u.Host, ":")
}

func number(s string) (float64, bool) {
	n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

func loadConfig() (config, error) {
	var c config
	var raw map[string]json.RawMessage
	if err := readJSON(configFile, &raw); err != nil {
		return c, err
	}
	b := &c.Bark
	b.Server = "https://api.day.app"
	b.Sound = "bell"
	b.Group = "Find-Score"
	if json.Unmarshal(raw["jwxt"], &c.JWXT) != nil || json.Unmarshal(raw["bark"], b) != nil {
		return c, errors.New("jwxt 或 bark 配置无效，请检查字段类型")
	}
	var bark map[string]json.RawMessage
	if err := json.Unmarshal(raw["bark"], &bark); err != nil {
		return c, err
	}
	c.JWXT.Username = strings.TrimSpace(c.JWXT.Username)
	if c.JWXT.Username == "" || c.JWXT.Password == "" {
		return c, errors.New("jwxt.username 和 jwxt.password 不能为空")
	}
	b.Key = strings.Trim(strings.TrimSpace(b.Key), "/")
	b.Group = strings.TrimSpace(b.Group)
	b.Sound = strings.TrimSpace(b.Sound)
	if b.Key == "" || strings.ContainsAny(b.Key, "/?#") || b.Group == "" || b.Sound == "" {
		return c, errors.New("请检查 bark.key、group 和 sound")
	}
	for k, v := range bark {
		if string(v) == "null" && (k == "server" || k == "group" || k == "sound" || k == "ttl") {
			return c, fmt.Errorf("bark.%s 不能为 null", k)
		}
	}
	if b.TTL != nil && *b.TTL < 0 {
		return c, errors.New("bark.ttl 必须是非负整数")
	}
	b.Server = strings.TrimRight(strings.TrimSpace(b.Server), "/")
	if !validHTTPS(b.Server, false) {
		return c, errors.New("bark.server 必须是有效的 https 地址")
	}
	if v, ok := raw["heartbeat_url"]; ok {
		if json.Unmarshal(v, &c.Heartbeat) != nil || !validHTTPS(strings.TrimSpace(c.Heartbeat), true) {
			return c, errors.New("heartbeat_url 必须是有效的 https 地址")
		}
		c.Heartbeat = strings.TrimSpace(c.Heartbeat)
	}
	c.Interval = 20
	c.Threshold = 2
	c.Cooldown = 6
	for _, key := range []string{"interval_minutes", "alert_failure_threshold", "alert_cooldown_hours"} {
		v, ok := raw[key]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			s = string(v)
		}
		n, valid := number(s)
		if !valid || n <= 0 {
			return c, fmt.Errorf("%s 必须是正数", key)
		}
		if key == "alert_cooldown_hours" {
			c.Cooldown = n
			continue
		}
		if n != math.Trunc(n) || n > math.MaxInt32/60 {
			return c, fmt.Errorf("%s 必须是有效的正整数", key)
		}
		if key == "interval_minutes" {
			c.Interval = int(n)
		} else {
			c.Threshold = int(n)
		}
	}
	return c, nil
}
