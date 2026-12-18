package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccountOwnerErrors(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"invalid-id", "unreadable-marker", "conflicting-status", "missing-config", "invalid-config"} {
		t.Run(mode, func(t *testing.T) {
			a, _, _ := newTestApp(t)
			const original = `{"_WEU":"old"}`
			if err := atomicWrite(a.path(cookieFile), []byte(original)); err != nil {
				t.Fatal(err)
			}
			if err := a.setAccountOwner(accountID("A")); err != nil {
				t.Fatal(err)
			}
			if mode != "missing-config" {
				cfg := `{"jwxt":{"username":"B"}}`
				if mode == "invalid-config" {
					cfg = "{"
				}
				if err := atomicWrite(a.path(configFile), []byte(cfg)); err != nil {
					t.Fatal(err)
				}
			}
			marker := a.path(".accounts/.current")
			switch mode {
			case "invalid-id":
				if err := atomicWrite(marker, []byte("damaged")); err != nil {
					t.Fatal(err)
				}
			case "unreadable-marker":
				if err := os.Remove(marker); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(marker, 0700); err != nil {
					t.Fatal(err)
				}
			case "conflicting-status":
				if err := saveJSON(a.path(statusFile), status{Account: accountID("B"), State: "HEALTHY"}); err != nil {
					t.Fatal(err)
				}
			}
			for _, args := range [][]string{{"cookie"}, {"cookie", "--clear"}} {
				if err := a.run(t.Context(), args); err == nil {
					t.Errorf("%v accepted ambiguous owner", args)
				}
			}
			if data, err := os.ReadFile(a.path(cookieFile)); err != nil || string(data) != original {
				t.Fatalf("lost original cookie: %v", err)
			}
		})
	}
}

