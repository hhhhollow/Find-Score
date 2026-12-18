package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const (
	defaultInterval  = 20
	defaultThreshold = 2
	defaultCooldown  = 6
	maxCooldownHours = 24 * 365
)

type jwxtConfig struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type barkConfig struct {
	Key    string `json:"key"`
	Server string `json:"server"`
	Group  string `json:"group"`
	Sound  string `json:"sound"`
	TTL    *int   `json:"ttl"`
}

type config struct {
	JWXT      jwxtConfig
	Bark      barkConfig
	Interval  int
	Threshold int
	Cooldown  float64
	Heartbeat string
	Warnings  []string
}

func isJSONNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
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

// number parses a finite decimal floating-point number, rejecting Go's
// hex-float (0x...p...) and digit-separator (_) extensions.
func number(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, "_xXpP") {
		return 0, false
	}
	n, err := strconv.ParseFloat(s, 64)
	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

func unknownKeys(prefix string, raw map[string]json.RawMessage, allowed ...string) []string {
	var extra []string
	for k := range raw {
		if !slices.Contains(allowed, k) {
			if prefix != "" {
				extra = append(extra, prefix+"."+k)
			} else {
				extra = append(extra, k)
			}
		}
	}
	slices.Sort(extra)
	return extra
}

func (a *app) loadConfig() (config, error) {
	return loadConfig(a.path(configFile))
}

func (a *app) configuredUsername() (string, error) {
	var raw map[string]json.RawMessage
	err := readJSON(a.path(configFile), &raw)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if raw == nil {
		return "", errors.New("配置文件必须是 JSON 对象")
	}
	jwxtBytes, ok := raw["jwxt"]
	if !ok {
		return "", errors.New("缺少 jwxt 配置")
	}
	if isJSONNull(jwxtBytes) {
		return "", errors.New("jwxt 配置无效")
	}
	var jwxt jwxtConfig
	if json.Unmarshal(jwxtBytes, &jwxt) != nil {
		return "", errors.New("jwxt 配置无效")
	}
	u := strings.TrimSpace(jwxt.Username)
	if u == "" {
		return "", errors.New("jwxt.username 不能为空")
	}
	return u, nil
}

func validateBark(barkRaw map[string]json.RawMessage, b *barkConfig) error {
	for k, v := range barkRaw {
		lk := strings.ToLower(k)
		if isJSONNull(v) && (lk == "server" || lk == "group" || lk == "sound" || lk == "ttl") {
			return fmt.Errorf("bark.%s 不能为 null", lk)
		}
	}
	b.Key = strings.Trim(strings.TrimSpace(b.Key), "/")
	b.Group = strings.TrimSpace(b.Group)
	b.Sound = strings.TrimSpace(b.Sound)
	if b.Key == "" || strings.ContainsAny(b.Key, "/?#") || strings.IndexFunc(b.Key, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 || b.Group == "" || b.Sound == "" {
		return errors.New("请检查 bark.key、group 和 sound")
	}
	if b.TTL != nil && *b.TTL < 0 {
		return errors.New("bark.ttl 必须是非负整数")
	}
	b.Server = strings.TrimRight(strings.TrimSpace(b.Server), "/")
	if !validHTTPS(b.Server, false) {
		return errors.New("bark.server 必须是有效的 https 地址")
	}
	return nil
}

func parseConfigLimits(raw map[string]json.RawMessage, c *config) error {
	c.Interval = defaultInterval
	c.Threshold = defaultThreshold
	c.Cooldown = defaultCooldown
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
			return fmt.Errorf("%s 必须是正数", key)
		}
		if key == "alert_cooldown_hours" {
			if n > maxCooldownHours {
				return fmt.Errorf("%s 不能超过 %d 小时", key, maxCooldownHours)
			}
			c.Cooldown = n
			continue
		}
		if n != math.Trunc(n) || n > math.MaxInt32/60 {
			return fmt.Errorf("%s 必须是有效的正整数", key)
		}
		if key == "interval_minutes" {
			c.Interval = int(n)
		} else {
			c.Threshold = int(n)
		}
	}
	return nil
}

func collectConfigWarnings(path string, raw, jwxtRaw, barkRaw map[string]json.RawMessage) []string {
	var warnings []string
	var extra []string
	extra = append(extra, unknownKeys("", raw, "jwxt", "bark", "interval_minutes", "alert_failure_threshold", "alert_cooldown_hours", "heartbeat_url")...)
	extra = append(extra, unknownKeys("jwxt", jwxtRaw, "username", "password")...)
	extra = append(extra, unknownKeys("bark", barkRaw, "key", "server", "group", "sound", "ttl")...)
	if len(extra) > 0 {
		warnings = append(warnings, "发现未知配置字段: "+strings.Join(extra, ", "))
	}
	if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0077 != 0 {
		warnings = append(warnings, "配置文件权限过宽，建议执行 chmod 600 config.json")
	}
	return warnings
}

func loadConfig(path string) (config, error) {
	var c config
	var raw map[string]json.RawMessage
	if err := readJSON(path, &raw); err != nil {
		return c, err
	}
	if raw == nil {
		return c, errors.New("配置文件必须是 JSON 对象")
	}
	var jwxtRaw, barkRaw map[string]json.RawMessage
	if json.Unmarshal(raw["jwxt"], &jwxtRaw) != nil || jwxtRaw == nil || json.Unmarshal(raw["bark"], &barkRaw) != nil || barkRaw == nil {
		return c, errors.New("jwxt 或 bark 配置无效，请检查字段类型")
	}
	b := &c.Bark
	b.Server = "https://api.day.app"
	b.Sound = "bell"
	b.Group = "Find-Score"
	if json.Unmarshal(raw["jwxt"], &c.JWXT) != nil || json.Unmarshal(raw["bark"], b) != nil {
		return c, errors.New("jwxt 或 bark 配置无效，请检查字段类型")
	}
	c.JWXT.Username = strings.TrimSpace(c.JWXT.Username)
	if c.JWXT.Username == "" || c.JWXT.Password == "" {
		return c, errors.New("jwxt.username 和 jwxt.password 不能为空")
	}
	if err := validateBark(barkRaw, b); err != nil {
		return c, err
	}
	if v, ok := raw["heartbeat_url"]; ok {
		if json.Unmarshal(v, &c.Heartbeat) != nil || !validHTTPS(strings.TrimSpace(c.Heartbeat), true) {
			return c, errors.New("heartbeat_url 必须是有效的 https 地址")
		}
		c.Heartbeat = strings.TrimSpace(c.Heartbeat)
	}
	if err := parseConfigLimits(raw, &c); err != nil {
		return c, err
	}
	c.Warnings = collectConfigWarnings(path, raw, jwxtRaw, barkRaw)
	return c, nil
}
