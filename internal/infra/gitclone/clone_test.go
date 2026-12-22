package gitclone

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
}

type gitEnv []string

func (e gitEnv) with(vars ...string) gitEnv {
	return append(e[:len(e):len(e)], vars...)
}

// runFixtureGit executes a git command in the fixture environment, failing the
// test on error.
func runFixtureGit(t *testing.T, dir string, env gitEnv, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, stderr.String())
	}
	return string(out)
}

// fixtureRepo creates a bare repository with two commits on main and returns
// its parent directory (the http-backend GIT_PROJECT_ROOT) plus the two commit
// SHAs (oldest first).
func fixtureRepo(t *testing.T) (string, []string) {
	t.Helper()
	root := t.TempDir()
	env := gitEnv{"GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com"}
	work := filepath.Join(root, "work")
	bare := filepath.Join(root, "repo.git")
	runFixtureGit(t, root, env, "init", "-b", "main", "-q", work)
	os.WriteFile(filepath.Join(work, "hello.txt"), []byte("one\n"), 0o644)
	runFixtureGit(t, work, env, "add", "hello.txt")
	runFixtureGit(t, work, env, "commit", "-q", "-m", "one")
	first := strings.TrimSpace(runFixtureGit(t, work, env, "rev-parse", "HEAD"))
	os.WriteFile(filepath.Join(work, "hello.txt"), []byte("two\n"), 0o644)
	runFixtureGit(t, work, env, "add", "hello.txt")
	runFixtureGit(t, work, env, "commit", "-q", "-m", "two")
	second := strings.TrimSpace(runFixtureGit(t, work, env, "rev-parse", "HEAD"))
	runFixtureGit(t, root, env, "init", "-b", "main", "--bare", "-q", bare)
	runFixtureGit(t, work, env, "push", "-q", bare, "main")
	return root, []string{first, second}
}

// smartHTTPServer serves the bare repo over the smart HTTP protocol via
// `git http-backend`, optionally requiring HTTP Basic auth with exact
// credentials, so askpass flows are exercised end to end.
func smartHTTPServer(t *testing.T, repoRoot string, requireAuth bool, wantUser, wantToken string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requireAuth {
			user, token, ok := r.BasicAuth()
			if !ok || user != wantUser || token != wantToken {
				w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		env := append(os.Environ(),
			"GIT_PROJECT_ROOT="+repoRoot,
			"GIT_HTTP_EXPORT_ALL=1",
			"PATH_INFO="+r.URL.Path,
			"REQUEST_METHOD="+r.Method,
			"QUERY_STRING="+r.URL.RawQuery,
			"REMOTE_ADDR="+r.RemoteAddr,
			"GIT_PROTOCOL="+r.Header.Get("Git-Protocol"),
		)
		if r.Header.Get("Content-Type") != "" {
			env = append(env, "CONTENT_TYPE="+r.Header.Get("Content-Type"))
		}
		if r.ContentLength >= 0 {
			env = append(env, "CONTENT_LENGTH="+strconv.FormatInt(r.ContentLength, 10))
		}
		cmd := exec.Command("git", "http-backend")
		cmd.Env = env
		cmd.Stdin = r.Body
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Logf("http-backend: %v: %s", err, stderr.String())
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		// Translate the CGI response: split headers from the body once.
		out := stdout.Bytes()
		sep := bytes.Index(out, []byte("\r\n\r\n"))
		sepLen := 4
		if sep == -1 {
			sep = bytes.Index(out, []byte("\n\n"))
			sepLen = 2
		}
		if sep == -1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		statusWritten := false
		for _, line := range bytes.Split(out[:sep], []byte("\n")) {
			key, value, ok := bytes.Cut(line, []byte(":"))
			if !ok {
				continue
			}
			name := strings.TrimSpace(string(key))
			val := strings.TrimSpace(string(value))
			if strings.EqualFold(name, "Status") {
				fields := strings.Fields(val)
				if len(fields) > 0 {
					code, err := strconv.Atoi(fields[0])
					if err != nil {
						code = http.StatusInternalServerError
					}
					w.WriteHeader(code)
					statusWritten = true
				}
				continue
			}
			w.Header().Set(name, val)
		}
		if !statusWritten {
			w.WriteHeader(http.StatusOK)
		}
		w.Write(out[sep+sepLen:])
	}))
	t.Cleanup(server.Close)
	return server
}

