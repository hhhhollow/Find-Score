package main

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/emmansun/gmsm/sm2"
	"golang.org/x/sys/unix"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(r *http.Request, code int, body string) *http.Response {
	return &http.Response{Request: r, Header: http.Header{"Content-Type": {"application/json"}}, StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}
}

func TestSM2(t *testing.T) {
	t.Parallel()
	key, err := sm2.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	point, err := sm2.PublicKeyToECDH(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pub := point.Bytes()
	for _, data := range [][]byte{pub, pub[1:]} {
		k := base64.StdEncoding.EncodeToString(data)
		a, err := encryptSM2("p@ss-中文", k)
		if err != nil {
			t.Fatal(err)
		}
		b, err := encryptSM2("p@ss-中文", k)
		if err != nil || a == b {
			t.Fatal("encryption requires fresh randomness")
		}
		raw, err := base64.StdEncoding.DecodeString(a)
		if err != nil || len(raw) != 96+len("p@ss-中文") {
			t.Fatal("cipher format")
		}
		plain, err := sm2.Decrypt(key, append([]byte{4}, raw...))
		if err != nil || string(plain) != "p@ss-中文" {
			t.Fatal("round trip", err)
		}
	}
	for _, k := range []string{"", "bad!!", "YWJj", base64.StdEncoding.EncodeToString(make([]byte, 64))} {
		if _, err := encryptSM2("password", k); err == nil {
			t.Fatal("accepted bad key")
		}
	}
	if _, err := encryptSM2("", base64.StdEncoding.EncodeToString(pub)); err == nil {
		t.Fatal("empty password")
	}
}

func TestSessionBoundaries(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestApp(t)
	s := a.newSession(nil)
	s.Transport = transport(func(r *http.Request) (*http.Response, error) { t.Fatal("unexpected network"); return nil, nil })
	ctx := context.Background()
	for _, target := range []string{"http://sso.bistu.edu.cn", "https://evil.test", "https://bistu.edu.cn.evil.test", "https://badbistu.edu.cn", "https://u@jwxt.bistu.edu.cn", "https://x.bistu.edu.cn:80", "https://x..bistu.edu.cn", "https://x.bistu.edu.cn:bad"} {
		if err := s.consume(ctx, target+"?ticket=SECRET"); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatal("unsafe target", target)
		}
	}
	for _, raw := range []string{"", "[]", "{}", "bad", `{"a":null}`, `[{"name":"a"}]`, `[{"value":"x"}]`, `[{"name":"a","value":null}]`} {
		if _, err := parseCookies(raw, true); err == nil {
			t.Fatal("accepted invalid cookie", raw)
		}
	}
	for _, domain := range []string{"", "..bistu.edu.cn", "bistu.edu.cn.", "a..bistu.edu.cn", "evil.test", "a b.bistu.edu.cn", "evil.com/.bistu.edu.cn"} {
		raw := fmt.Sprintf(`[{"name":"a","value":"1","domain":%q}]`, domain)
		if _, err := parseCookies(raw, true); err == nil {
			t.Fatal(domain)
		}
		if cs, _ := parseCookies(raw, false); len(cs) != 0 {
			t.Fatal(domain)
		}
	}
	for _, raw := range []string{"a=b=c; z=1", "Cookie: a=b=c; z=1", "cookie: a=b=c; z=1", `{"a":"b=c","z":"1"}`, `[{"name":"a","value":"b=c","secure":false},{"name":"z","value":"1"}]`} {
		cs, err := parseCookies(raw, true)
		if err != nil || len(cs) != 2 {
			t.Fatal(raw, err)
		}
		j := newJar(cs)
		if j.value("a") != "b=c" || !j.snapshot()[0].Secure || j.changed() {
			t.Fatal("bad cookie")
		}
		for _, target := range []string{"http://" + jwHost, "https://evil.test"} {
			u, _ := url.Parse(target)
			if len(j.Cookies(u)) != 0 {
				t.Fatal("cookie leak")
			}
		}
	}
}

func TestJarHostOnlyUpdateAndConcurrency(t *testing.T) {
	t.Parallel()
	// Reloaded host-only cookie must be overwritten (not duplicated) when server sets a new host-only cookie.
	j := newJar([]cookie{{Name: "_WEU", Value: "old", Domain: jwHost, Path: "/", Secure: true}})
	u, _ := url.Parse(jw + "/jwapp/test")
	// Re-setting identical value does not mark jar dirty.
	j.SetCookies(u, []*http.Cookie{{Name: "_WEU", Value: "old", Path: "/"}})
	if j.changed() {
		t.Fatal("unchanged cookie marked jar dirty")
	}
	// Updating host-only cookie replaces the old one cleanly.
	j.SetCookies(u, []*http.Cookie{{Name: "_WEU", Value: "new", Path: "/"}})
	if !j.changed() {
		t.Fatal("updated cookie did not mark jar dirty")
	}
	got := j.Cookies(u)
	if len(got) != 1 || got[0].Name != "_WEU" || got[0].Value != "new" {
		t.Fatalf("expected single overwritten host-only cookie, got %+v", got)
	}
	// Host-only cookie must not leak to subdomains.
	sub, _ := url.Parse("https://sub." + jwHost + "/")
	if len(j.Cookies(sub)) != 0 {
		t.Fatalf("host-only cookie leaked to subdomain: %+v", j.Cookies(sub))
	}
	// Concurrent access must be race-free.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 20 {
				j.SetCookies(u, []*http.Cookie{{Name: "k", Value: fmt.Sprint(id), Path: "/"}})
				_ = j.Cookies(u)
				_ = j.value("k")
				_ = j.snapshot()
			}
		}(i)
	}
	wg.Wait()
}

