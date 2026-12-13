package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// The active account lives in the runtime directory. Only inactive accounts
// and unverified data from older versions live under .accounts.
const unassigned = "unassigned"

var accountFiles = []string{cookieFile, cacheFile, statusFile, progressFile}

func accountID(username string) string {
	u := strings.TrimSpace(username)
	if u == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("find-score:account:" + u))
	return hex.EncodeToString(sum[:16])
}

func validAccountID(id string) bool {
	_, err := hex.DecodeString(id)
	return len(id) == 32 && err == nil && strings.ToLower(id) == id
}

func checkAccountDir(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("账号目录无效: %s", path)
	}
	return nil
}

func (a *app) currentAccountOwner() (string, error) {
	dir := a.path(accountsDir)
	if err := checkAccountDir(dir); err != nil {
		return "", err
	}
	var owner string
	data, err := os.ReadFile(filepath.Join(dir, ".current"))
	if err == nil {
		owner = strings.TrimSpace(string(data))
		if owner != unassigned && !validAccountID(owner) {
			return "", errors.New("账号归属标记损坏，请检查 .accounts/.current")
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return statusOwner(a.dir, owner)
}

// A valid status can identify the owner on installations without a marker.
// Check archived status too, before it can replace the active account.
func statusOwner(dir, owner string) (string, error) {
	var st struct {
		Account string `json:"account"`
	}
	err := readJSON(filepath.Join(dir, statusFile), &st)
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && !os.IsNotExist(err) {
		return "", err
	}
	if err == nil && st.Account != "" {
		if !validAccountID(st.Account) || owner != "" && owner != st.Account {
			return "", errors.New("健康记录和账号归属不一致，请检查 status.json 和 .accounts")
		}
		owner = st.Account
	}
	return owner, nil
}

func (a *app) setAccountOwner(id string) error {
	if id != unassigned && !validAccountID(id) {
		return errors.New("账号标记无效")
	}
	dir := a.path(accountsDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, ".current"), []byte(id+"\n"))
}

// A missing source can mean that a previous process already moved it.
// Never delete the destination in that case, or overwrite a second copy.
func planAccountMove(from, to string) ([]string, error) {
	var pending []string
	for _, name := range accountFiles {
		src := filepath.Join(from, name)
		info, err := os.Lstat(src)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("账号数据文件无效: %s", src)
		}
		if to != "" {
			dst := filepath.Join(to, name)
			if _, err := os.Lstat(dst); err == nil {
				return nil, fmt.Errorf("账号数据存在两份，已保留原文件: %s 和 %s", src, dst)
			} else if !os.IsNotExist(err) {
				return nil, err
			}
		}
		pending = append(pending, name)
	}
	return pending, nil
}

func moveAccountFiles(from, to string) error {
	pending, err := planAccountMove(from, to)
	if err != nil {
		return err
	}
	for _, name := range pending {
		if err := os.Rename(filepath.Join(from, name), filepath.Join(to, name)); err != nil {
			return err
		}
	}
	return nil
}

// Only the old session can establish who owns an unmarked history. A successful
// password login for the new config would prove nothing about the old snapshot.
func (a *app) verifyLegacyAccount(ctx context.Context, username string) (bool, error) {
	raw, err := os.ReadFile(a.path(cookieFile))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	cs, err := parseCookies(string(raw), false)
	if err != nil || len(cs) == 0 {
		return false, nil
	}
	s := a.newSession(cs)
	defer s.CloseIdleConnections()
	p, err := s.query(ctx, listURL, url.Values{"pageSize": {"1"}, "pageNumber": {"1"}})
	if errors.Is(err, expired) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	gs, err := parsePageRowsForUser(p, username)
	if errors.Is(err, accountMismatch) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(gs) == 0 || strings.TrimSpace(text(p.Datas.Cxwdcj.Rows[0]["XH"])) != username {
		return false, nil
	}
	s.persistRefreshedCookies()
	return true, nil
}

func (a *app) hasAccountHistory() (bool, error) {
	for _, name := range []string{cacheFile, statusFile, progressFile} {
		if _, err := os.Lstat(a.path(name)); err == nil {
			return true, nil
		} else if !os.IsNotExist(err) {
			return false, err
		}
	}
	return false, nil
}

// Called under the runtime lock. Update the marker only when the root is
// empty, between archiving and restoring. Either half can then be resumed.
func (a *app) switchAccount(ctx context.Context, username string, verifyLegacy bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	want := accountID(username)
	if want == "" {
		return nil
	}
	owner, err := a.currentAccountOwner()
	if err != nil {
		return err
	}
	dir := a.path(accountsDir)
	target := filepath.Join(dir, want)
	if err := checkAccountDir(target); err != nil {
		return err
	}
	if _, err := statusOwner(target, want); err != nil {
		return err
	}
	if _, err := planAccountMove(target, ""); err != nil {
		return err
	}
	if owner == "" {
		history, err := a.hasAccountHistory()
		if err != nil {
			return err
		}
		if history {
			verified := false
			if verifyLegacy {
				verified, err = a.verifyLegacyAccount(ctx, username)
				if err != nil {
					return err
				}
			}
			if !verified {
				owner = unassigned
			}
		}
	}
	if owner != "" && owner != want {
		archive := filepath.Join(dir, owner)
		if err := checkAccountDir(archive); err != nil {
			return err
		}
		pending, err := planAccountMove(a.dir, archive)
		if err != nil {
			return err
		}
		if len(pending) > 0 {
			if err := os.MkdirAll(archive, 0700); err != nil {
				return err
			}
			// Persist even a status-derived identity before moving status.json.
			if err := a.setAccountOwner(owner); err != nil {
				return err
			}
			for _, name := range pending {
				if err := os.Rename(filepath.Join(a.dir, name), filepath.Join(archive, name)); err != nil {
					return err
				}
			}
			if owner == unassigned {
				const msg = "无法确认旧数据归属，将保留至 .accounts/unassigned 并重新建立基线"
				if a.logger != nil {
					a.logf(msg)
				} else if a.stderr != nil {
					fmt.Fprintln(a.stderr, "⚠️", msg)
				}
			} else {
				a.logf("已隔离原账号数据")
			}
		}
	}
	_, markerErr := os.Stat(filepath.Join(dir, ".current"))
	if markerErr != nil && !os.IsNotExist(markerErr) {
		return markerErr
	}
	if owner != want || os.IsNotExist(markerErr) {
		if err := a.setAccountOwner(want); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(target); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	return moveAccountFiles(target, a.dir)
}
