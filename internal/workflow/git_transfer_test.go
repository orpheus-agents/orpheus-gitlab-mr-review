package workflow

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBeforeRunGitFailures(t *testing.T) {
	t.Parallel()
	contract, err := BuildSessionContract(contractReviewInput(), contractOptions())
	require.NoError(t, err)
	const access = "fatal: unable to access 'https://example.test/x/': "
	const rpc = "error: RPC failed; "
	const ref = "fatal: couldn't find remote ref refs/merge-requests/2989/head"
	for _, tc := range []struct {
		name, command, diagnostic string
		want                      int
	}{
		{"git_dns_failed", "clone", "update available\n" + access + "Could not resolve host: example.test", 10},
		{"git_connection_failed", "fetch", access + "Failed to connect to example.test port 443: Connection refused", 11},
		{"git_access_denied", "clone", "remote: Could not resolve host: bad\n" + access + "The requested URL returned error: 403", 12},
		{"unauthorized", "clone", access + "The requested URL returned error: 401", 12},
		{"auth", "clone", "fatal: Authentication failed for 'https://example.test/'", 12},
		{"git_ref_missing", "ref", ref, 13},
		{"irrelevant ref", "clone", ref, 1},
		{"head_changed", "changed", "", 14},
		{"rev-parse failed", "rev-parse", "", 1},
		{"git_transfer_timeout", "clone", access + "Failed to connect to example.test: Connection timed out", 15},
		{"operation timeout", "clone", access + "Operation timed out after 5000 milliseconds", 15},
		{"curl timeout", "clone", rpc + "curl 28 Operation timed out", 15},
		{"git_transfer_interrupted", "ref", rpc + "curl 18 transfer closed with outstanding read data remaining\nfatal: early EOF", 16},
		{"truncated response", "clone", access + "end of response with 97 bytes missing", 16},
		{"truncated transfer", "clone", access + "transfer closed with 52 bytes remaining to read", 16},
		{"HTTP2 reset during fetch", "ref", rpc + "curl 92 HTTP/2 stream 5 was not closed cleanly: CANCEL (err 8)", 16},
		{"HTTP2 reset during discovery", "clone", access + "HTTP/2 stream 1 was not closed cleanly: INTERNAL_ERROR (err 2)", 16},
		{"unrelated curl 92", "clone", rpc + "curl 92 unrelated", 1},
		{"RPC empty response", "ref", rpc + "curl 52 Empty reply from server", 16},
		{"empty response", "clone", access + "Empty reply from server", 16},
		{"TLS interrupted", "ref", rpc + "curl 56 GnuTLS recv error (-110): The TLS connection was non-properly terminated.", 16},
		{"RPC send reset", "ref", rpc + "curl 55 Send failure: Connection reset by peer", 16},
		{"send reset", "clone", access + "Send failure: Connection reset by peer", 16},
		{"other send error", "clone", rpc + "curl 55 Other send error", 1},
		{"helper pipe closed", "pipe", rpc + "curl 52 Empty reply from server", 16},
		{"unknown pipe", "pipe", "unknown", 141},
		{"ambiguous pipe", "pipe", rpc + "curl 52 Empty reply from server\n" + rpc + "curl 28 Operation timed out", 141},
		{"cancelled", "term", rpc + "curl 52 Empty reply from server", 143},
		{"OpenSSL hostname", "clone", access + "SSL: no alternative certificate subject name matches target hostname 'git.test'", 18},
		{"GnuTLS hostname", "clone", access + "SSL: certificate subject name (wrong.test) does not match target hostname 'git.test'", 18},
		{"OpenSSL reset", "clone", access + "OpenSSL SSL_read: Connection reset by peer, errno 104", 16},
		{"OpenSSL RPC reset", "ref", rpc + "curl 56 OpenSSL SSL_read: Connection reset by peer, errno 104", 16},
		{"other TLS error", "ref", rpc + "curl 56 OpenSSL SSL_read: another error, errno 104", 1},
		{"RPC reset", "clone", rpc + "curl 56 Recv failure: Connection reset by peer", 16},
		{"unrelated curl 56", "clone", rpc + "curl 56 Proxy CONNECT aborted", 1},
		{"connection reset", "fetch", access + "Recv failure: Connection reset by peer", 16},
		{"git_service_unavailable", "clone", access + "The requested URL returned error: 503", 17},
		{"RPC connection timeout", "ref", rpc + "curl 28 Failed to connect to example.test port 443", 15},
		{"RPC timeout with generic suffix", "ref", rpc + "curl 28 Failed to connect to example.test port 443 after 75000 ms: Couldn't connect to server", 15},
		{"RPC timeout vs refusal", "ref", rpc + "curl 28 Failed to connect to example.test port 443: Connection refused", 1},
		{"RPC connection vs operation timeout", "ref", rpc + "curl 7 Operation timed out after 5000 milliseconds", 1},
		{"RPC connect timed out", "ref", rpc + "curl 7 Failed to connect to example.test port 443: Connection timed out", 15},
		{"RPC connection failed", "ref", rpc + "curl 7 Failed to connect to example.test: Connection refused", 11},
		{"RPC DNS", "ref", rpc + "curl 6 Could not resolve host: example.test", 10},
		{"RPC conflict", "ref", rpc + "HTTP 503 curl 28 Operation too slow. Less than 1 bytes/sec transferred the last 1 seconds", 1},
		{"RPC conflicting gateway statuses", "ref", rpc + "HTTP 502 curl 22 The requested URL returned error: 503", 1},
		{"RPC conflicting access statuses", "ref", rpc + "HTTP 401 curl 22 The requested URL returned error: 403", 1},
		{"conflicting responses", "ref", access + "The requested URL returned error: 502\n" + rpc + "HTTP 503 curl 22 The requested URL returned error: 503", 1},
		{"RPC contradictory status", "ref", rpc + "HTTP 503 curl 22 The requested URL returned error: 403", 1},
		{"bad gateway", "fetch", rpc + "HTTP 502 curl 22 The requested URL returned error: 502", 17},
		{"gateway timeout", "clone", access + "The requested URL returned error: 504", 17},
		{"git_tls_failed", "clone", access + "SSL certificate problem: certificate has expired", 18},
		{"GnuTLS", "clone", access + "server certificate verification failed. CAfile: none CRLfile: none", 18},
		{"low speed", "clone", access + "Operation too slow. Less than 1 bytes/sec transferred the last 1 seconds", 15},
		{"connect timeout", "clone", access + "Failed to connect to test port 443: Timeout was reached", 15},
		{"credential challenge", "clone", "fatal: could not read Password for 'https://test': terminal prompts disabled", 12},
		{"TLS handshake timeout", "clone", access + "SSL connection timeout", 15},
		{"other TLS connection failure", "clone", access + "SSL connection failed", 1},
		{"curl TLS", "clone", rpc + "curl 60 SSL peer certificate", 18},
		{"http boundary", "clone", access + "The requested URL returned error: 5030", 1},
		{"curl boundary", "clone", rpc + "curl 280 bad", 1},
		{"url", "clone", "fatal: unable to access 'https://example.test/503/': unrelated", 1},
		{"remote", "clone", "remote: " + access + "Could not resolve host: foo", 1},
		{"conflict", "clone", access + "Could not resolve host: foo\n" + access + "The requested URL returned error: 403", 1},
		{"reserved tool status", "checkout", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			script := `#!/bin/sh
op=$1
case "$FAIL" in pipe|term) op=$FAIL;; esac
case "$*" in *+refs/*) op=ref;; esac
if [ "$op" = "$FAIL" ]; then
  echo "$op" >> "$CALLS"
  echo "$DIAG" >&2
  case "$op" in
   pipe) kill -PIPE $$;;
   term) kill -TERM $$;;
   clone|fetch|ref) test "$LC_ALL" = C || exit 99; exit 128;;
   *) exit 10;;
  esac
fi
if [ "$op" = rev-parse ]; then
  if [ "$FAIL" = changed ]; then echo other; else echo head; fi
fi
`
			require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "sleep"), []byte("#!/bin/sh\nexit 0\n"), 0700))
			cmd := exec.Command("sh", "-c", *contract.Request.Configuration.Hooks.BeforeRun)
			cmd.Dir = t.TempDir()
			calls := filepath.Join(dir, "calls")
			cmd.Env = append(hookEnvironment(*contract.Request.Env), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "CALLS="+calls, "FAIL="+tc.command, "DIAG="+tc.diagnostic)
			stdout, err := cmd.Output()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, tc.want, exit.ExitCode(), string(exit.Stderr))
			require.Empty(t, stdout)
			if tc.command != "changed" {
				log, err := os.ReadFile(calls)
				require.NoError(t, err)
				attempts := 1
				switch tc.want {
				case 10, 11, 15, 16, 17:
					attempts = 3
					require.Contains(t, string(exit.Stderr), "before_run: exhausted git ")
				}
				require.Equal(t, strings.Repeat(tc.command+"\n", attempts), string(log))
			}
		})
	}
}

