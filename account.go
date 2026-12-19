package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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

func accountDirExists(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("账号目录无效: %s", path)
	}
	return true, nil
}

func (a *app) accountMarker() (string, error) {
	dir := a.path(accountsDir)
	if exists, err := accountDirExists(dir); err != nil || !exists {
		return "", err
	}
	marker := filepath.Join(dir, ".current")
	info, err := os.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("账号归属标记无效，请检查 .accounts/.current")
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		return "", err
	}
	owner := strings.TrimSpace(string(data))
	if owner != unassigned && !validAccountID(owner) {
		return "", errors.New("账号归属标记损坏，请检查 .accounts/.current")
	}
	return owner, nil
}

func (a *app) currentAccountOwner() (string, error) {
	marker, err := a.accountMarker()
	if err != nil {
		return "", err
	}
	return statusOwner(a.dir, marker)
}

// A valid status can identify the owner on installations without a marker.
// Check archived status too, before it can replace the active account.
func statusOwner(dir, owner string) (string, error) {
	var st struct {
		Account string `json:"account"`
	}
	err := readJSON(filepath.Join(dir, statusFile), &st)
	if isPathError(err) {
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
func accountFilesIn(dir string) ([]string, error) {
	var pending []string
	for _, name := range accountFiles {
		src := filepath.Join(dir, name)
		info, err := os.Lstat(src)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("账号数据文件无效: %s", src)
		}
		pending = append(pending, name)
	}
	return pending, nil
}

func checkAccountDestination(from, to string, pending []string) error {
	for _, name := range pending {
		dst := filepath.Join(to, name)
		if _, err := os.Lstat(dst); err == nil {
			return fmt.Errorf("账号数据存在两份，已保留原文件: %s 和 %s", filepath.Join(from, name), dst)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func moveAccountFiles(from, to string, pending []string) error {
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
	username = strings.TrimSpace(username)
	if username == "" {
		return false, nil
	}
	cs, err := a.savedCookies()
	if err != nil || len(cs) == 0 {
		return false, err
	}
	s := a.newSession(cs)
	defer s.CloseIdleConnections()
	user, err := s.probeUser(ctx, username)
	if errors.Is(err, expired) || errors.Is(err, accountMismatch) {
		return false, nil
	}
	if err != nil || user != username {
		return false, err
	}
	s.persistRefreshedCookies()
	return true, nil
}

func (a *app) resolveSwitchOwner(ctx context.Context, username, marker string, verifyLegacy bool) (string, error) {
	owner, err := statusOwner(a.dir, marker)
	if err != nil || owner != "" {
		return owner, err
	}
	for _, name := range []string{cacheFile, statusFile, progressFile} {
		if _, err := os.Lstat(a.path(name)); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return "", err
		}
		if verifyLegacy {
			if verified, err := a.verifyLegacyAccount(ctx, username); verified || err != nil {
				return "", err
			}
		}
		return unassigned, nil
	}
	return "", nil
}

func (a *app) archiveCurrentAccount(dir, owner string) error {
	archive := filepath.Join(dir, owner)
	if _, err := accountDirExists(archive); err != nil {
		return err
	}
	pending, err := accountFilesIn(a.dir)
	if err != nil || len(pending) == 0 {
		return err
	}
	if err := checkAccountDestination(a.dir, archive, pending); err != nil {
		return err
	}
	if err := os.MkdirAll(archive, 0700); err != nil {
		return err
	}
	// Persist even a status-derived identity before moving status.json.
	if err := a.setAccountOwner(owner); err != nil {
		return err
	}
	if err := moveAccountFiles(a.dir, archive, pending); err != nil {
		return err
	}
	if owner == unassigned {
		const msg = "无法确认旧数据归属，将保留至 .accounts/unassigned 并重新建立基线"
		if a.logger != nil {
			a.logf(msg)
		} else {
			fmt.Fprintln(a.stderr, "⚠️", msg)
		}
	} else {
		a.logf("已隔离原账号数据")
	}
	return nil
}

func archivedAccountFiles(dir, owner string) ([]string, error) {
	if exists, err := accountDirExists(dir); err != nil || !exists {
		return nil, err
	}
	files, err := accountFilesIn(dir)
	if err == nil {
		_, err = statusOwner(dir, owner)
	}
	return files, err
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
	marker, err := a.accountMarker()
	if err != nil {
		return err
	}
	dir := a.path(accountsDir)
	target := filepath.Join(dir, want)
	restore, err := archivedAccountFiles(target, want)
	if err != nil {
		return err
	}
	owner, err := a.resolveSwitchOwner(ctx, username, marker, verifyLegacy)
	if err != nil {
		return err
	}
	if owner != "" && owner != want {
		if err := a.archiveCurrentAccount(dir, owner); err != nil {
			return err
		}
	}
	if err := checkAccountDestination(target, a.dir, restore); err != nil {
		return err
	}
	if marker != want {
		if err := a.setAccountOwner(want); err != nil {
			return err
		}
	}
	return moveAccountFiles(target, a.dir, restore)
}
