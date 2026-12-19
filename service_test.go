package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

// Run the service lifecycle on both CI platforms, without a real LaunchAgent.
func TestServiceLifecycle(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{
		"stop", "stop-probe-denied", "stop-unconfirmed", "stop-canceled",
		"restart", "restart-unconfirmed", "restart-bootstrap-failed", "restart-canceled",
		"start-bootstrap-failed", "status-unloaded",
	} {
		t.Run(mode, func(t *testing.T) {
			a, stdout, _ := newTestApp(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if err := atomicWrite(a.path(configFile), []byte(`{"jwxt":{"username":"test","password":"test"},"bark":{"key":"test"}}`)); err != nil {
				t.Fatal(err)
			}
			path := a.path("job.plist")
			old := plist(a.exe, a.dir, 5)
			newDef := plist(a.exe, a.dir, 20)
			action, _, _ := strings.Cut(mode, "-")
			loaded := action != "start" && action != "status"
			if loaded {
				if err := atomicWrite(path, old); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "stop-canceled" {
				cancel()
			}
			var probes, unloads, attempts int
			denied := errors.New("permission denied")
			controller := launchControl{
				print: func(ctx context.Context, target string) ([]byte, bool, error) {
					probes++
					if mode == "stop-probe-denied" || strings.HasSuffix(mode, "unconfirmed") && probes == 2 {
						return nil, false, denied
					}
					return nil, loaded, ctx.Err()
				},
				run: func(ctx context.Context, args ...string) error {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					switch args[0] {
					case "bootout":
						unloads++
						loaded = false
						if mode == "restart-canceled" {
							cancel()
						}
					case "enable":
					case "bootstrap":
						data, err := os.ReadFile(path)
						if err != nil {
							t.Fatal(err)
						}
						if bytes.Equal(data, newDef) {
							attempts++
							if strings.HasSuffix(mode, "bootstrap-failed") {
								return errors.New("cannot bootstrap")
							}
						} else if !bytes.Equal(data, old) {
							t.Fatal("unexpected definition")
						}
						loaded = true
					default:
						t.Fatalf("unexpected command %v", args)
					}
					return nil
				},
			}
			err := a.manageService(ctx, action, path, "gui/test", controller)
			data, readErr := os.ReadFile(path)
			if mode == "stop" || mode == "restart" {
				if err != nil || unloads != 1 || probes < 2 {
					t.Fatal("service change not confirmed", err, probes, unloads)
				}
				if mode == "stop" && (!os.IsNotExist(readErr) || loaded) {
					t.Fatal("stop did not unload and remove plist")
				}
				if mode == "restart" && (!loaded || !bytes.Equal(data, newDef)) {
					t.Fatal("new definition not loaded")
				}
				return
			}
			if err == nil || strings.Contains(stdout.String(), "已停止") {
				t.Fatal("operation unexpectedly succeeded", stdout)
			}
			if strings.HasSuffix(mode, "canceled") && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if mode == "stop-probe-denied" && (!errors.Is(err, denied) || unloads > 0) {
				t.Fatal("probe failure allowed unload")
			}
			if mode == "status-unloaded" && !errors.Is(err, unloaded) {
				t.Fatal(err)
			}
			if strings.HasSuffix(mode, "bootstrap-failed") && attempts != 3 {
				t.Fatal("incorrect retry count", attempts)
			}
			if action == "start" || action == "status" {
				if loaded || !os.IsNotExist(readErr) {
					t.Fatal("unexpected plist or loaded job")
				}
				return
			}
			if !bytes.Equal(data, old) {
				t.Fatal("lost previous definition", readErr)
			}
			if mode != "stop-unconfirmed" && !loaded {
				t.Fatal("previous job was not restored", err)
			}
			if mode == "restart-unconfirmed" && attempts != 0 {
				t.Fatal("new job loaded after failed probe")
			}
		})
	}
}

func TestServiceRestoreEdgeCases(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"probe-always-denied", "async-cancel", "missing-old-bootstrap-failed"} {
		t.Run(mode, func(t *testing.T) {
			a, _, _ := newTestApp(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if err := atomicWrite(a.path(configFile), []byte(`{"jwxt":{"username":"test","password":"test"},"bark":{"key":"test"}}`)); err != nil {
				t.Fatal(err)
			}
			path := a.path("job.plist")
			old := plist(a.exe, a.dir, 5)
			if mode != "missing-old-bootstrap-failed" {
				if err := atomicWrite(path, old); err != nil {
					t.Fatal(err)
				}
			}
			loaded := true
			probes, bootstraps := 0, 0
			ctl := launchControl{
				print: func(ctx context.Context, target string) ([]byte, bool, error) {
					probes++
					if mode == "probe-always-denied" && probes >= 2 {
						return nil, false, errors.New("denied")
					}
					if mode == "async-cancel" && probes == 3 {
						loaded = false
					}
					return nil, loaded, ctx.Err()
				},
				run: func(ctx context.Context, args ...string) error {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					switch args[0] {
					case "bootout":
						if mode == "async-cancel" {
							cancel()
							return nil
						}
						loaded = false
					case "bootstrap":
						bootstraps++
						if mode == "missing-old-bootstrap-failed" {
							return errors.New("bootstrap failed")
						}
						loaded = true
					}
					return nil
				},
			}
			err := a.manageService(ctx, "restart", path, "gui/test", ctl)
			if err == nil {
				t.Fatal("expected failure")
			}
			switch mode {
			case "probe-always-denied":
				if bootstraps != 0 {
					t.Fatalf("bootstrapped despite persistent probe failure: %d", bootstraps)
				}
			case "async-cancel":
				if !loaded || bootstraps != 1 {
					t.Fatalf("did not wait for async bootout and restore: loaded=%t bootstraps=%d err=%v", loaded, bootstraps, err)
				}
			case "missing-old-bootstrap-failed":
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Fatalf("failed new plist leaked on disk: %v", statErr)
				}
			}
		})
	}
}

func TestServiceBackgroundMigrationAndUnavailableGUI(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"gui-unavailable", "migrate-restart", "migrate-rollback", "stop-legacy", "status-legacy", "status-duplicate"} {
		t.Run(mode, func(t *testing.T) {
			a, stdout, _ := newTestApp(t)
			if err := atomicWrite(a.path(configFile), []byte(`{"jwxt":{"username":"test","password":"test"},"bark":{"key":"test"}}`)); err != nil {
				t.Fatal(err)
			}
			path := a.path("job.plist")
			newDef := plist(a.exe, a.dir, 20)
			oldDef := bytes.ReplaceAll(plist(a.exe, a.dir, 5), []byte("<key>LimitLoadToSessionType</key><string>Background</string>\n"), nil)
			if bytes.Contains(oldDef, []byte("LimitLoadToSessionType")) || bytes.Equal(oldDef, newDef) {
				t.Fatal("failed to construct legacy plist")
			}
			userLoaded := mode == "status-duplicate"
			guiLoaded := mode != "gui-unavailable"
			guiUnavailable := mode == "gui-unavailable"
			if mode == "migrate-restart" || mode == "migrate-rollback" || mode == "stop-legacy" || mode == "status-legacy" {
				if err := atomicWrite(path, oldDef); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "status-duplicate" {
				if err := atomicWrite(path, newDef); err != nil {
					t.Fatal(err)
				}
			}
			var bootstrappedDomains []string
			ctl := launchControl{
				print: func(ctx context.Context, target string) ([]byte, bool, error) {
					if strings.HasPrefix(target, "gui/") {
						if guiUnavailable {
							return nil, false, domainUnavailable
						}
						return []byte("gui/501/test = {\n\tstate = not running\n\truns = 3\n\tlast exit code = 0\n}\n"), guiLoaded, nil
					}
					return []byte("user/501/test = {\n\tstate = not running\n\truns = 5\n\tlast exit code = 0\n}\n"), userLoaded, nil
				},
				run: func(ctx context.Context, args ...string) error {
					switch args[0] {
					case "bootout":
						if strings.HasPrefix(args[1], "gui/") {
							guiLoaded = false
						} else {
							userLoaded = false
						}
					case "enable":
					case "bootstrap":
						bootstrappedDomains = append(bootstrappedDomains, args[1])
						if mode == "migrate-rollback" && args[1] == "user/501" {
							return errors.New("bootstrap user failed")
						}
						if args[1] == "gui/501" {
							guiLoaded = true
						} else {
							userLoaded = true
						}
					default:
						t.Fatalf("unexpected command %v", args)
					}
					return nil
				},
			}
			action := "restart"
			switch mode {
			case "stop-legacy":
				action = "stop"
			case "status-legacy", "status-duplicate":
				action = "status"
			}
			err := a.manageService(t.Context(), action, path, "user/501", ctl)
			switch mode {
			case "gui-unavailable":
				if err != nil || !userLoaded {
					t.Fatalf("expected start/restart to succeed with unavailable gui domain: err=%v userLoaded=%t", err, userLoaded)
				}
			case "migrate-restart":
				if err != nil || !userLoaded || guiLoaded {
					t.Fatalf("migration failed: err=%v userLoaded=%t guiLoaded=%t", err, userLoaded, guiLoaded)
				}
				got, readErr := os.ReadFile(path)
				if readErr != nil || !bytes.Equal(got, newDef) {
					t.Fatalf("migrated plist mismatch: %v", readErr)
				}
			case "migrate-rollback":
				if err == nil || userLoaded || !guiLoaded {
					t.Fatalf("rollback failed: err=%v userLoaded=%t guiLoaded=%t", err, userLoaded, guiLoaded)
				}
				got, readErr := os.ReadFile(path)
				if readErr != nil || !bytes.Equal(got, oldDef) {
					t.Fatalf("old plist was not restored: %v", readErr)
				}
				if len(bootstrappedDomains) == 0 || bootstrappedDomains[len(bootstrappedDomains)-1] != "gui/501" {
					t.Fatalf("expected rollback bootstrap to gui/501, got %v", bootstrappedDomains)
				}
			case "stop-legacy":
				if err != nil || guiLoaded || userLoaded {
					t.Fatalf("stop-legacy failed: err=%v guiLoaded=%t userLoaded=%t", err, guiLoaded, userLoaded)
				}
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Fatalf("plist still exists after stop-legacy: %v", statErr)
				}
			case "status-legacy":
				if err == nil || errors.Is(err, unloaded) || !strings.Contains(stdout.String(), "旧版图形会话") {
					t.Fatalf("expected legacy session warning, got err=%v out=%s", err, stdout.String())
				}
			case "status-duplicate":
				if err == nil || errors.Is(err, unloaded) || !strings.Contains(stdout.String(), "旧版图形会话") {
					t.Fatalf("expected duplicate legacy session warning, got err=%v out=%s", err, stdout.String())
				}
			}
		})
	}
}

