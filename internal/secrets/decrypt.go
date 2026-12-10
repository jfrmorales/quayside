// Package secrets decrypts sops files and installs them atomically in the
// compose directory.
package secrets

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/getsops/sops/v3/decrypt"
)

// Decryptor turns an encrypted file into its plaintext.
type Decryptor interface {
	Decrypt(ctx context.Context, path string) ([]byte, error)
}

// Format is the sops store format used for a file.
type Format string

const (
	FormatDotenv Format = "dotenv"
	FormatJSON   Format = "json"
	FormatYAML   Format = "yaml"
	FormatBinary Format = "binary"
)

// FormatForPath detects the format from the extension. A trailing ".sops" is
// ignored first, so "app.env.sops" is dotenv.
func FormatForPath(path string) Format {
	base := strings.ToLower(filepath.Base(path))
	base = strings.TrimSuffix(base, ".sops")
	switch filepath.Ext(base) {
	case ".env":
		return FormatDotenv
	case ".json":
		return FormatJSON
	case ".yaml", ".yml":
		return FormatYAML
	}
	return FormatBinary
}

// SopsDecryptor decrypts with the sops library and an age identity file.
type SopsDecryptor struct{}

// NewSopsDecryptor returns a decryptor that uses ageKeyFile as the age
// identity. The sops library only reads its age identity from the process
// environment, so this sets SOPS_AGE_KEY_FILE for the whole process, once, at
// construction. It must be called before decrypting, and a process should use
// a single age key file. An empty ageKeyFile leaves the environment untouched
// (sops then falls back to its own defaults).
func NewSopsDecryptor(ageKeyFile string) (*SopsDecryptor, error) {
	if ageKeyFile != "" {
		if _, err := os.Stat(ageKeyFile); err != nil {
			return nil, fmt.Errorf("age key file: %w", err)
		}
		if err := os.Setenv("SOPS_AGE_KEY_FILE", ageKeyFile); err != nil {
			return nil, err
		}
	}
	return &SopsDecryptor{}, nil
}

// Decrypt decrypts the file at path. The library is not context-aware, so ctx
// is only checked before starting.
func (*SopsDecryptor) Decrypt(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := decrypt.File(path, string(FormatForPath(path)))
	if err != nil {
		// sops errors describe keys and files, never plaintext.
		return nil, fmt.Errorf("decrypt %s: %w", path, err)
	}
	return out, nil
}

// FakeDecryptor is an in-memory Decryptor for tests: path -> plaintext.
type FakeDecryptor map[string][]byte

// Decrypt returns the registered plaintext or an error for unknown paths.
func (f FakeDecryptor) Decrypt(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v, ok := f[path]
	if !ok {
		return nil, fmt.Errorf("decrypt %s: %w", path, os.ErrNotExist)
	}
	return append([]byte(nil), v...), nil
}
