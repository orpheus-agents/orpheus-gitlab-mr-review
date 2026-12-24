package workflow

import (
	"bytes"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPartialClonePreparesOfflineReview(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	runGit(t, dir, "init", "-b", "main", source)
	git := func(args ...string) string {
		t.Helper()
		return strings.TrimSpace(runGit(t, source, args...))
	}
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.com")
	git("config", "commit.gpgsign", "false")
	write := func(name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(source, name), []byte(content), 0600))
	}
	write("old", "only-in-history")
	git("add", "old")
	git("commit", "-m", "history")
	historical := git("rev-parse", "HEAD:old")
	require.NoError(t, os.Mkdir(filepath.Join(source, "lib"), 0700))
	write("lib/code", "base\n")
	write("removed", "private-deleted-line\n")
	write("old", "same\n")
	write("binary", "\x00before")
	git("add", ".")
	git("commit", "-m", "base")
	base := git("rev-parse", "HEAD")
	git("checkout", "-b", "feature")
	git("rm", "removed")
	git("mv", "old", "new")
	write("lib/code", "head\n")
	write("binary", "\x00after")
	git("commit", "-am", "feature")
	git("checkout", "main")
	write("other", "unrelated\n")
	git("add", ".")
	git("commit", "-m", "parallel")
	git("merge", "--no-ff", "-m", "merge", "feature")
	head := git("rev-parse", "HEAD")
	git("update-ref", "refs/merge-requests/2989/head", head)

	input := contractReviewInput()
	input.MergeRequest.DiffRefs.BaseSHA = base
	input.MergeRequest.DiffRefs.HeadSHA = head
	opts := contractOptions()
	opts.GitCloneFilter = "blob:none"
	contract, err := BuildSessionContract(input, opts)
	require.NoError(t, err)
	origin := (&url.URL{Scheme: "file", Path: source}).String()
	env := *contract.Request.Env
	env["ORPHEUS_GITLAB_PROJECT_CLONE_URL"] = origin
	before := func(workspace string, code int) string {
		t.Helper()
		cmd := exec.Command("sh", "-c", *contract.Request.Configuration.Hooks.BeforeRun)
		cmd.Dir = workspace
		cmd.Env = hookEnvironment(env)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.Output()
		if code == 0 {
			require.NoError(t, err, stderr.String())
		} else {
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, code, exit.ExitCode(), stderr.String())
		}
		require.Empty(t, stdout)
		require.NotContains(t, stderr.String(), "private-deleted-line")
		return stderr.String()
	}
	for _, enabled := range []bool{false, true} {
		git("config", "uploadpack.allowFilter", strconv.FormatBool(enabled))
		git("config", "uploadpack.allowAnySHA1InWant", "true")
		workspace := t.TempDir()
		log := before(workspace, 0)
		require.Equal(t, !enabled, strings.Contains(log, "filter_ignored"), log)
		// A full clone would pass every offline check but also have this unrelated blob.
		probe := exec.Command("git", "cat-file", "-e", historical)
		probe.Dir = workspace
		probe.Env = append(os.Environ(), "GIT_ALLOW_PROTOCOL=")
		require.Equal(t, enabled, probe.Run() != nil)
		for _, stage := range []string{"clone", "fetch_origin", "fetch_mr", "checkout", "diff"} {
			require.Contains(t, log, "stage="+stage+" attempt=1 start")
			require.Regexp(t, "stage="+stage+" attempt=1 duration_ms=[0-9]+ code=0", log)
		}
		require.Equal(t, head, strings.TrimSpace(runGit(t, workspace, "rev-parse", "HEAD")))
		require.Equal(t, git("rev-parse", "HEAD^{tree}"), strings.TrimSpace(runGit(t, workspace, "write-tree")))
		require.FileExists(t, filepath.Join(workspace, "other"))
		require.NoFileExists(t, filepath.Join(workspace, "removed"))
		for _, args := range [][]string{
			{"diff", base + "..." + head},
			{"diff", "--binary", "--full-index", base + "..." + head},
			{"log", "--oneline", base + ".." + head},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = workspace
			cmd.Env = append(os.Environ(), "GIT_ALLOW_PROTOCOL=")
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, string(output))
			require.Equal(t, runGit(t, source, args...), string(output))
		}
		require.NotContains(t, before(workspace, 0), "stage=clone")
		runGit(t, workspace, "remote", "set-url", "origin", "wrong")
		require.Contains(t, before(workspace, 1), "origin does not match")
	}
	// Explicit --filter on fetch would convert an existing full repository into
	// a promisor repository. Only the initial clone opts into partial storage.
	full := t.TempDir()
	runGit(t, full, "clone", origin, ".")
	runGit(t, full, "checkout", "--detach", base)
	write("unrelated", "new on main only\n")
	git("add", "unrelated")
	git("commit", "-m", "advance main after the full clone")
	log := before(full, 0)
	require.NotContains(t, log, "stage=clone")
	require.Contains(t, log, "stage=diff")
	require.Equal(t, "false", strings.TrimSpace(runGit(t, full, "config", "--bool", "--default=false", "remote.origin.promisor")))
	require.Equal(t, "new on main only\n", runGit(t, full, "-c", "protocol.allow=never", "show", "origin/main:unrelated"))

	// A same-origin workspace can have sparse paths left over from an earlier checkout.
	sparse := t.TempDir()
	runGit(t, sparse, "clone", "--sparse", "--filter=blob:none", origin, ".")
	runGit(t, sparse, "checkout", "--detach", base)
	require.NoFileExists(t, filepath.Join(sparse, "lib", "code"))
	before(sparse, 0)
	content, err := os.ReadFile(filepath.Join(sparse, "lib", "code"))
	require.NoError(t, err)
	require.Equal(t, "head\n", string(content))

	unfinished := t.TempDir()
	runGit(t, unfinished, "clone", "--no-checkout", "--filter=blob:none", origin, ".")
	require.NotContains(t, before(unfinished, 0), "stage=clone")
	require.FileExists(t, filepath.Join(unfinished, "lib", "code"))

	// A staged file matching the incoming revision would look clean after checkout.
	staged := t.TempDir()
	runGit(t, sparse, "worktree", "add", "--detach", staged, base)
	require.NoError(t, os.WriteFile(filepath.Join(staged, "lib", "code"), []byte("head\n"), 0600))
	runGit(t, staged, "add", "lib/code")
	require.Contains(t, before(staged, 1), "tracked changes")
	require.Equal(t, base, strings.TrimSpace(runGit(t, staged, "rev-parse", "HEAD")))
	require.Equal(t, "head\n", runGit(t, staged, "show", ":lib/code"))

	for _, flag := range []string{"--skip-worktree", "--assume-unchanged"} {
		hidden := t.TempDir()
		runGit(t, sparse, "worktree", "add", "--detach", hidden, base)
		runGit(t, hidden, "update-index", flag, "lib/code")
		require.NoError(t, os.Remove(filepath.Join(hidden, "lib", "code")))
		require.Contains(t, before(hidden, 1), "hidden tracked paths", flag)
		require.Equal(t, base, strings.TrimSpace(runGit(t, hidden, "rev-parse", "HEAD")), flag)
		require.NoFileExists(t, filepath.Join(hidden, "lib", "code"), flag)
	}

	linked := t.TempDir()
	runGit(t, sparse, "worktree", "add", "--detach", linked, base)
	require.FileExists(t, filepath.Join(linked, ".git"))
	require.NotContains(t, before(linked, 0), "stage=clone")
	require.Equal(t, head, strings.TrimSpace(runGit(t, linked, "rev-parse", "HEAD")))
	path := filepath.Join(linked, "lib", "code")
	require.NoError(t, os.WriteFile(path, []byte("local edit"), 0600))
	require.Contains(t, before(linked, 1), "tracked changes")
	runGit(t, linked, "add", "lib/code")
	require.Contains(t, before(linked, 1), "tracked changes")
	content, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "local edit", string(content))
	runGit(t, sparse, "remote", "set-url", "origin", "wrong")
	require.Contains(t, before(linked, 1), "origin does not match")

	git("update-ref", "refs/merge-requests/2989/head", base)
	require.NotContains(t, before(t.TempDir(), 14), "stage=checkout")
}