func TestCloneValidatesInputs(t *testing.T) {
	dest := t.TempDir()
	cases := []Options{
		{RepoURL: "", Branch: "main", DestDir: dest},
		{RepoURL: "file:///tmp/repo", Branch: "main", DestDir: dest},
		{RepoURL: "ssh://git@github.com/org/repo", Branch: "main", DestDir: dest},
		{RepoURL: "https://user:pass@github.com/org/repo", Branch: "main", DestDir: dest},
		{RepoURL: "https://github.com/org/repo.git", Branch: "", DestDir: dest},
		{RepoURL: "https://github.com/org/repo.git", Branch: "-oProxyCommand=evil", DestDir: dest},
		{RepoURL: "https://github.com/org/repo.git", Branch: "a..b", DestDir: dest},
		{RepoURL: "https://github.com/org/repo.git", Branch: "main x", DestDir: dest},
		{RepoURL: "https://github.com/org/repo.git", Branch: "main", CommitSHA: "ZZZ", DestDir: dest},
		{RepoURL: "https://github.com/org/repo.git", Branch: "main", CommitSHA: "ABCDEF1", DestDir: dest},
		{RepoURL: "https://github.com/org/repo.git", Branch: "main", DestDir: ""},
		{RepoURL: strings.Repeat("a", 1100), Branch: "main", DestDir: dest},
		{RepoURL: "-uhttps://github.com/org/repo", Branch: "main", DestDir: dest},
	}
	for i, opts := range cases {
		if _, err := Clone(context.Background(), opts); err == nil {
			t.Fatalf("case %d accepted: %+v", i, opts)
		}
	}
}

