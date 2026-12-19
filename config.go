package main

import (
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
	return string(raw) == "null"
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
			extra = append(extra, prefix+k)
		}
	}
	slices.Sort(extra)
	return extra
}

// Cookie commands only need the account identity, even during initial setup.
func readAccountConfig(path string) (map[string]json.RawMessage, jwxtConfig, error) {
	var raw map[string]json.RawMessage
	var jwxt jwxtConfig
	if err := readJSON(path, &raw); err != nil {
		return nil, jwxt, err
	}
	if raw == nil {
		return nil, jwxt, errors.New("配置文件必须是 JSON 对象")
	}
	if json.Unmarshal(raw["jwxt"], &jwxt) != nil {
		return nil, jwxt, errors.New("jwxt 配置无效")
	}
	jwxt.Username = strings.TrimSpace(jwxt.Username)
	if jwxt.Username == "" {
		return nil, jwxt, errors.New("jwxt.username 不能为空")
	}
	return raw, jwxt, nil
}

func (a *app) configuredUsername() (string, error) {
	_, jwxt, err := readAccountConfig(a.path(configFile))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return jwxt.Username, err
}

func validateBark(barkRaw map[string]json.RawMessage, b *barkConfig) error {
	for k, v := range barkRaw {
		lk := strings.ToLower(k)
		if isJSONNull(v) && slices.Contains([]string{"server", "group", "sound", "ttl"}, lk) {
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
	extra := unknownKeys("", raw, "jwxt", "bark", "interval_minutes", "alert_failure_threshold", "alert_cooldown_hours", "heartbeat_url")
	extra = append(extra, unknownKeys("jwxt.", jwxtRaw, "username", "password")...)
	extra = append(extra, unknownKeys("bark.", barkRaw, "key", "server", "group", "sound", "ttl")...)
	if len(extra) > 0 {
		warnings = append(warnings, "发现未知配置字段: "+strings.Join(extra, ", "))
	}
	if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0077 != 0 {
		warnings = append(warnings, "配置文件权限过宽，建议执行 chmod 600 config.json")
	}
	return warnings
}

func loadConfig(path string) (config, error) {
	raw, jwxt, err := readAccountConfig(path)
	if err != nil {
		return config{}, err
	}
	c := config{
		JWXT: jwxt,
		Bark: barkConfig{Server: "https://api.day.app", Sound: "bell", Group: "Find-Score"},
	}
	if jwxt.Password == "" {
		return c, errors.New("jwxt.password 不能为空")
	}
	var jwxtRaw, barkRaw map[string]json.RawMessage
	if json.Unmarshal(raw["bark"], &c.Bark) != nil || json.Unmarshal(raw["bark"], &barkRaw) != nil {
		return c, errors.New("bark 配置无效，请检查字段类型")
	}
	if err := validateBark(barkRaw, &c.Bark); err != nil {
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
	_ = json.Unmarshal(raw["jwxt"], &jwxtRaw)
	c.Warnings = collectConfigWarnings(path, raw, jwxtRaw, barkRaw)
	return c, nil
}
