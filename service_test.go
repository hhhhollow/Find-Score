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