// Exercise Git's diagnostic formats at both phases of the HTTP transport.
func TestGitTransferHTTP(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "base")
	advertised := runGit(t, dir, "upload-pack", "--stateless-rpc", "--advertise-refs", ".")
	for _, tc := range []struct {
		name         string
		status, exit int
		rpc          bool
	}{
		{"challenge", 401, 12, false}, {"denied", 403, 12, false}, {"unavailable", 503, 17, false},
		{"short advertisement", 200, 16, false}, {"RPC unavailable", 503, 17, true}, {"short RPC", 200, 16, true},
		{"RPC refused", -2, 11, true}, {"reset RPC", 0, 16, true}, {"empty RPC response", -1, 16, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var server *httptest.Server
			server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.rpc && r.Method == http.MethodGet {
					if tc.status == -2 {
						w.Header().Set("Connection", "close")
						if err := server.Listener.Close(); err != nil {
							t.Error(err)
						}
					}
					w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
					_, _ = io.WriteString(w, "001e# service=git-upload-pack\n0000"+advertised)
					return
				}
				switch tc.status {
				case -1, 0:
					_, _ = io.Copy(io.Discard, r.Body)
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					if tc.status == 0 {
						if err := conn.(*net.TCPConn).SetLinger(0); err != nil {
							t.Error(err)
						}
					}
					_ = conn.Close()
					return
				case 401:
					w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
				case 200:
					w.Header().Set("Content-Length", "100")
				}
				w.WriteHeader(tc.status)
				if tc.status == 200 {
					_, _ = io.WriteString(w, "abc")
				}
			}))
			server.Start()
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "python3", "-I", "-", "false", "1", "clone", "--no-checkout", "--", server.URL+"/repo.git", ".")
			cmd.Stdin = strings.NewReader(gitTransfer)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0="}
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, tc.exit, exit.ExitCode(), string(output))
		})
	}
}