func TestRetryDoesNotDuplicateCookiesAndSafeErrors(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestApp(t)
	s := a.newSession([]cookie{{Name: "_WEU", Value: "tok", Domain: jwHost, Path: "/", Secure: true}})
	attempts := 0
	s.Transport = transport(func(r *http.Request) (*http.Response, error) {
		attempts++
		var weu []string
		for _, c := range r.Cookies() {
			if c.Name == "_WEU" {
				weu = append(weu, c.Value)
			}
		}
		if len(weu) != 1 || weu[0] != "tok" {
			t.Fatalf("attempt %d duplicated/missing cookie header: %v (raw=%v)", attempts, weu, r.Header.Values("Cookie"))
		}
		if attempts == 1 {
			return response(r, 503, ""), nil
		}
		return response(r, 200, "ok"), nil
	})
	resp, data, err := s.request(context.Background(), listURL, []byte("a=1"))
	if err != nil || resp.StatusCode != 200 || string(data) != "ok" || attempts != 2 {
		t.Fatalf("retry failed: err=%v attempts=%d", err, attempts)
	}

	// Permanent TLS error must not retry and must return safe diagnostic message without ticket.
	tlsAttempts := 0
	s.Transport = transport(func(r *http.Request) (*http.Response, error) {
		tlsAttempts++
		return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: x509.UnknownAuthorityError{}}
	})
	_, _, err = s.request(context.Background(), jw+"/cas?ticket=SECRET", nil)
	if err == nil || tlsAttempts != 1 || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), "TLS 证书校验失败") {
		t.Fatalf("bad TLS error handling: err=%v attempts=%d", err, tlsAttempts)
	}

	// DNS error produces safe readable message.
	if got := safeNetErr(&url.Error{Op: "Get", URL: "https://jwxt.bistu.edu.cn/?ticket=SECRET", Err: &net.DNSError{IsNotFound: true}}); strings.Contains(got, "SECRET") || !strings.Contains(got, "DNS") {
		t.Fatalf("bad DNS error summary: %q", got)
	}

	// 304 Not Modified must not be followed as a redirect.
	s.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(r, http.StatusNotModified, ""), nil
	})
	resp, _, err = s.follow(context.Background(), jw+"/test")
	if err != nil || resp.StatusCode != http.StatusNotModified {
		t.Fatalf("304 mishandled: resp=%v err=%v", resp, err)
	}
}