func TestPartialCloneTransferFailures(t *testing.T) {
	t.Parallel()
	opts := contractOptions()
	opts.GitCloneFilter = "blob:none"
	contract, err := BuildSessionContract(contractReviewInput(), opts)
	require.NoError(t, err)
	const git = `#!/bin/sh
set -eu
case "$1" in
  clone) test "$2" = "--filter=blob:none"; exit ;;
  rev-parse) echo head; exit ;;
  diff) echo "patch-must-not-leak" ;;
  checkout) ;;
  *) exit ;;
esac
echo "$1" >> "$TRACE"
if [ "$1" != "$FAIL" ]; then exit 0; fi
if [ "$MODE" = recover ] && [ "$(grep -c "$1" "$TRACE")" -gt 1 ]; then exit 0; fi
case "$MODE" in
  denied) echo "fatal: unable to access 'https://example.test/': The requested URL returned error: 403" >&2 ;;
  unknown) echo "fatal: could not fetch abc from promisor remote" >&2 ;;
  *) echo "error: RPC failed; curl 18 transfer closed with outstanding read data remaining" >&2 ;;
esac
exit 128
`
	for _, tc := range []struct {
		fail, mode, trace string
		code              int
	}{
		{"checkout", "recover", "checkout 2 checkout diff", 0},
		{"diff", "recover", "checkout diff 2 diff", 0},
		{"diff", "exhaust", "checkout diff 2 diff 5 diff", 16},
		{"checkout", "denied", "checkout", 12},
		{"diff", "unknown", "checkout diff", 1},
	} {
		t.Run(tc.fail+"-"+tc.mode, func(t *testing.T) {
			t.Parallel()
			bin := t.TempDir()
			trace := filepath.Join(bin, "trace")
			require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(git), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "sleep"), []byte("#!/bin/sh\necho \"$1\" >> \"$TRACE\"\n"), 0700))
			cmd := exec.Command("sh", "-c", *contract.Request.Configuration.Hooks.BeforeRun)
			cmd.Dir = t.TempDir()
			cmd.Env = append(hookEnvironment(*contract.Request.Env), "TRACE="+trace, "FAIL="+tc.fail, "MODE="+tc.mode, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			stdout, err := cmd.Output()
			require.Empty(t, stdout)
			require.NotContains(t, stderr.String(), "patch-must-not-leak")
			require.NotContains(t, stderr.String(), "example.test")
			require.Contains(t, stderr.String(), "stage="+tc.fail+" attempt=1 start")
			if tc.code == 0 {
				require.NoError(t, err, stderr.String())
				require.Regexp(t, "stage="+tc.fail+" attempt=2 duration_ms=[0-9]+ code=0", stderr.String())
			} else {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit)
				require.Equal(t, tc.code, exit.ExitCode(), stderr.String())
				require.NoFileExists(t, filepath.Join(cmd.Dir, contract.Metadata.Review.ArtifactsPath, "contract.json"))
			}
			data, err := os.ReadFile(trace)
			require.NoError(t, err)
			require.Equal(t, strings.Fields(tc.trace), strings.Fields(string(data)))
			require.Equal(t, 1, strings.Count(stderr.String(), "stage=clone attempt=1 start"))
		})
	}
}