func TestCloneShallowBranchResolvesHeadAndStripsGitDir(t *testing.T) {
	requireGit(t)
	repoRoot, shas := fixtureRepo(t)
	server := smartHTTPServer(t, repoRoot, false, "", "")
	dest := filepath.Join(t.TempDir(), "work")
	resolved, err := Clone(context.Background(), Options{
		RepoURL: server.URL + "/repo.git",
		Branch:  "main",
		DestDir: dest,
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved != shas[1] {
		t.Fatalf("resolved %s, want head %s", resolved, shas[1])
	}
	if _, err := os.Stat(filepath.Join(dest, ".git")); !os.IsNotExist(err) {
		t.Fatal(".git must be removed after clone")
	}
	// The checked-out tree matches the branch head content.
	content, err := os.ReadFile(filepath.Join(dest, "hello.txt"))
	if err != nil || strings.TrimSpace(string(content)) != "two" {
		t.Fatal("working tree content mismatch:", content, err)
	}
}

func TestCloneChecksOutRequestedCommit(t *testing.T) {
	requireGit(t)
	repoRoot, shas := fixtureRepo(t)
	server := smartHTTPServer(t, repoRoot, false, "", "")
	dest := filepath.Join(t.TempDir(), "work")
	resolved, err := Clone(context.Background(), Options{
		RepoURL:   server.URL + "/repo.git",
		Branch:    "main",
		CommitSHA: shas[0],
		DestDir:   dest,
		Timeout:   30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved != shas[0] {
		t.Fatalf("resolved %s, want pinned %s", resolved, shas[0])
	}
}

func TestCloneWithTokenAuthKeepsSecretsOutOfTree(t *testing.T) {
	requireGit(t)
	repoRoot, _ := fixtureRepo(t)
	const username = "bot"
	const token = "sup3r-secret-token-value"
	server := smartHTTPServer(t, repoRoot, true, username, token)
	dest := filepath.Join(t.TempDir(), "work")
	resolved, err := Clone(context.Background(), Options{
		RepoURL:  server.URL + "/repo.git",
		Branch:   "main",
		Username: username,
		Token:    token,
		DestDir:  dest,
		Timeout:  30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved == "" {
		t.Fatal("missing resolved SHA")
	}
	// The credential must not appear anywhere in the checked-out tree.
	err = filepath.Walk(dest, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte(token)) {
			return fmt.Errorf("token leaked into %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCloneAuthFailureDoesNotLeakToken(t *testing.T) {
	requireGit(t)
	repoRoot, _ := fixtureRepo(t)
	const token = "another-secret-token-abc"
	server := smartHTTPServer(t, repoRoot, true, "bot", "expected-but-different")
	dest := filepath.Join(t.TempDir(), "work")
	_, err := Clone(context.Background(), Options{
		RepoURL: server.URL + "/repo.git",
		Branch:  "main",
		Token:   token,
		DestDir: dest,
		Timeout: 30 * time.Second,
	})
	if err == nil {
		t.Fatal("clone with wrong credentials must fail")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("error leaks token: %s", err)
	}
}

func TestCloneMissingCommitFails(t *testing.T) {
	requireGit(t)
	repoRoot, _ := fixtureRepo(t)
	server := smartHTTPServer(t, repoRoot, false, "", "")
	dest := filepath.Join(t.TempDir(), "work")
	_, err := Clone(context.Background(), Options{
		RepoURL:   server.URL + "/repo.git",
		Branch:    "main",
		CommitSHA: strings.Repeat("f", 40),
		DestDir:   dest,
		Timeout:   30 * time.Second,
	})
	if err == nil {
		t.Fatal("fetching a nonexistent commit must fail")
	}
}

func TestCloneMissingBranchFails(t *testing.T) {
	requireGit(t)
	repoRoot, _ := fixtureRepo(t)
	server := smartHTTPServer(t, repoRoot, false, "", "")
	dest := filepath.Join(t.TempDir(), "work")
	_, err := Clone(context.Background(), Options{
		RepoURL: server.URL + "/repo.git",
		Branch:  "no-such-branch",
		DestDir: dest,
		Timeout: 30 * time.Second,
	})
	if err == nil {
		t.Fatal("cloning a missing branch must fail")
	}
}

func TestRedactRemovesEverySecretOccurrence(t *testing.T) {
	message := "url https://u:tok@host failed with tok and tok again"
	if got := redact(message, []string{"tok", ""}); strings.Contains(got, "tok") && got != message {
		t.Fatal(got)
	}
	if got := redact(message, []string{"tok"}); got != "url https://u:[REDACTED]@host failed with [REDACTED] and [REDACTED] again" {
		t.Fatal(got)
	}
	if got := redact(message, nil); got != message {
		t.Fatal(got)
	}
}

// The git subprocess environment must carry only PATH/HOME/TMPDIR, explicit
// Git prompt suppression and proxy settings: worker credentials and platform
// secrets (source grants, node tokens) are scrubbed so git, /bin/sh (askpass)
// and any child process never see them.
func TestGitEnvironmentScrubsWorkerSecrets(t *testing.T) {
	t.Setenv("YUMME_SOURCE_GRANT", "super-secret-grant")
	t.Setenv("YUMME_WORKER_TOKEN", "hunter2-token")
	t.Setenv("HTTP_PROXY", "http://proxy.internal:3128")
	t.Setenv("no_proxy", "localhost")
	t.Setenv("HOME", "/home/builder")
	t.Setenv("TMPDIR", "/tmp/gitwork")
	env := gitEnvironment()
	joined := strings.Join(env, "\n")
	for _, want := range []string{
		"PATH=", "HOME=/home/builder", "TMPDIR=/tmp/gitwork",
		"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1",
		"HTTP_PROXY=http://proxy.internal:3128", "no_proxy=localhost",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("git environment missing %q: %s", want, joined)
		}
	}
	for _, banned := range []string{"YUMME_SOURCE_GRANT", "YUMME_WORKER_TOKEN", "super-secret-grant", "hunter2-token"} {
		if strings.Contains(joined, banned) {
			t.Fatalf("worker secret leaked into git environment: %s", banned)
		}
	}
	if !strings.HasPrefix(joined, "PATH=") {
		t.Fatalf("PATH must come first: %s", joined)
	}
}

// limitedBuffer must cap captured stderr at the 64 KiB budget while still
// reporting the full write length so stderr capture never fails git.
func TestLimitedStderrCapsCapturedBytes(t *testing.T) {
	buf := newLimitedStderr()
	payload := bytes.Repeat([]byte("e"), maxCapturedStderrBytes*2)
	n, err := buf.Write(payload)
	if err != nil || n != len(payload) {
		t.Fatalf("write must absorb the full payload: n=%d err=%v", n, err)
	}
	if !buf.truncated {
		t.Fatal("truncation must be flagged")
	}
	if len(buf.buf) != maxCapturedStderrBytes {
		t.Fatalf("captured stderr not capped: %d", len(buf.buf))
	}
	// Subsequent writes keep the cap and the flag.
	if n, err := buf.Write([]byte("more")); err != nil || n != 4 {
		t.Fatalf("post-cap write: n=%d err=%v", n, err)
	}
	if len(buf.buf) != maxCapturedStderrBytes {
		t.Fatalf("cap exceeded after post-cap write: %d", len(buf.buf))
	}
}

// runGit must bound captured stderr: a chatty failing git subprocess cannot
// inflate the returned error beyond the 64 KiB capture budget.
func TestRunGitCapsCapturedStderr(t *testing.T) {
	dir := t.TempDir()
	// Stub git on PATH: writes 200 KiB to stderr and exits non-zero.
	stub := filepath.Join(dir, "git")
	script := "#!/bin/sh\nyes 'git error line' | head -c 200000 >&2\nexit 3\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(gitEnvironment(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// exec.Command resolves "git" from the process PATH, not cmd.Env, so the
	// stub must come first there too.
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	err := runGit(context.Background(), "", env, nil, "version")
	if err == nil {
		t.Fatal("stub git failure must surface")
	}
	if len(err.Error()) > maxCapturedStderrBytes+2048 {
		t.Fatalf("returned error exceeds capture budget: %d bytes", len(err.Error()))
	}
}

func TestAskPassScriptContainsNoSecretMaterial(t *testing.T) {
	opts := Options{Username: "u", Token: "sekrit"}
	script, err := writeAskPass(opts, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	defer script.cleanup()
	data, err := os.ReadFile(strings.TrimPrefix(script.env[len(script.env)-3], "GIT_ASKPASS="))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("sekrit")) {
		t.Fatal("askpass script embeds the secret")
	}
	info, err := os.Stat(strings.TrimPrefix(script.env[len(script.env)-3], "GIT_ASKPASS="))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("askpass script must be 0700, got %v", info.Mode().Perm())
	}
	script.cleanup()
	if _, err := os.Stat(strings.TrimPrefix(script.env[len(script.env)-3], "GIT_ASKPASS=")); !os.IsNotExist(err) {
		t.Fatal("cleanup must remove the askpass script")
	}
}