func TestLogin(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"password", "renew", "fallback", "captcha", "mfa", "rejected", "foreign", "wronghost", "noinfo", "noflow", "badkey", "badcontext", "no-retry", "redirect", "mismatched-user", "invalid-list"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			a, _, _ := newTestApp(t)
			var c config
			c.JWXT.Username = "test"
			c.JWXT.Password = "fake"
			s := a.newSession(nil)
			if mode == "renew" || mode == "fallback" {
				s.Jar = newJar([]cookie{
					{Name: "TGC", Value: "a", Domain: ".sso.bistu.edu.cn", Path: "/", Secure: true},
					{Name: "TGC", Value: "b", Domain: "sso.bistu.edu.cn", Path: "/", Secure: true},
				})
				if err := s.saveCookies(); err != nil {
					t.Fatal(err)
				}
			}
			submissions := 0
			s.Transport = transport(func(r *http.Request) (*http.Response, error) {
				if !trusted(r.URL) {
					t.Fatal("untrusted request")
				}
				reply := func(code int, body string) (*http.Response, error) { return response(r, code, body), nil }
				redirect := func(target string) (*http.Response, error) {
					resp := response(r, 302, "")
					resp.Header.Set("Location", target)
					return resp, nil
				}
				switch r.URL.Path {
				case "/jwapp/sys/cjzhcxapp/modules/wdcj/cxwdcj.do":
					if ck, err := r.Cookie("_WEU"); err != nil || ck.Value != "token" {
						return reply(401, "")
					}
					if mode == "invalid-list" {
						return reply(200, `{"code":"0"}`)
					}
					xh := "test"
					if mode == "mismatched-user" {
						xh = "different"
					}
					return reply(200, fmt.Sprintf(`{"code":"0","datas":{"cxwdcj":{"rows":[{"XH":%q,"KCH":"A","XSZCJ":"90"}]}}}`, xh))
				case "/login":
					if _, err := r.Cookie("TGC"); err == nil {
						if mode == "renew" {
							return redirect(jw + "/cas?ticket=SECRET")
						}
						return redirect("https://evil.test/?ticket=SECRET")
					}
					if mode == "noinfo" {
						return reply(200, "")
					}
					info := `{"data":{"flowKey":"flow"}}`
					if mode == "captcha" {
						info = `{"data":{"captcha":true}}`
					}
					if mode == "noflow" {
						info = `{"data":{}}`
					}
					resp := response(r, 200, "")
					resp.Header.Add("Set-Cookie", "COOKIE_INFO="+url.PathEscape(info)+"; Path=/")
					return resp, nil
				case "/api/reset/rules":
					if mode == "badkey" {
						return reply(200, `{"code":200}`)
					}
					return reply(200, `{"code":200,"data":{"encrypt":{"publicKey":"BN6l0mvj55Fvvas/vgLD8/xYTA9Ni1+zsKivNpJJ1Scw7th3Wr3ZH/+GnF/rdULFRQR7Zs05t9Zz7z5MbQlvnm0="}}}`)
				case "/username-password/login":
					submissions++
					var data map[string]string
					if json.NewDecoder(r.Body).Decode(&data) != nil || data["flowKey"] != "flow" || len(data["password"]) < 100 {
						t.Fatal("bad submission")
					}
					switch mode {
					case "mfa":
						return reply(200, `{"code":1,"data":{"mfa":1}}`)
					case "rejected":
						return reply(200, `{"code":1,"msg":"SECRET"}`)
					case "no-retry":
						return reply(503, "")
					case "foreign":
						return reply(200, `{"code":666666,"data":{"service":"https://evil.test/"}}`)
					}
					return reply(200, `{"code":666666,"data":{"service":"/ticket"}}`)
				case "/ticket":
					if mode == "wronghost" {
						return reply(200, "")
					}
					if mode == "redirect" {
						return redirect("http://evil.test/?ticket=SECRET")
					}
					return redirect(jw + "/cas?ticket=SECRET")
				case "/cas":
					resp := response(r, 200, "")
					resp.Header.Set("Set-Cookie", "_WEU=token; Path=/")
					return resp, nil
				case "/jwapp/sys/cjzhcxapp/*default/index.do":
					if mode == "badcontext" {
						return reply(302, "")
					}
					return reply(200, "")
				}
				t.Fatalf("unknown request %s", r.URL.Path)
				return nil, nil
			})
			gs, err := s.fetch(t.Context(), c)
			if submissions > 1 || mode == "renew" && submissions > 0 {
				t.Fatal("unsafe submission count")
			}
			if mode == "captcha" || mode == "mfa" {
				if !errors.Is(err, verification) {
					t.Fatal(err)
				}
			}
			if slices.Contains([]string{"password", "renew", "fallback"}, mode) {
				if err != nil || len(gs) != 1 || gs[0].Score != "90" {
					t.Fatal("valid session failed to fetch grades", err)
				}
				var cs []cookie
				if err = readJSON(a.path(cookieFile), &cs); err != nil || newJar(cs).value("_WEU") != "token" {
					t.Fatal("did not persist session")
				}
			} else {
				if err == nil || strings.Contains(err.Error(), "SECRET") {
					t.Fatal("failure not handled safely")
				}
				if _, err = os.Stat(a.path(cookieFile)); !os.IsNotExist(err) {
					t.Fatal("saved failed session")
				}
			}
		})
	}
}

