package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// The lxserver address is separate from encrypted Mi Home credentials. The
// optional lxserver admin password (only needed for the sharing user list and
// admin functions) lives in a sibling 0600 file once proven via admin login
// or the sharing prompt; it is never sent to the browser.
//
// SSOT precedence: saved setup files (this store) > LX_ADDRESS /
// LX_ADMIN_PASSWORD env or -lx/-lx-password flags (bootstrap seed) >
// built-in default address guess (unconfigured, triggers first-run setup).
type lxAddressStore struct{ path string }

func (s *lxAddressStore) passwordPath() string {
	return filepath.Join(filepath.Dir(s.path), ".tinggelizi-lx-admin-password")
}

func (s *lxAddressStore) LoadPassword() (string, error) {
	if s == nil {
		return "", os.ErrNotExist
	}
	data, err := os.ReadFile(s.passwordPath())
	if errors.Is(err, os.ErrNotExist) {
		// Migrate the pre-rename file: read old, write new.
		if old, oldErr := os.ReadFile(filepath.Join(filepath.Dir(s.path), ".sound-isle-lx-admin-password")); oldErr == nil {
			data, err = old, nil
			_ = writeFileAtomic(s.passwordPath(), string(old), 0o600)
		}
	}
	if err != nil {
		return "", err
	}
	plain, err := decryptBytes(filepath.Join(filepath.Dir(s.path), ".tinggelizi-key"), data)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(plain)), nil
}

func (s *lxAddressStore) SavePassword(password string) error {
	if s == nil {
		return errors.New("LX config store unavailable")
	}
	enc, err := encryptBytes(filepath.Join(filepath.Dir(s.path), ".tinggelizi-key"), []byte(password))
	if err != nil {
		return err
	}
	return writeFileAtomic(s.passwordPath(), string(enc), 0o600)
}

func writeFileAtomic(path, content string, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), "lx-config-*")
	if err != nil {
		return err
	}
	name := temporary.Name()
	defer os.Remove(name)
	if _, err = temporary.WriteString(content); err == nil {
		err = temporary.Sync()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	_ = os.Chmod(name, perm)
	return os.Rename(name, path)
}

func (s *lxAddressStore) Load() (string, error) {
	if s == nil {
		return "", os.ErrNotExist
	}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		// Migrate the pre-rename file: read old, write new.
		if old, oldErr := os.ReadFile(filepath.Join(filepath.Dir(s.path), ".sound-isle-lx-address")); oldErr == nil {
			data, err = old, nil
			_ = writeFileAtomic(s.path, strings.TrimSpace(string(old)), 0o600)
		}
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func (s *lxAddressStore) Save(address string) error {
	if s == nil {
		return errors.New("LX address store unavailable")
	}
	return writeFileAtomic(s.path, address, 0o600)
}

func (a *app) saveLXAddress(address string) error {
	return a.lxStore.Save(address)
}
