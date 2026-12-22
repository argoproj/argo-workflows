package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/osspecific"
)

// StoredToken is an Argo Server token saved by `argo auth login`.
type StoredToken struct {
	Token string `json:"token"`
	// Expiry is zero when the CLI couldn't learn it, e.g. for a pasted token.
	Expiry time.Time `json:"expiry,omitzero"`
}

// Expired reports whether the token is known to have expired at now.
func (t StoredToken) Expired(now time.Time) bool {
	return !t.Expiry.IsZero() && !now.Before(t.Expiry)
}

// tokenStorePath is a variable so that tests can point it at a temporary file.
var tokenStorePath = func() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "argo", "tokens.json"), nil
}

// ServerKey identifies the Argo Server selected by --argo-server,
// --argo-base-href and --secure, for keying saved tokens.
func ServerKey() string {
	return strings.TrimSuffix(ArgoServerOpts.GetURL(), "/")
}

func readTokenStoreAt(path string) (map[string]StoredToken, error) {
	tokens := map[string]StoredToken{}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return tokens, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &tokens); err != nil {
		return nil, fmt.Errorf("failed to read saved tokens from %s: %w", path, err)
	}
	return tokens, nil
}

func writeTokenStore(path string, tokens map[string]StoredToken) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(tokens, "", "  ")
	if err != nil {
		return err
	}
	return osspecific.WriteFileAtomic(dir, filepath.Base(path), bytes.NewReader(data), 0o600)
}

// LoadToken returns the saved token for server, or nil if there isn't one.
func LoadToken(server string) (*StoredToken, error) {
	path, err := tokenStorePath()
	if err != nil {
		return nil, err
	}
	tokens, err := readTokenStoreAt(path)
	if err != nil {
		return nil, err
	}
	t, ok := tokens[server]
	if !ok {
		return nil, nil
	}
	return &t, nil
}

const (
	tokenStoreLockTimeout       = 5 * time.Second
	tokenStoreLockRetryInterval = 10 * time.Millisecond
)

func withTokenStoreLock(ctx context.Context, path string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lockPath := path + ".lock"
	deadline := time.Now().Add(tokenStoreLockTimeout)
	for {
		lockFile, err := osspecific.Acquire(lockPath)
		if err == nil {
			err = fn()
			_ = lockFile.Close()
			return err
		}
		if errors.Is(err, fs.ErrPermission) || !time.Now().Before(deadline) {
			return err
		}
		timer := time.NewTimer(tokenStoreLockRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// SaveToken saves the token for server, replacing any previous one. If an
// existing store file is corrupt or unreadable, it warns and overwrites it so
// `argo auth login` can repair the file.
func SaveToken(ctx context.Context, server string, t StoredToken) error {
	path, err := tokenStorePath()
	if err != nil {
		return err
	}
	return withTokenStoreLock(ctx, path, func() error {
		tokens, err := readTokenStoreAt(path)
		if err != nil {
			logging.RequireLoggerFromContext(ctx).WithError(err).Warn(ctx, "Replacing unreadable saved token store")
			tokens = map[string]StoredToken{}
		}
		tokens[server] = t
		return writeTokenStore(path, tokens)
	})
}

// DeleteToken removes the saved token for server and reports whether there was
// one. If an existing store file is corrupt or unreadable, it removes the file
// so `argo auth logout` can repair it.
func DeleteToken(ctx context.Context, server string) (bool, error) {
	path, err := tokenStorePath()
	if err != nil {
		return false, err
	}
	var deleted bool
	err = withTokenStoreLock(ctx, path, func() error {
		tokens, readErr := readTokenStoreAt(path)
		if readErr != nil {
			if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
				return readErr
			}
			logging.RequireLoggerFromContext(ctx).WithError(readErr).Warn(ctx, "Removed unreadable saved token store")
			return nil
		}
		if _, ok := tokens[server]; !ok {
			return nil
		}
		delete(tokens, server)
		deleted = true
		return writeTokenStore(path, tokens)
	})
	return deleted, err
}