func TestPages(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"empty", "invalid", "trailing", "missing", "nonobject", "null", "expired", "html", "error", "retry", "pages", "repeat", "details"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			a, _, _ := newTestApp(t)
			s := a.newSession(nil)
			count := 0
			s.Transport = transport(func(r *http.Request) (*http.Response, error) {
				count++
				if r.Method != http.MethodPost {
					t.Fatal("not POST")
				}
				code, body := 200, `{"code":"0","datas":{"cxwdcj":{"rows":[]}}}`
				switch mode {
				case "empty":
					body += " \t\r\n"
				case "invalid":
					body = "bad"
				case "trailing":
					body += "{}"
				case "missing":
					body = `{"code":"0"}`
				case "nonobject":
					body = strings.Replace(body, "[]", "[1]", 1)
				case "null":
					body = strings.Replace(body, "[]", "[null]", 1)
				case "expired":
					code = 401
				case "html":
					resp := response(r, 200, "")
					resp.Header.Set("Content-Type", "text/html")
					return resp, nil
				case "error":
					code = 500
				case "retry":
					if count == 1 {
						code = 503
					}
				case "pages", "repeat":
					if r.FormValue("pageNumber") != fmt.Sprint(count) || r.FormValue("pageSize") != "200" {
						t.Fatal("bad paging")
					}
					row := `{"KCH":"A","XSZCJ":80,"FXCJ":true}`
					rows := "[" + strings.Repeat(row+",", 199) + row + "]"
					if mode == "pages" && count == 2 {
						rows = "[" + row + "]"
					}
					body = strings.Replace(body, "[]", rows, 1)
				case "details":
					body = `{"code":"0","datas":{"details":{"itemScores":[{"code":"PSCJ","value":88},{"code":"QMCJ","value":"90"}]}}}`
					resp := response(r, code, body)
					resp.Header.Add("Set-Cookie", "_WEU=details-refreshed; Path=/")
					return resp, nil
				}
				return response(r, code, body), nil
			})
			ctx := context.Background()
			if mode == "details" {
				g := grade{ID: "id", Items: true}
				if err := s.details(ctx, &g); err != nil {
					t.Fatal(err)
				}
				if g.Usual != "88" || g.Final != "90" {
					t.Fatal(g)
				}
				var saved []cookie
				if err := readJSON(a.path(cookieFile), &saved); err != nil || newJar(saved).value("_WEU") != "details-refreshed" {
					t.Fatalf("details refreshed cookie not persisted: %+v (%v)", saved, err)
				}
				return
			}
			gs, err := s.pages(ctx, "")
			switch mode {
			case "empty":
				if err != nil || len(gs) != 0 {
					t.Fatal(err)
				}
			case "pages":
				if err != nil || len(gs) != 201 || gs[200].Score != "80" || !gs[0].Items {
					t.Fatal(err)
				}
			case "repeat":
				if count != 2 || err == nil {
					t.Fatal("pagination loop")
				}
			case "expired", "html":
				if !errors.Is(err, expired) {
					t.Fatal(err)
				}
			case "retry":
				if count != 2 || err != nil {
					t.Fatal(err)
				}
			default:
				if err == nil {
					t.Fatal("accepted invalid data")
				}
			}
		})
	}
}