func TestAccountSwitchResume(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestApp(t)
	for user, data := range map[string]map[string]string{
		"A": {cookieFile: "A cookie", cacheFile: "A scores", progressFile: "A progress"},
		"B": {cookieFile: "B cookie", cacheFile: "B scores", progressFile: "B progress"},
	} {
		dir := a.path(filepath.Join(accountsDir, accountID(user)))
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for name, v := range data {
			// The process exited after moving A's cookie, before moving the rest.
			path := filepath.Join(dir, name)
			if user == "A" && name != cookieFile {
				path = a.path(name)
			}
			if err := atomicWrite(path, []byte(v)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := a.setAccountOwner(accountID("A")); err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"B", "A", "B"} {
		if err := atomicWrite(a.path(configFile), fmt.Appendf(nil, `{"jwxt":{"username":%q}}`, user)); err != nil {
			t.Fatal(err)
		}
		if err := a.run(t.Context(), []string{"cookie", "--clear"}); err != nil {
			t.Fatal(err)
		}
		if user == "B" {
			path := filepath.Join(a.path(accountsDir), accountID("A"), cookieFile)
			if data, err := os.ReadFile(path); err != nil || string(data) != "A cookie" {
				t.Fatalf("lost archived A cookie: %v", err)
			}
		}
		for file, kind := range map[string]string{cacheFile: "scores", progressFile: "progress"} {
			if data, err := os.ReadFile(a.path(file)); err != nil || string(data) != user+" "+kind {
				t.Fatalf("wrong %s for %s: %v", kind, user, err)
			}
		}
		if err := atomicWrite(a.path(cookieFile), []byte(user+" cookie")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLegacyAccountVerification(t *testing.T) {
	t.Parallel()
	for _, xh := range []string{"", "A", "B"} {
		t.Run("student-"+xh, func(t *testing.T) {
			a, _, _ := newTestApp(t)
			for name, data := range map[string]string{cookieFile: `{"_WEU":"cookie"}`, cacheFile: `{"T|CS":"85"}`, configFile: `{"jwxt":{"username":"B","password":"p"},"bark":{"key":"dummy"}}`} {
				if err := atomicWrite(a.path(name), []byte(data)); err != nil {
					t.Fatal(err)
				}
			}
			a.schoolClient = func(cs []cookie) *session {
				return &session{app: a, Client: &http.Client{Jar: newJar(cs), Transport: transport(func(r *http.Request) (*http.Response, error) {
					if r.URL.String() != listURL {
						return response(r, 401, ""), nil
					}
					row := fmt.Sprintf(`{"XH":%q,"XNXQDM":"T","KCH":"CS","XSZCJ":"90"}`, xh)
					return response(r, 200, `{"code":"0","datas":{"cxwdcj":{"rows":[`+row+`]}}}`), nil
				})}}
			}
			pushes := 0
			a.notifyClient = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
				pushes++
				return response(r, 200, `{"code":200}`), nil
			})}
			err := a.run(context.Background(), []string{"check", "--manual"})
			if xh == "B" {
				if err != nil || pushes != 1 || !strings.Contains(fmt.Sprint(a.stdout), "85 → 90") {
					t.Fatal("lost verified history", err, a.stdout)
				}
			} else {
				if err == nil || pushes != 0 {
					t.Fatal("unverified account reused", err, pushes)
				}
				files, _ := filepath.Glob(a.path(".accounts/*/" + cacheFile))
				if len(files) != 1 {
					t.Fatalf("unverified cache not preserved separately: %v", files)
				}
			}
		})
	}
}

func TestArchiveConflictPreservesCurrentAccount(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestApp(t)
	if err := a.setAccountOwner(accountID("A")); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"_WEU":"session-a"}`)
	if err := atomicWrite(a.path(cookieFile), raw); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(a.path(accountsDir), accountID("B"))
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveJSON(filepath.Join(target, statusFile), status{Account: accountID("C"), State: "HEALTHY"}); err != nil {
		t.Fatal(err)
	}
	if err := a.switchAccount(t.Context(), "B", false); err == nil {
		t.Fatal("restored another user's health history")
	}
	if got, err := a.currentAccountOwner(); err != nil || got != accountID("A") {
		t.Fatal("owner changed", err)
	}
	if got, err := os.ReadFile(a.path(cookieFile)); err != nil || string(got) != string(raw) {
		t.Fatal("current cookie changed", err)
	}

	// Non-regular file in target archive must also fail before archiving the current account.
	if err := os.Remove(filepath.Join(target, statusFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(target, cookieFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := a.switchAccount(t.Context(), "B", false); err == nil {
		t.Fatal("archived current account despite invalid target file")
	}
	if got, err := a.currentAccountOwner(); err != nil || got != accountID("A") {
		t.Fatalf("owner changed on invalid target file: %q (%v)", got, err)
	}
	if got, err := os.ReadFile(a.path(cookieFile)); err != nil || string(got) != string(raw) {
		t.Fatal("current cookie moved on invalid target file", err)
	}
}

func TestLegacyPreflightAndCookieImportPreserveOwner(t *testing.T) {
	t.Parallel()
	// Failed unassigned preflight must not mutate .accounts/.current to unassigned.
	a, _, _ := newTestApp(t)
	if err := atomicWrite(a.path(cacheFile), []byte(`{"T|CS":"80"}`)); err != nil {
		t.Fatal(err)
	}
	unassignedDir := filepath.Join(a.path(accountsDir), unassigned)
	if err := os.MkdirAll(unassignedDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(filepath.Join(unassignedDir, cacheFile), []byte(`{"T|OLD":"70"}`)); err != nil {
		t.Fatal(err)
	}
	if err := a.switchAccount(t.Context(), "A", false); err == nil {
		t.Fatal("expected unassigned conflict error")
	}
	if _, err := os.Stat(filepath.Join(a.path(accountsDir), ".current")); !os.IsNotExist(err) {
		t.Fatalf("failed preflight wrote .current: %v", err)
	}

	// Running cookie -i on a legacy directory with a valid matching old cookie preserves history.
	a2, _, _ := newTestApp(t)
	for name, data := range map[string]string{
		configFile: `{"jwxt":{"username":"A","password":"pw"},"bark":{"key":"k"}}`,
		cookieFile: `{"_WEU":"old-valid"}`,
		cacheFile:  `{"T|CS":"85"}`,
	} {
		if err := atomicWrite(a2.path(name), []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	a2.schoolClient = func(cs []cookie) *session {
		return &session{app: a2, Client: &http.Client{Jar: newJar(cs), Transport: transport(func(r *http.Request) (*http.Response, error) {
			return response(r, 200, `{"code":"0","datas":{"cxwdcj":{"rows":[{"XH":"A","XNXQDM":"T","KCH":"CS","XSZCJ":"85"}]}}}`), nil
		})}}
	}
	a2.stdin = strings.NewReader("_WEU=fresh")
	if err := a2.run(t.Context(), []string{"cookie", "-i"}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(a2.path(cacheFile)); err != nil || string(got) != `{"T|CS":"85"}` {
		t.Fatalf("cookie -i quarantined verified legacy cache: %q (%v)", string(got), err)
	}
}

func TestAccountRefactorRegressions(t *testing.T) {
	t.Parallel()

	// Conflict between root cookie and target archive must fail before creating .accounts/.current.
	a, _, _ := newTestApp(t)
	if err := atomicWrite(a.path(cookieFile), []byte(`{"_WEU":"root"}`)); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(a.path(accountsDir), accountID("A"))
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(filepath.Join(target, cookieFile), []byte(`{"_WEU":"archived"}`)); err != nil {
		t.Fatal(err)
	}
	if err := a.switchAccount(t.Context(), "A", false); err == nil {
		t.Fatal("expected duplicate file conflict error")
	}
	if _, err := os.Stat(filepath.Join(a.path(accountsDir), ".current")); !os.IsNotExist(err) {
		t.Fatalf("failed preflight wrote .current: %v", err)
	}

	// Symlink at .accounts/.current is rejected.
	a2, _, _ := newTestApp(t)
	if err := os.MkdirAll(a2.path(accountsDir), 0700); err != nil {
		t.Fatal(err)
	}
	realFile := a2.path("real_owner")
	if err := atomicWrite(realFile, []byte(accountID("A")+"\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realFile, filepath.Join(a2.path(accountsDir), ".current")); err != nil {
		t.Fatal(err)
	}
	if _, err := a2.currentAccountOwner(); err == nil {
		t.Fatal("symlink .current was accepted")
	}

	// Whitespace-padded username matches XH in verifyLegacyAccount.
	a3, _, _ := newTestApp(t)
	if err := atomicWrite(a3.path(cookieFile), []byte(`{"_WEU":"valid"}`)); err != nil {
		t.Fatal(err)
	}
	a3.schoolClient = func(cs []cookie) *session {
		return &session{app: a3, Client: &http.Client{Jar: newJar(cs), Transport: transport(func(r *http.Request) (*http.Response, error) {
			return response(r, 200, `{"code":"0","datas":{"cxwdcj":{"rows":[{"XH":"B","XNXQDM":"T","KCH":"CS","XSZCJ":"90"}]}}}`), nil
		})}}
	}
	if ok, err := a3.verifyLegacyAccount(t.Context(), " B "); err != nil || !ok {
		t.Fatalf("padded username failed legacy verification: ok=%t err=%v", ok, err)
	}
}
