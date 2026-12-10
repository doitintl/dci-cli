package main

// Chapter: API key resolution. A non-interactive identity reaches the CLI
// through one of two environment variables: DCI_API_KEY holds the key itself,
// and DCI_API_KEY_FILE names a file holding it, so a secret mounted by CI, a
// container runtime or a credential rotator can change without restarting
// whatever launches dci. Every place that used to read DCI_API_KEY asks
// currentAPIKey() instead, so the two variables mean the same thing to auth,
// status, login/logout, completion, open, preflight and the error hints.
//
// Precedence and failure rules:
//   - A non-empty DCI_API_KEY wins, exactly as before, and the file is never
//     opened.
//   - Otherwise a configured DCI_API_KEY_FILE is read on every invocation (a
//     rotated file takes effect on the next command), capped at
//     apiKeyFileMaxBytes raw bytes and trimmed.
//   - A key file that cannot be read, is empty after trimming, or is larger
//     than the cap fails the invocation before any work (run()), with an
//     error naming DCI_API_KEY_FILE. It never falls back to the OAuth session
//     or any other identity: a broken rotation must not turn a
//     service-account job into a call as whoever last ran dci login.
//   - Neither the key nor the file's contents ever appear in output.

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

const (
	apiKeyFileEnvName = "DCI_API_KEY_FILE"

	// apiKeyFileMaxBytes caps the raw file size. DoiT API tokens are far
	// smaller; the cap only stops a misconfigured path (a log, a binary) from
	// being read whole and sent as a bearer token.
	apiKeyFileMaxBytes = 16 * 1024
)

// apiKeyResolution is the outcome of resolving the API key for one
// invocation. source names the variable that configured a key ("" when
// neither is set); err is non-nil only for an unusable DCI_API_KEY_FILE, in
// which case key is empty but source is still set, so callers that branch on
// "is an API key configured" never mistake a broken file for an OAuth setup.
type apiKeyResolution struct {
	key    string
	source string
	err    error
}

// configured reports whether either variable selects API key auth, usable
// or not.
func (resolution apiKeyResolution) configured() bool {
	return resolution.source != ""
}

// invocationAPIKey memoizes run()'s resolution so every consumer in one
// invocation sees the same key: re-reading the file at each call site would
// let a rotation (or a deletion) mid-invocation hand two call sites two
// different answers, or leave one of them with no key at all. Nil outside
// run(), where consumers resolve afresh.
var invocationAPIKey *apiKeyResolution

// currentAPIKey returns this invocation's API key resolution.
func currentAPIKey() apiKeyResolution {
	if invocationAPIKey != nil {
		return *invocationAPIKey
	}
	return resolveAPIKey()
}

// resolveAPIKey reads the environment (and, when it applies, the key file)
// now. Only run() and currentAPIKey's fallback call it.
func resolveAPIKey() apiKeyResolution {
	if key := os.Getenv(apiKeyEnvName); key != "" {
		return apiKeyResolution{key: key, source: apiKeyEnvName}
	}
	path, configured := os.LookupEnv(apiKeyFileEnvName)
	if !configured {
		return apiKeyResolution{}
	}
	key, err := readAPIKeyFile(path)
	if err != nil {
		return apiKeyResolution{source: apiKeyFileEnvName, err: err}
	}
	return apiKeyResolution{key: key, source: apiKeyFileEnvName}
}

// readAPIKeyFile reads at most apiKeyFileMaxBytes+1 bytes, so an oversized
// file is detected without reading it whole.
func readAPIKeyFile(path string) (string, error) {
	// Accept symlinks to regular files (e.g. projected container secrets)
	// but reject directories and special files before opening them.
	info, err := os.Stat(path)
	if err != nil {
		return "", apiKeyFileError(path, "cannot be read: "+describeFileError(err))
	}
	if !info.Mode().IsRegular() {
		return "", apiKeyFileError(path, "cannot be read: not a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", apiKeyFileError(path, "cannot be read: "+describeFileError(err))
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, apiKeyFileMaxBytes+1))
	if err != nil {
		return "", apiKeyFileError(path, "cannot be read: "+describeFileError(err))
	}
	if len(data) > apiKeyFileMaxBytes {
		return "", apiKeyFileError(path, fmt.Sprintf("is larger than %d KiB", apiKeyFileMaxBytes/1024))
	}
	key := strings.TrimSpace(string(data))
	if key == "" {
		return "", apiKeyFileError(path, "is empty")
	}
	return key, nil
}

// describeFileError reduces an os error to its cause: *PathError already
// repeats the path, which the message names once on its own.
func describeFileError(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "no such file"
	case errors.Is(err, fs.ErrPermission):
		return "permission denied"
	}
	var pathError *fs.PathError
	if errors.As(err, &pathError) {
		return pathError.Err.Error()
	}
	return err.Error()
}

// apiKeyFileError is the invocation-level failure for an unusable key file:
// exit 10 (authentication) with the contract's structured shape, like the
// other credential preflight errors (invocation_preflight.go). Human mode
// prints only the message, so the message carries the remedy too.
func apiKeyFileError(path, reason string) error {
	return invocationPreflightError{
		detail: structuredError{
			Code:      "AUTHENTICATION_REQUIRED",
			Message:   fmt.Sprintf("%s is set but the file %q %s; fix the file or unset %s", apiKeyFileEnvName, path, reason, apiKeyFileEnvName),
			Hint:      fmt.Sprintf("Fix the file %s points to, or unset %s", apiKeyFileEnvName, apiKeyFileEnvName),
			Retryable: false,
		},
		exitCode: exitAuthentication,
	}
}