func TestRepeatedPageWithDifferentOrder(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestApp(t)
	s := a.newSession(nil)
	rows := make([]string, gradePageSize)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"WID":"%d","KCH":"A","XSZCJ":80}`, i)
	}
	requests := 0
	s.Transport = transport(func(r *http.Request) (*http.Response, error) {
		requests++
		if requests > 2 {
			return response(r, 200, `{"code":"0","datas":{"cxwdcj":{"rows":[]}}}`), nil
		}
		slices.Reverse(rows)
		return response(r, 200, `{"code":"0","datas":{"cxwdcj":{"rows":[`+strings.Join(rows, ",")+`]}}}`), nil
	})
	gs, err := s.pages(t.Context(), "")
	if err == nil || len(gs) != 0 || requests != 2 {
		t.Fatalf("repeated page not detected immediately: rows=%d requests=%d err=%v", len(gs), requests, err)
	}
}

func TestFetchSession(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"reuse", "refresh", "expired", "expired-again", "offline"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			a, _, _ := newTestApp(t)
			if err := saveJSON(a.path(cookieFile), []cookie{
				{Name: "TGC", Value: "t", Domain: "sso.bistu.edu.cn", Path: "/", Secure: true},
				{Name: "_WEU", Value: "old", Domain: jwHost, Path: "/", Secure: true},
			}); err != nil {
				t.Fatal(err)
			}
			s := a.newSession(nil)
			queries, logins := 0, 0
			s.Transport = transport(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/login":
					logins++
					resp := response(r, 302, "")
					resp.Header.Set("Location", jw+"/cas?ticket=mock")
					return resp, nil
				case "/cas":
					resp := response(r, 200, "")
					resp.Header.Set("Set-Cookie", "_WEU=fresh; Path=/")
					return resp, nil
				case "/jwapp/sys/cjzhcxapp/*default/index.do":
					return response(r, 200, ""), nil
				case "/jwapp/sys/cjzhcxapp/modules/wdcj/cxwdcj.do":
					queries++
					ck, err := r.Cookie("_WEU")
					if err != nil || queries == 1 && ck.Value != "old" || queries == 2 && ck.Value != "fresh" {
						t.Fatal("wrong cookie")
					}
					if mode == "offline" {
						return response(r, 500, ""), nil
					}
					if mode == "expired-again" || mode == "expired" && queries == 1 {
						return response(r, 302, ""), nil
					}
					resp := response(r, 200, `{"code":"0","datas":{"cxwdcj":{"rows":[{"WID":"a","XSZCJ":"90"}]}}}`)
					if mode == "refresh" {
						resp.Header.Set("Set-Cookie", "_WEU=rotated; Path=/")
					}
					return resp, nil
				default:
					t.Fatal("unexpected request")
					return nil, nil
				}
			})
			gs, err := s.fetch(context.Background(), config{})
			switch mode {
			case "reuse":
				if err != nil || logins != 0 || len(gs) != 1 {
					t.Fatal(err)
				}
			case "refresh":
				if err != nil || logins != 0 || len(gs) != 1 {
					t.Fatal(err)
				}
				var saved []cookie
				if err := readJSON(a.path(cookieFile), &saved); err != nil || newJar(saved).value("_WEU") != "rotated" {
					t.Fatalf("refreshed cookie not persisted: %+v (%v)", saved, err)
				}
			case "offline":
				if err == nil || logins != 0 {
					t.Fatal("spurious login")
				}
			case "expired":
				if err != nil || logins != 1 || len(gs) != 1 {
					t.Fatal(err)
				}
			case "expired-again":
				if !errors.Is(err, expired) || logins != 1 || queries != 2 {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestRenewalOutageDoesNotTriggerPasswordLogin(t *testing.T) {
	t.Parallel()
	for _, failedAt := range []string{"/login", "/cas", "register"} {
		t.Run(failedAt, func(t *testing.T) {
			a, _, _ := newTestApp(t)
			if err := saveJSON(a.path(cookieFile), map[string]string{"TGC": "valid"}); err != nil {
				t.Fatal(err)
			}
			s := a.newSession(nil)
			loginHits := 0
			s.Transport = transport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/login" {
					loginHits++
					if failedAt != "/login" {
						res := response(r, 302, "")
						res.Header.Set("Location", jw+"/cas?ticket=SECRET")
						return res, nil
					}
				}
				if r.URL.Path == "/cas" && failedAt == "register" {
					return response(r, 200, ""), nil
				}
				return response(r, 500, ""), nil
			})
			_, err := s.fetch(t.Context(), config{JWXT: jwxtConfig{Username: "student", Password: "dummy"}})
			if loginHits != 1 || err == nil || !strings.Contains(err.Error(), "HTTP 500") || strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("unexpected fallback during outage: loginHits=%d err=%v", loginHits, err)
			}
		})
	}
}

func TestCookieTTLIdentityAndDefaults(t *testing.T) {
	t.Parallel()
	// Array import without explicit domain routes TGC to SSO domain.
	cs, err := parseCookies(`[{"name":"TGC","value":"tok"}]`, true)
	if err != nil || len(cs) != 1 || cs[0].Domain != ssoDomain {
		t.Fatalf("array TGC domain default failed: %+v (%v)", cs, err)
	}

	// Switching between host-only and explicit same-domain must replace/delete cleanly.
	u, _ := url.Parse(jw + "/")
	j := newJar(nil)
	j.SetCookies(u, []*http.Cookie{{Name: "session", Value: "v1", Path: "/"}})
	j.SetCookies(u, []*http.Cookie{{Name: "session", Value: "v2", Path: "/", Domain: jwHost}})
	j.SetCookies(u, []*http.Cookie{{Name: "session", Value: "v3", Path: "/"}})
	if got := newJar(j.snapshot()).Cookies(u); len(got) != 1 || got[0].Value != "v3" {
		t.Fatalf("host-only/domain replace diverged: %+v snapshot=%+v", got, j.snapshot())
	}
	j.markClean()
	j.SetCookies(u, []*http.Cookie{{Name: "session", Domain: jwHost, Path: "/", MaxAge: -1}})
	if !j.changed() || len(j.snapshot()) != 0 || len(newJar(j.snapshot()).Cookies(u)) != 0 {
		t.Fatalf("host-only deletion via explicit domain failed: dirty=%t snapshot=%+v", j.changed(), j.snapshot())
	}

	// Expiry is persisted, extending expiry marks jar dirty, and expired cookies are pruned.
	j2 := newJar(nil)
	exp1 := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	exp2 := exp1.Add(time.Hour)
	j2.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "same", Path: "/", Expires: exp1}})
	j2.markClean()
	j2.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "same", Path: "/", Expires: exp2}})
	if !j2.changed() {
		t.Fatal("extending cookie expiry did not mark jar dirty")
	}
	expired := cookie{Name: "old", Value: "v", Domain: jwHost, Path: "/", Secure: true, Expires: time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)}
	if got := newJar([]cookie{expired}).Cookies(u); len(got) != 0 {
		t.Fatalf("expired cookie resurrected: %+v", got)
	}
}

func TestSessionHardeningRegressions(t *testing.T) {
	t.Parallel()
	// Malformed rows are rejected; large numeric WID preserves exact precision; string false/0 flags are falsy.
	for _, badRow := range []string{
		`{}`, `{"XNXQDM":"T","KCH":"CS","KCM":"课程"}`, `{"XNXQDM":"T","KCH":"CS","KCM":"课程","XSZCJ":{"error":1}}`,
		`{"KCH":"CS","XSZCJ":null}`, `{"KCH":"CS","XSZCJ":"  "}`, `{"XH":[],"KCH":"CS","XSZCJ":"90"}`,
	} {
		a, _, _ := newTestApp(t)
		s := a.newSession(nil)
		s.Transport = transport(func(r *http.Request) (*http.Response, error) {
			return response(r, 200, `{"code":"0","datas":{"cxwdcj":{"rows":[`+badRow+`]}}}`), nil
		})
		if _, err := s.pages(context.Background(), ""); err == nil {
			t.Fatalf("accepted malformed row %s", badRow)
		}
	}
	a, _, _ := newTestApp(t)
	s := a.newSession(nil)
	s.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(r, 200, `{"code":"0","datas":{"cxwdcj":{"rows":[{"KCH":"A","WID":9007199254740993,"XSZCJ":90.0,"FXCJ":"0"}]}}}`), nil
	})
	gs, err := s.pages(context.Background(), "")
	if err != nil || len(gs) != 1 || gs[0].ID != "9007199254740993" || gs[0].Items {
		t.Fatalf("precision/flag regression: %+v (%v)", gs, err)
	}
	var ssoFlags ssoReply
	if err := json.Unmarshal([]byte(`{"data":{"mfa":"false","captcha":"0"}}`), &ssoFlags); err != nil || ssoFlags.risk() {
		t.Fatalf("string false/0 flagged as risk: %+v (%v)", ssoFlags, err)
	}

	// Canceled requests strip URLs/tokens from returned errors.
	ctx, cancel := context.WithCancel(context.Background())
	cancelHTTP := transport(func(r *http.Request) (*http.Response, error) { cancel(); return nil, context.Canceled })
	a2, _, _ := newTestApp(t)
	a2.notifyClient = &http.Client{Transport: cancelHTTP, CheckRedirect: noRedirect}
	if err := a2.send(ctx, config{Bark: barkConfig{Server: "https://notify.test", Key: "SECRET_KEY"}}, notification{}); !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "SECRET_KEY") {
		t.Fatalf("bark cancel leaked secret: %v", err)
	}
	s2 := a2.newSession(nil)
	s2.Transport = cancelHTTP
	if _, _, err := s2.request(ctx, jw+"/cas?ticket=SECRET_TICKET", nil); !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "SECRET_TICKET") {
		t.Fatalf("school cancel leaked ticket: %v", err)
	}

	// Renewal that still yields 401 drops stale TGC and falls back to full password login when credentials exist.
	a3, _, _ := newTestApp(t)
	if err := saveJSON(a3.path(cookieFile), []cookie{
		{Name: "TGC", Value: "stale", Domain: ssoDomain, Path: "/", Secure: true},
		{Name: "_WEU", Value: "old", Domain: jwHost, Path: "/", Secure: true},
	}); err != nil {
		t.Fatal(err)
	}
	s3 := a3.newSession(nil)
	var renewals, freshLogins int
	s3.Transport = transport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/login":
			if _, err := r.Cookie("TGC"); err == nil {
				renewals++
				res := response(r, 302, "")
				res.Header.Set("Location", jw+"/cas?ticket=t")
				return res, nil
			}
			freshLogins++
			return response(r, 200, ""), nil
		case "/cas":
			res := response(r, 200, "")
			res.Header.Set("Set-Cookie", "_WEU=bad; Path=/")
			return res, nil
		case "/jwapp/sys/cjzhcxapp/*default/index.do":
			return response(r, 200, ""), nil
		case "/jwapp/sys/cjzhcxapp/modules/wdcj/cxwdcj.do":
			return response(r, 401, ""), nil
		default:
			t.Fatal(r.URL.Path)
			return nil, nil
		}
	})
	if _, err := s3.fetch(context.Background(), config{JWXT: jwxtConfig{Username: "u", Password: "p"}}); err == nil || renewals != 1 || freshLogins != 1 {
		t.Fatalf("expected single renewal + fallback password login, got err=%v renewals=%d freshLogins=%d", err, renewals, freshLogins)
	}
}

func TestBrowserCookieExpiration(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"expires", "expirationDate"} {
		for _, exp := range []string{"12345678.25", `"12345678.25"`, `"invalid-date"`} {
			raw := fmt.Sprintf(`[{"name":"sid","value":"test",%q:%s}]`, field, exp)
			if _, err := parseCookies(raw, true); err == nil {
				t.Errorf("accepted expired/invalid %s=%s", field, exp)
			}
		}
		ts := time.Now().Add(time.Hour).Unix()
		raw := fmt.Sprintf(`[{"name":"sid","value":"test",%q:%d.25}]`, field, ts)
		cs, err := parseCookies(raw, true)
		if err != nil || len(cs) != 1 {
			t.Fatal(err)
		}
		got, ok := cs[0].expiry()
		if !ok || !got.Equal(time.Unix(ts, 250000000)) {
			t.Errorf("did not preserve %s expiry: %v", field, got)
		}
	}
	cs, err := parseCookies(`[{"name":"sid","value":"test","expires":-1}]`, true)
	if err != nil || len(cs) != 1 || cs[0].Expires != "" {
		t.Errorf("browser session cookie not preserved: %v", err)
	}
}

func TestImportRequiresUsableSession(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ input, reply, remove string }{
		{"_WEU=new", `{"code":"0"}`, ""},
		{"_WEU=new", `{"code":"0","datas":{"cxwdcj":{"rows":[null]}}}`, ""},
		{"_WEU=new; TGC=only", `{"code":"0","datas":{"cxwdcj":{"rows":[]}}}`, "_WEU=; Path=/; Max-Age=0"},
		{"_WEU=new; TGC=only", `{"code":"0","datas":{"cxwdcj":{"rows":[]}}}`, "_WEU=; Path=/"},
	} {
		a, _, _ := newTestApp(t)
		const old = `{"_WEU":"old"}`
		if err := atomicWrite(a.path(cookieFile), []byte(old)); err != nil {
			t.Fatal(err)
		}
		a.stdin = strings.NewReader(test.input)
		a.schoolClient = func(cs []cookie) *session {
			return &session{app: a, Client: &http.Client{Jar: newJar(cs), Transport: transport(func(r *http.Request) (*http.Response, error) {
				res := response(r, 200, test.reply)
				if test.remove != "" {
					res.Header.Set("Set-Cookie", test.remove)
				}
				return res, nil
			})}}
		}
		if err := a.run(t.Context(), []string{"cookie", "-i"}); err == nil {
			t.Error("accepted unusable session")
		}
		if data, err := os.ReadFile(a.path(cookieFile)); err != nil || string(data) != old {
			t.Errorf("import modified the original session: %v", err)
		}
	}
}

func TestTGCOnlySentToSSO(t *testing.T) {
	t.Parallel()
	j := newJar([]cookie{{Name: "TGC", Value: "ticket", Path: "/", Domain: ".bistu.edu.cn", Secure: true}})
	for _, raw := range []string{listURL, loginURL} {
		u, _ := url.Parse(raw)
		if got := len(j.Cookies(u)); (got == 1) != (raw == loginURL) {
			t.Errorf("unexpected TGC scope at %s", u.Hostname())
		}
	}
}

func TestQuotedCookiesAndRenewGuards(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`Cookie: _WEU=ok; route="12345"`,
		`[{"name":"_WEU","value":"ok"},{"name":"route","value":"\"12345\""}]`,
		`{"_WEU":"ok","route":"\"12345\""}`,
	} {
		cs, err := parseCookies(raw, true)
		if err != nil || len(cs) != 2 {
			t.Fatalf("quoted cookie rejected (%s): %v", raw, err)
		}
		j := newJar(cs)
		data, _ := json.Marshal(j.snapshot())
		reloaded, err := parseCookies(string(data), false)
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(listURL)
		var route *http.Cookie
		for _, c := range newJar(reloaded).Cookies(u) {
			if c.Name == "route" {
				route = c
			}
		}
		if route == nil || route.Value != "12345" || !route.Quoted {
			t.Fatalf("quoted cookie lost on reload: %+v", route)
		}
	}
	if _, err := parseCookies(`route="a"b"`, true); err == nil {
		t.Fatal("accepted inner quote in cookie value")
	}

	// Empty TGC on another host must not hide a valid SSO TGC during renew.
	a, _, _ := newTestApp(t)
	s := a.newSession([]cookie{
		{Name: "TGC", Value: "valid", Domain: ssoDomain, Path: "/", Secure: true},
		{Name: "TGC", Value: "", Domain: jwHost, Path: "/", Secure: true},
	})
	s.Transport = transport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/login":
			if ck, err := r.Cookie("TGC"); err != nil || ck.Value != "valid" {
				t.Fatalf("missing SSO TGC: %v", err)
			}
			res := response(r, 302, "")
			res.Header.Set("Location", "https://JWXT.BISTU.EDU.CN/cas?ticket=ok")
			return res, nil
		case "/cas", "/jwapp/sys/cjzhcxapp/*default/index.do":
			return response(r, 200, ""), nil
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
			return nil, nil
		}
	})
	if ok, err := s.renew(t.Context()); err != nil || !ok {
		t.Fatalf("renew failed with shadowed TGC / uppercase host: ok=%t err=%v", ok, err)
	}

	// Permanent network/TLS error during renew must propagate instead of retrying loginURL via passwordLogin.
	loginHits := 0
	s2 := a.newSession([]cookie{{Name: "TGC", Value: "valid", Domain: ssoDomain, Path: "/", Secure: true}})
	s2.Transport = transport(func(r *http.Request) (*http.Response, error) {
		loginHits++
		return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: x509.UnknownAuthorityError{}}
	})
	if _, err := s2.renew(t.Context()); err == nil || loginHits != 1 {
		t.Fatalf("renew swallowed permanent TLS error: err=%v hits=%d", err, loginHits)
	}
}