func TestGitTransferDoesNotWaitForHelperStderr(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// A background credential helper holds stderr until the test directory is removed.
	script := `#!/bin/sh
(n=0; while [ -d "$HELPER_DIR" ] && [ "$n" -lt 100 ]; do sleep 0.1; n=$((n+1)); done) </dev/null >/dev/null &
echo "fatal: Authentication failed for 'https://example.test/'" >&2
exit 128
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "-I", "-", "false", "1", "clone")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(gitTransfer)
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "HELPER_DIR="+dir)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 12, exit.ExitCode(), string(output))
	require.Contains(t, string(output), "Authentication failed")
}

func TestBeforeRunGitRetries(t *testing.T) {
	t.Parallel()
	input := contractReviewInput()
	contract, err := BuildSessionContract(input, contractOptions())
	require.NoError(t, err)
	const success = "clone sleep-2 clone fetch sleep-2 fetch ref sleep-2 ref sleep-5 ref rev-parse cat-file cat-file checkout"
	for _, tc := range []struct {
		name, trace string
		exit        int
	}{
		{"recover", success, 0},
		{"exhausted", "clone sleep-2 clone sleep-5 clone", 16},
		{"denied", "clone sleep-2 clone", 12},
		{"residue", "clone", 10},
		{"late-residue", "clone sleep-2", 10},
		{"changed", "clone fetch ref sleep-2 ref rev-parse", 14},
		{"cancel", "clone sleep-2", -1},
		{"sleep-failed", "clone sleep-2", 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bin := t.TempDir()
			trace := filepath.Join(bin, "trace")
			git := `#!/bin/sh
set -eu
case "$*" in
  "clone --no-checkout -- $ORPHEUS_GITLAB_PROJECT_CLONE_URL .") op=clone ;;
  "fetch --no-tags origin") op=fetch ;;
  "fetch --no-tags origin +refs/merge-requests/2989/head:refs/remotes/origin/orpheus-mr-2989") op=ref ;;
  clone*|fetch*) exit 99 ;;
  *) op=$1 ;;
