//go:build windows

package main

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

type dataBlob struct {
	size uint32
	data *byte
}

func blobBytes(blob dataBlob) []byte {
	if blob.size == 0 || blob.data == nil {
		return nil
	}
	return unsafe.Slice(blob.data, blob.size)
}

func protectCredential(data []byte, unprotect bool) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var input, output dataBlob
	input.size = uint32(len(data))
	input.data = &data[0]
	proc := syscall.NewLazyDLL("crypt32.dll").NewProc("CryptProtectData")
	if unprotect {
		proc = syscall.NewLazyDLL("crypt32.dll").NewProc("CryptUnprotectData")
	}
	// CRYPTPROTECT_UI_FORBIDDEN prevents a background service from opening a prompt.
	result, _, callErr := proc.Call(uintptr(unsafe.Pointer(&input)), 0, 0, 0, 0, 1, uintptr(unsafe.Pointer(&output)))
	if result == 0 {
		return nil, callErr
	}
	defer syscall.LocalFree(syscall.Handle(uintptr(unsafe.Pointer(output.data))))
	return append([]byte(nil), blobBytes(output)...), nil
}

type windowsCredentialStore struct{ path string }

func newPlatformCredentialStore(path string) credentialStore {
	return windowsCredentialStore{path: path}
}
func (s windowsCredentialStore) Load() ([]byte, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, err
	}
	return protectCredential(data, true)
}
func (s windowsCredentialStore) Save(data []byte) error {
	protected, err := protectCredential(data, false)
	if err != nil {
		return err
	}
	return fileCredentialStore{path: s.path}.Save(protected)
}
func (s windowsCredentialStore) Clear() error {
	err := os.Remove(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