func TestSafeNetErrAndSyscallErrno(t *testing.T) {
	t.Parallel()
	if got := safeNetErr(nil); got != "" {
		t.Fatalf("safeNetErr(nil) = %q", got)
	}
	opRefused := &url.Error{
		Op:  "Get",
		URL: "https://jwxt.bistu.edu.cn/cas?ticket=SECRET",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}},
	}
	if got := safeNetErr(opRefused); got != syscall.ECONNREFUSED.Error() || strings.Contains(got, "SECRET") || got == "*net.OpError" {
		t.Fatalf("syscall.Errno not unwrapped cleanly: %q", got)
	}
	if got := safeNetErr(unix.EHOSTUNREACH); got != unix.EHOSTUNREACH.Error() {
		t.Fatalf("unix.Errno mismatch: %q", got)
	}
	if got := safeNetErr(&net.DNSError{IsTimeout: true}); got != "DNS 解析超时" {
		t.Fatalf("DNS timeout mismatch: %q", got)
	}
	if got := safeNetErr(io.ErrUnexpectedEOF); got != "连接被对端关闭" {
		t.Fatalf("EOF mismatch: %q", got)
	}
	if got := safeNetErr(context.DeadlineExceeded); got != "请求超时" {
		t.Fatalf("DeadlineExceeded mismatch: %q", got)
	}
}