esac
echo "$op" >> "$TRACE"
attempt=$(grep -cx "$op" "$TRACE")
case "$SCENARIO:$op:$attempt" in
  residue:clone:1) echo keep > .partial ;;
  changed:clone:*|changed:fetch:*) exit 0 ;;
  changed:rev-parse:*) echo other; exit 0 ;;
  denied:clone:2) reason="The requested URL returned error: 403" ;;
  exhausted:clone:2|*:ref:1) reason="The requested URL returned error: 503" ;;
  exhausted:clone:3|recover:ref:2) reason="Connection reset by peer" ;;
  *:clone:1|recover:fetch:1) reason="Could not resolve host: example.test" ;;
  *:rev-parse:*) echo head; exit 0 ;;
  *) exit 0 ;;
esac
echo "fatal: unable to access 'https://example.test/': ${reason:-Could not resolve host: example.test}" >&2
exit 128
`
			sleep := `#!/bin/sh
echo "sleep-$1" >> "$TRACE"
case "$SCENARIO" in
  late-residue) echo keep > .partial ;;
  cancel) kill -TERM "$HOOK_PID" ;;
  sleep-failed) echo sleep-output; echo sleep-error >&2; exit 17 ;;
esac
`
			require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(git), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "sleep"), []byte(sleep), 0700))
			cmd := exec.Command("sh", "-c", "export HOOK_PID=$$\n"+*contract.Request.Configuration.Hooks.BeforeRun)
			cmd.Dir = t.TempDir()
			cmd.Env = append(hookEnvironment(*contract.Request.Env), "TRACE="+trace, "SCENARIO="+tc.name, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			var stderr strings.Builder
			cmd.Stderr = &stderr
			stdout, err := cmd.Output()
			if tc.exit == 0 {
				require.NoError(t, err, stderr.String())
			} else {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit)
				require.Equal(t, tc.exit, exit.ExitCode(), stderr.String())
			}
			require.Empty(t, stdout)
			got, err := os.ReadFile(trace)
			require.NoError(t, err)
			require.Equal(t, strings.Fields(tc.trace), strings.Fields(string(got)))
			if strings.Contains(tc.name, "residue") {
				data, err := os.ReadFile(filepath.Join(cmd.Dir, ".partial"))
				require.NoError(t, err)
				require.Equal(t, "keep\n", string(data))
			}
			if tc.name == "recover" {
				require.Contains(t, stderr.String(), "before_run: retry git clone 2/3 in 2s\n")
				require.Contains(t, stderr.String(), "before_run: retry git fetch 3/3 in 5s\n")
			}
			require.NotContains(t, stderr.String(), "sleep-error")
			require.Equal(t, tc.name == "exhausted", strings.Contains(stderr.String(), "before_run: exhausted git"))
		})
	}
}
