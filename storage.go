package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const (
	configFile   = "config.json"
	cacheFile    = "grades_cache.json"
	cookieFile   = "cookies.json"
	statusFile   = "status.json"
	progressFile = ".push_progress.json"
	accountsDir  = ".accounts"
	caFile       = "ca_intermediates.pem"
	logFile      = "grade_monitor.log"
	lockFile     = ".grade_monitor.lock"
)

type app struct {
	dir          string
	exe          string
	stdin        io.Reader
	stdout       io.Writer
	stderr       io.Writer
	stdinIsTTY   bool
	stderrIsTTY  bool
	logger       *log.Logger
	fileLogger   *log.Logger
	notifyClient *http.Client
	schoolClient func([]cookie) *session
}

func newApp(dir, exe string) *app {
	return &app{
		dir:          dir,
		exe:          exe,
		stdin:        os.Stdin,
		stdout:       os.Stdout,
		stderr:       os.Stderr,
		stdinIsTTY:   term.IsTerminal(int(os.Stdin.Fd())),
		stderrIsTTY:  term.IsTerminal(int(os.Stderr.Fd())),
		notifyClient: defaultNotifyClient(),
	}
}

func (a *app) path(name string) string {
	return filepath.Join(a.dir, name)
}

func (a *app) close() {
	if a != nil && a.notifyClient != nil {
		a.notifyClient.CloseIdleConnections()
	}
}

func isPathError(err error) bool {
	var pathErr *os.PathError
	return errors.As(err, &pathErr) && !errors.Is(err, os.ErrNotExist)
}

func isWouldBlock(err error) bool {
	return errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN)
}

func (a *app) logf(format string, args ...any) {
	if a != nil && a.logger != nil {
		a.logger.Printf(format, args...)
	}
}

func (a *app) logError(err error) {
	if a == nil || err == nil {
		return
	}
	// Avoid duplicating the error on stderr when main() will also print it to an interactive terminal.
	if a.stderrIsTTY && a.fileLogger != nil {
		a.fileLogger.Print(err)
		return
	}
	if a.logger != nil {
		a.logger.Print(err)
	}
}

func runtimeDir(exe string) (string, error) {
	dir := os.Getenv("FIND_SCORE_HOME")
	if dir == "" {
		dir = filepath.Dir(exe)
		if st, err := os.Stat(filepath.Join(dir, configFile)); err != nil || st.IsDir() {
			return os.Getwd()
		}
	} else if dir == "~" || strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, dir[1:])
	}
	return filepath.Abs(dir)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !utf8.Valid(data) {
		return fmt.Errorf("%s 不是有效的 UTF-8 JSON", path)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s JSON 解析失败: %w", path, err)
	}
	return nil
}

func saveJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicWrite(path, data)
}

// Stage in the destination directory so the final rename is atomic. The
// caller owns the returned temporary file until it is installed or removed.
func stageFile(path string, data []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return "", err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func atomicWrite(path string, data []byte) error {
	tmp, err := stageFile(path, data)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	return os.Rename(tmp, path)
}

func (a *app) lock(ctx context.Context, wait time.Duration) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(a.path(lockFile), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	until := time.Now().Add(wait)
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if errors.Is(err, unix.EINTR) {
			if ctx.Err() != nil {
				f.Close()
				return nil, ctx.Err()
			}
			continue
		}
		if !isWouldBlock(err) || !time.Now().Before(until) {
			f.Close()
			return nil, err
		}
		step := min(300*time.Millisecond, time.Until(until))
		if err := sleepCtx(ctx, step); err != nil {
			f.Close()
			return nil, err
		}
	}
	if err = f.Truncate(0); err == nil {
		_, err = fmt.Fprintln(f, os.Getpid())
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (a *app) openLog() (func() error, error) {
	path := a.path(logFile)
	if info, err := os.Stat(path); err == nil && info.Size() >= 2<<20 {
		if err = os.Rename(path+".1", path+".2"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err = os.Rename(path, path+".1"); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	fileLogger := log.New(f, "", log.LstdFlags)
	a.fileLogger = fileLogger
	if a.stderrIsTTY {
		a.logger = log.New(io.MultiWriter(f, a.stderr), "", log.LstdFlags)
	} else {
		a.logger = fileLogger
	}
	return func() error {
		a.logger = nil
		a.fileLogger = nil
		return f.Close()
	}, nil
}
