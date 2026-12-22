// Package gitclone performs secure shallow Git clones for GIT builds inside
// the worker execution environment. Credentials travel only through an
// ephemeral GIT_ASKPASS helper and environment variables; they never appear in
// repository URLs, command arguments, or error output.
package gitclone

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	// DefaultCloneTimeout bounds a single clone/fetch when the caller passes no timeout.
	DefaultCloneTimeout = 10 * time.Minute
	// maxRepoURLBytes and maxBranchBytes mirror the gitsource domain limits.
	maxRepoURLBytes = 1024
	maxBranchBytes  = 255
	// DefaultUsername is used for token auth when Options.Username is empty.
	DefaultUsername = "x-access-token"
	// DefaultMaxCloneBytes bounds the checked-out working tree size so an
	// adversarial repository cannot fill the worker's workspace disk.
	DefaultMaxCloneBytes = int64(2) << 30
	// maxCapturedStderrBytes caps git stderr kept in memory for error
	// messages; progress output from a hostile remote is otherwise unbounded.
	maxCapturedStderrBytes = 64 << 10
)

// commitRE accepts an optional short/full lowercase hex commit SHA.
var commitRE = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// Options configures a single clone. Token and Username are the Git
// credentials; when Token is empty the clone runs unauthenticated.
type Options struct {
	RepoURL   string
	Branch    string
	CommitSHA string
	Username  string
	Token     string
	// DestDir receives the working tree; it must not exist or must be empty.
	DestDir string
	// AuthDir optionally holds the ephemeral askpass script; when empty a
	// private temporary directory is created and removed automatically.
	AuthDir string
	// Timeout bounds the whole clone; zero means DefaultCloneTimeout.
	Timeout time.Duration
	// MaxBytes bounds the total size of the checked-out working tree;
	// zero means DefaultMaxCloneBytes (2 GiB).
	MaxBytes int64
}

// Clone shallow-clones opts.RepoURL at opts.Branch into opts.DestDir, checks
// out opts.CommitSHA when set, removes the .git directory, and returns the
// resolved HEAD commit SHA.
func Clone(ctx context.Context, opts Options) (string, error) {
	if err := validate(opts); err != nil {
		return "", err
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultCloneTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	secrets := make([]string, 0, 2)
	// Minimal scrubbed environment: the worker process env carries source
	// grants, node credentials and other secrets that must never leak into
	// git subprocesses (or the askpass /bin/sh), so nothing beyond PATH,
	// HOME, TMPDIR, explicit Git prompt suppression and proxy settings is
	// inherited.
	env := gitEnvironment()
	cleanup := func() {}
	if opts.Token != "" {
		script, err := writeAskPass(opts, env)
		if err != nil {
			return "", err
		}
		env = script.env
		secrets = append(secrets, opts.Token, opts.Username)
		cleanup = script.cleanup
	}
	defer cleanup()

	// -c flags harden the clone: no file:// transport, no symlink checkout,
	// no credential helper interference; "--" separates revs/paths from options.
	base := []string{
		"-c", "protocol.file.allow=never",
		"-c", "core.symlinks=false",
		"-c", "credential.helper=",
	}
	if err := runGit(ctx, "", env, secrets, append(base, "clone", "--depth", "1", "--single-branch", "--branch", opts.Branch, "--", opts.RepoURL, opts.DestDir)...); err != nil {
		return "", err
	}
	head, err := revParseHEAD(ctx, opts.DestDir, env, secrets)
	if err != nil {
		return "", err
	}
	resolved := head
	if opts.CommitSHA != "" && resolved != opts.CommitSHA {
		// The branch head moved past the requested commit; fetch exactly that
		// commit and detach onto it.
		if err := runGit(ctx, opts.DestDir, env, secrets, "fetch", "--depth", "1", "origin", opts.CommitSHA); err != nil {
			return "", err
		}
		if err := runGit(ctx, opts.DestDir, env, secrets, "checkout", "--detach", "FETCH_HEAD"); err != nil {
			return "", err
		}
		resolved, err = revParseHEAD(ctx, opts.DestDir, env, secrets)
		if err != nil {
			return "", err
		}
	}
	// Remove the .git directory so the build context stays clean and small.
	if err := os.RemoveAll(filepath.Join(opts.DestDir, ".git")); err != nil {
		return "", fmt.Errorf("removing .git: %w", err)
	}
	// Refuse to keep a working tree beyond the size budget: adversarial
	// repositories must not be able to fill the worker's workspace disk.
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxCloneBytes
	}
	total, err := directoryBytes(opts.DestDir)
	if err != nil {
		return "", fmt.Errorf("measuring cloned tree: %w", err)
	}
	if total > maxBytes {
		return "", fmt.Errorf("cloned tree is %d bytes, exceeding the %d byte budget", total, maxBytes)
	}
	return resolved, nil
}