func TestSessionRefactorRegressions(t *testing.T) {
	t.Parallel()

	// Renew propagates permanent TLS error from consume instead of falling back to passwordLogin.
	a, _, _ := newTestApp(t)
	s := a.newSession([]cookie{{Name: "TGC", Value: "valid", Domain: ssoDomain, Path: "/", Secure: true}})
	s.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/login" {
			res := response(r, 302, "")
			res.Header.Set("Location", jw+"/cas?ticket=t")
			return res, nil
		}
		return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: x509.UnknownAuthorityError{}}
	})
	if ok, err := s.renew(t.Context()); ok || !isPermanentTLSErr(err) {
		t.Fatalf("renew swallowed permanent TLS error from consume: ok=%t err=%v", ok, err)
	}

	// TGC-only cookie file skips guaranteed-401 probe to listURL and goes straight to /login renewal.
	a2, _, _ := newTestApp(t)
	if err := saveJSON(a2.path(cookieFile), []cookie{
		{Name: "TGC", Value: "valid", Domain: ssoDomain, Path: "/", Secure: true},
	}); err != nil {
		t.Fatal(err)
	}
	listHits := 0
	s2 := a2.newSession(nil)
	s2.Transport = transport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/login":
			res := response(r, 302, "")
			res.Header.Set("Location", jw+"/cas?ticket=ok")
			return res, nil
		case "/cas":
			res := response(r, 200, "")
			res.Header.Set("Set-Cookie", "_WEU=fresh; Path=/")
			return res, nil
		case "/jwapp/sys/cjzhcxapp/*default/index.do":
			return response(r, 200, ""), nil
		case "/jwapp/sys/cjzhcxapp/modules/wdcj/cxwdcj.do":
			listHits++
			return response(r, 200, `{"code":"0","datas":{"cxwdcj":{"rows":[{"XH":"u","KCH":"CS","KCM":"   ","XSZCJ":" 95 ","XF":" 3.0 "}]}}}`), nil
		default:
			t.Fatalf("unexpected request %s", r.URL.Path)
			return nil, nil
		}
	})
	gs, err := s2.fetch(t.Context(), config{JWXT: jwxtConfig{Username: "u", Password: "p"}})
	if err != nil || listHits != 1 || len(gs) != 1 || gs[0].Name != "未知课程" || gs[0].Score != "95" || gs[0].Credit != "3.0" {
		t.Fatalf("TGC-only fetch/trim regression: listHits=%d gs=%+v err=%v", listHits, gs, err)
	}

	// Case-insensitive MFA detection in ssoReply.risk().
	if !(ssoReply{Msg: "需要mfa验证"}).risk() {
		t.Fatal("lowercase mfa not detected as risk")
	}

	// Non-scalar details item values are skipped cleanly rather than formatted as map[...].
	s3 := a2.newSession(nil)
	s3.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(r, 200, `{"code":"0","datas":{"details":{"itemScores":[{"code":"PSCJ","value":{"nested":1}},{"code":"QMCJ","value":" 91 "}]}}}`), nil
	})
	g := grade{ID: "wid1", Items: true}
	if err := s3.details(t.Context(), &g); err != nil || g.Usual != "" || g.Final != "91" {
		t.Fatalf("details non-scalar regression: %+v (%v)", g, err)
	}

	// Non-2xx non-JSON submit failure reports HTTP status cleanly.
	s4 := a2.newSession(nil)
	s4.Transport = transport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/login":
			res := response(r, 200, "")
			res.Header.Add("Set-Cookie", "COOKIE_INFO="+url.PathEscape(`{"data":{"flowKey":"flow"}}`)+"; Path=/")
			return res, nil
		case "/api/reset/rules":
			return response(r, 200, `{"code":200,"data":{"encrypt":{"publicKey":"BN6l0mvj55Fvvas/vgLD8/xYTA9Ni1+zsKivNpJJ1Scw7th3Wr3ZH/+GnF/rdULFRQR7Zs05t9Zz7z5MbQlvnm0="}}}`), nil
		case "/username-password/login":
			return response(r, 503, "<html>maintenance</html>"), nil
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
			return nil, nil
		}
	})
	if err := s4.passwordLogin(t.Context(), config{JWXT: jwxtConfig{Username: "u", Password: "p"}}); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("expected HTTP 503 diagnostic, got %v", err)
	}
}
