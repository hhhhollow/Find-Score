package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

const (
	configFile = "config.json"
	cacheFile  = "grades_cache.json"
	cookieFile = "cookies.json"
	statusFile = "status.json"
	caFile     = "ca_intermediates.pem"
	logFile    = "grade_monitor.log"
)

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

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !utf8.Valid(data) || json.Unmarshal(data, v) != nil {
		return fmt.Errorf("%s 不是有效的 UTF-8 JSON 或字段类型有误", path)
	}
	return nil
}

func saveJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(path, data)
}

func atomicWrite(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func lock(wait time.Duration) (*os.File, error) {
	f, err := os.OpenFile(".grade_monitor.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	until := time.Now().Add(wait)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || !time.Now().Before(until) {
			f.Close()
			return nil, err
		}
		time.Sleep(300 * time.Millisecond)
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

func openLog() (*os.File, error) {
	if info, err := os.Stat(logFile); err == nil && info.Size() >= 2<<20 {
		if err = os.Rename(logFile+".1", logFile+".2"); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if err = os.Rename(logFile, logFile+".1"); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	var out io.Writer = f
	if term.IsTerminal(2) {
		out = io.MultiWriter(f, os.Stderr)
	}
	log.SetOutput(out)
	return f, nil
}