// gitEnvironment builds a minimal environment for git subprocesses. Only
// PATH, HOME, TMPDIR, explicit Git prompt suppression and proxy settings
// pass through; everything else in the worker environment (credentials,
// source grants, platform secrets) is scrubbed.
func gitEnvironment() []string {
	env := make([]string, 0, 12)
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	env = append(env, "PATH="+path)
	for _, key := range []string{"HOME", "TMPDIR"} {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	// Never prompt interactively and never delegate to configured credential
	// helpers: an https clone must either succeed with the askpass material or fail.
	env = append(env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_PAGER=cat")
	// Both cases are honored by different tools in the git/curl stack.
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

// isolateProcessGroup runs git in its own process group and wires context
// cancellation to a group-wide SIGKILL, so a cancelled or timed-out clone
// never orphans git-remote-https/git-fetch-pack children. WaitDelay force-
// closes inherited pipes 5s after cancellation even if a child ignores the
// signal, so cmd.Wait cannot block forever on pipe drains.
func isolateProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		// Negative pid targets the whole process group.
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second
}

// limitedBuffer caps captured stderr so a chatty git subprocess cannot grow
// memory without bound; surplus bytes are discarded and flagged.
type limitedBuffer struct {
	buf       []byte
	max       int
	truncated bool
}

func newLimitedStderr() *limitedBuffer {
	return &limitedBuffer{max: maxCapturedStderrBytes}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.max - len(b.buf); room > 0 {
		captured := min(room, len(p))
		b.buf = append(b.buf, p[:captured]...)
		if captured < len(p) {
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	// Always report the full write: stderr capture must never fail git.
	return len(p), nil
}

// directoryBytes sums the sizes of regular files under root.
func directoryBytes(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}

// askPassScript carries the ephemeral askpass file and its cleanup hook.
type askPassScript struct {
	env     []string
	cleanup func()
}

// writeAskPass creates a 0700 askpass script that answers Git's username and
// password prompts from environment variables. The script contains only the
// variable names; the credential values live solely in the git process env.
func writeAskPass(opts Options, baseEnv []string) (askPassScript, error) {
	username := opts.Username
	if username == "" {
		username = DefaultUsername
	}
	dir := opts.AuthDir
	created := false
	if dir == "" {
		temp, err := os.MkdirTemp("", "yumme-git-auth-")
		if err != nil {
			return askPassScript{}, fmt.Errorf("creating auth dir: %w", err)
		}
		dir = temp
		created = true
	} else if err := os.MkdirAll(dir, 0o700); err != nil {
		return askPassScript{}, fmt.Errorf("creating auth dir: %w", err)
	}
	script, err := os.CreateTemp(dir, "askpass-")
	if err != nil {
		if created {
			os.RemoveAll(dir)
		}
		return askPassScript{}, fmt.Errorf("creating askpass script: %w", err)
	}
	// The username prompt carries "Username" in the prompt text; everything
	// else (password) answers with the token.
	content := "#!/bin/sh\ncase \"$1\" in\nUsername*) printf '%s\\n' \"$YUMME_GIT_ASKPASS_USERNAME\" ;;\n*) printf '%s\\n' \"$YUMME_GIT_ASKPASS_TOKEN\" ;;\nesac\n"
	if _, err := script.WriteString(content); err != nil {
		script.Close()
		os.Remove(script.Name())
		if created {
			os.RemoveAll(dir)
		}
		return askPassScript{}, fmt.Errorf("writing askpass script: %w", err)
	}
	if err := script.Close(); err != nil {
		os.Remove(script.Name())
		if created {
			os.RemoveAll(dir)
		}
		return askPassScript{}, fmt.Errorf("writing askpass script: %w", err)
	}
	if err := os.Chmod(script.Name(), 0o700); err != nil {
		os.Remove(script.Name())
		if created {
			os.RemoveAll(dir)
		}
		return askPassScript{}, fmt.Errorf("chmod askpass script: %w", err)
	}
	env := append(baseEnv,
		"GIT_ASKPASS="+script.Name(),
		"YUMME_GIT_ASKPASS_USERNAME="+username,
		"YUMME_GIT_ASKPASS_TOKEN="+opts.Token,
	)
	removed := false
	return askPassScript{env: env, cleanup: func() {
		if removed {
			return
		}
		removed = true
		os.Remove(script.Name())
		if created {
			os.RemoveAll(dir)
		}
	}}, nil
}

// validate enforces strict input rules before any git invocation.
func validate(opts Options) error {
	if opts.RepoURL == "" || len(opts.RepoURL) > maxRepoURLBytes || !utf8.ValidString(opts.RepoURL) || strings.ContainsAny(opts.RepoURL, " \t\r\n\x00") || strings.HasPrefix(opts.RepoURL, "-") {
		return fmt.Errorf("invalid repo url: %w", errInvalidInput)
	}
	parsed, err := url.Parse(opts.RepoURL)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return fmt.Errorf("repo url must be http(s) with a host: %w", errInvalidInput)
	}
	if parsed.User != nil || strings.Contains(parsed.Host, "@") {
		return fmt.Errorf("repo url must not embed credentials: %w", errInvalidInput)
	}
	if opts.Branch == "" || len(opts.Branch) > maxBranchBytes || !utf8.ValidString(opts.Branch) || strings.ContainsAny(opts.Branch, " \t\r\n\x00") || strings.Contains(opts.Branch, "..") || strings.HasPrefix(opts.Branch, "-") || strings.HasPrefix(opts.Branch, "/") {
		return fmt.Errorf("invalid branch: %w", errInvalidInput)
	}
	if opts.CommitSHA != "" && !commitRE.MatchString(opts.CommitSHA) {
		return fmt.Errorf("invalid commit sha: %w", errInvalidInput)
	}
	if opts.DestDir == "" || strings.ContainsAny(opts.DestDir, "\x00\r\n") {
		return fmt.Errorf("invalid destination dir: %w", errInvalidInput)
	}
	return nil
}

// errInvalidInput marks caller input errors; it is never wrapped around git
// failures so callers can distinguish bad input from transport errors.
var errInvalidInput = errors.New("invalid git clone input")

// runGit executes one git command, sanitizing stderr so credential material
// never reaches callers, logs, or wrapped errors.
func runGit(ctx context.Context, dir string, env []string, secrets []string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = env
	isolateProcessGroup(cmd)
	stderr := newLimitedStderr()
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("git %s: %w", args[0], ctxErr)
		}
		message := redact(stderr.String(), secrets)
		if strings.TrimSpace(message) == "" {
			message = redact(err.Error(), secrets)
		}
		return fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(message))
	}
	return nil
}

// revParseHEAD is a thin wrapper returning trimmed stdout for rev-parse calls.
func revParseHEAD(ctx context.Context, dir string, env []string, secrets []string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "HEAD")
	cmd.Dir = dir
	cmd.Env = env
	isolateProcessGroup(cmd)
	var stdout bytes.Buffer
	stderr := newLimitedStderr()
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", fmt.Errorf("git rev-parse: %w", ctxErr)
		}
		message := redact(stderr.String(), secrets)
		if strings.TrimSpace(message) == "" {
			message = redact(err.Error(), secrets)
		}
		return "", fmt.Errorf("git rev-parse: %s", strings.TrimSpace(message))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func (b *limitedBuffer) String() string { return string(b.buf) }

// redact replaces every secret occurrence in message with a fixed marker.
func redact(message string, secrets []string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		message = strings.ReplaceAll(message, secret, "[REDACTED]")
	}
	return message
}
