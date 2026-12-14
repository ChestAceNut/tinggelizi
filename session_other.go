//go:build !windows

package main

// Linux/Docker: AES-256-GCM encrypted file, key env or 0600 key file.
func newPlatformCredentialStore(path string) credentialStore { return encryptedFileStore{path: path} }