func TestServiceRefactorRegressions(t *testing.T) {
	t.Parallel()

	// plist cleans trailing slash on dir for StandardErrorPath.
	for _, dir := range []string{"/tmp/dir/", "/"} {
		data := string(plist("/usr/local/bin/find-score", dir, 20))
		if strings.Contains(data, "//launchd.stderr.log") {
			t.Fatalf("plist produced double slash for dir %q:\n%s", dir, data)
		}
	}

	// bootstrap stops immediately when context is canceled during a failed attempt.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	attempts := 0
	ctl := launchControl{
		run: func(_ context.Context, args ...string) error {
			if args[0] == "bootstrap" {
				attempts++
				cancel()
				return context.Canceled
			}
			return nil
		},
	}
	if err := ctl.bootstrap(ctx, launchJob{domain: "user/501"}, "/tmp/job.plist"); !errors.Is(err, context.Canceled) || attempts != 1 {
		t.Fatalf("bootstrap retried after cancellation: err=%v attempts=%d", err, attempts)
	}

	// start prints config warnings to stderr, while render emits clean XML without warnings.
	a, stdout, stderr := newTestApp(t)
	if err := atomicWrite(a.path(configFile), []byte(`{"jwxt":{"username":"u","password":"p"},"bark":{"key":"k"},"typo_key":1}`)); err != nil {
		t.Fatal(err)
	}
	noop := launchControl{
		print: func(context.Context, string) ([]byte, bool, error) { return nil, false, nil },
		run:   func(context.Context, ...string) error { return nil },
	}
	if err := a.manageService(t.Context(), "render", a.path("job.plist"), "user/501", noop); err != nil {
		t.Fatal(err)
	}
	if stderr.Len() != 0 || !strings.HasPrefix(stdout.String(), "<?xml") {
		t.Fatalf("render output polluted: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if err := a.manageService(t.Context(), "start", a.path("job.plist"), "user/501", noop); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "typo_key") {
		t.Fatalf("start did not surface config warnings to stderr: %q", stderr.String())
	}
}
