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
//   - An empty DCI_API_KEY_FILE counts as unset, like an empty DCI_API_KEY.
//   - Otherwise a non-empty DCI_API_KEY_FILE is read on every invocation (a
//     rotated file takes effect on the next command), capped at
//     apiKeyFileMaxBytes raw bytes, stripped of one leading UTF-8 byte-order
//     mark (Windows editors add one) and trimmed.
//   - A key file that cannot be read, is empty after that, or is larger than
//     the cap fails the invocation before any work (run()), with an error
//     naming DCI_API_KEY_FILE. The exception is an invocation that never
//     authenticates (help, version, completion; apiKeyFailureExemption): it
//     runs, but with the failed resolution memoized, so it still sees no
//     credentials. dci flextokens is exempt too, because it exists to share
//     the OAuth session. Nothing else falls back to that session or any other
//     identity: a broken rotation must not turn a service-account job into a
//     call as whoever last ran dci login.
//   - Neither the key nor the file's contents ever appear in output.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/rest-sh/restish/cli"
)

const (
	apiKeyFileEnvName = "DCI_API_KEY_FILE"

	// apiKeyFileMaxBytes caps the raw file size. DoiT API tokens are far
	// smaller; the cap only stops a misconfigured path (a log, a binary) from
	// being read whole and sent as a bearer token.
	apiKeyFileMaxBytes = 16 * 1024
)

// utf8ByteOrderMark is what Notepad and some other Windows editors write at
// the start of a UTF-8 file.
var utf8ByteOrderMark = []byte{0xEF, 0xBB, 0xBF}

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
	// Empty means unset, as for DCI_API_KEY: `DCI_API_KEY_FILE=` is how
	// env files and CI templates leave a variable blank.
	path := os.Getenv(apiKeyFileEnvName)
	if path == "" {
		return apiKeyResolution{}
	}
	key, err := readAPIKeyFile(path)
	if err != nil {
		return apiKeyResolution{source: apiKeyFileEnvName, err: err}
	}
	return apiKeyResolution{key: key, source: apiKeyFileEnvName}
}

// apiKeyExemption says whether, and why, an invocation may run even though
// DCI_API_KEY_FILE is unusable.
type apiKeyExemption int

const (
	apiKeyNotExempt apiKeyExemption = iota
	// apiKeyExemptCommand: help, version, completion or cobra's hidden
	// __complete/__completeNoDesc as the first word, or a lone --version.
	apiKeyExemptCommand
	// apiKeyExemptHelpFlag: --help, -h or --help-full on any command. run()
	// re-checks it once the command tree exists (helpFlagReachesCommand).
	apiKeyExemptHelpFlag
)

// apiKeyFailureExemption classifies os.Args as run() first sees it: before
// cli.Init (no flag sets exist yet), rewriteHelpFullFlag and normalizeArgs.
// None of the exempt invocations sends an API key: dci flextokens prints the
// browser session's token whatever these variables say. They still run with the
// failed resolution memoized, so every credential consumer sees "API key
// configured, no key" and nothing else falls back to the OAuth session.
//
// Without flag sets the scan errs toward failing: a help token counts only
// when every word before it is a plain word (a command or an operand). After
// any other flag it does not, because pflag hands a value-taking long flag the
// next argument even when that argument starts with "-" (`--filter --help`
// filters by the string "--help"), and after `--` it is an operand. Those
// invocations fail with the key-file error like every other command. Only
// the boolean --agent/--no-agent flags are skipped, since run() already
// resolves them from os.Args the same way.
func apiKeyFailureExemption(args []string) apiKeyExemption {
	words := make([]string, 0, len(args))
	terminated := false
	for index, arg := range args {
		if index == 0 {
			continue
		}
		if arg == "--" {
			terminated = true
		}
		if !terminated && isAgentModeFlagArg(arg) {
			continue
		}
		words = append(words, arg)
	}
	if len(words) == 0 {
		// Bare dci opens the AI session at a terminal.
		return apiKeyNotExempt
	}
	switch words[0] {
	case "help", "version", "completion", "__complete", "__completeNoDesc",
		"flextokens", "flex", gatewayListenerCommand:
		return apiKeyExemptCommand
	case "--version":
		if len(words) == 1 {
			return apiKeyExemptCommand
		}
		return apiKeyNotExempt
	}
	for i, word := range words {
		switch word {
		case "--help", "-h", "--help-full":
			// A later explicit value or a group of short flags can
			// cancel help. Inspect even after --, which might have been
			// consumed as a value by a preceding flag.
			for _, later := range words[i+1:] {
				shortFlag := strings.HasPrefix(later, "-") && !strings.HasPrefix(later, "--")
				if shortFlag || strings.HasPrefix(later, "--help=") {
					return apiKeyNotExempt
				}
			}
			return apiKeyExemptHelpFlag
		}
		if strings.HasPrefix(word, "-") {
			return apiKeyNotExempt
		}
	}
	return apiKeyNotExempt
}

func isAgentModeFlagArg(arg string) bool {
	name, _, _ := strings.Cut(arg, "=")
	return name == "--agent" || name == "--no-agent"
}

// helpFlagReachesCommand is the second check for apiKeyExemptHelpFlag, run
// once the command tree exists (args after normalizeArgs). A command that
// disables flag parsing gets --help as an ordinary argument and runs instead
// of printing help, so it is not exempt. The API subcommand is left alone:
// Find stops there because its operations are hydrated inside cli.Run, and
// those parse their flags normally.
func helpFlagReachesCommand(args []string) bool {
	if cli.Root == nil || len(args) < 2 {
		return true
	}
	command, _, err := cli.Root.Find(args[1:])
	if err != nil || command == nil || command == findDCICommand() {
		return true
	}
	return !command.DisableFlagParsing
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
	// The cap above counts raw bytes, mark included. Strip at most one mark,
	// and before trimming: TrimSpace does not treat U+FEFF as space.
	data = bytes.TrimPrefix(data, utf8ByteOrderMark)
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
