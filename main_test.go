package main

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestStartupProcess(t *testing.T) {
	if os.Getenv("ORPHEUS_STARTUP_TEST") != "1" {
		return
	}
	main()
}

func TestFailuresEmitJSONAndExitOne(t *testing.T) {
	t.Parallel()

	gitLab := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	t.Cleanup(gitLab.Close)

	tests := []struct {
		name       string
		env        []string
		configFile string
		msg        string
		errorText  string
		workflows  bool
	}{
		{
			name:      "missing configuration",
			msg:       "failed to load configuration",
			errorText: "GITLAB_BASE_URL is required",
		},
		{
			name:      "configuration failure with fatal log level",
			env:       []string{"LOG_LEVEL=fatal"},
			msg:       "failed to load configuration",
			errorText: "GITLAB_BASE_URL is required",
		},
		{
			name:       "malformed configuration file",
			configFile: "=invalid\n",
			msg:        "failed to load configuration",
			errorText:  "read config:",
		},
		{
			name:      "invalid catalog port",
			env:       []string{"ORPHEUS_BASE_URL=https://core.example:65536", "GITLAB_BASE_URL=" + gitLab.URL, "GITLAB_TOKEN=test-token"},
			msg:       "failed to load configuration",
			errorText: "ORPHEUS_BASE_URL must use a valid TCP port",
		},
		{
			name:      "invalid logger configuration",
			env:       []string{"LOG_LEVEL=invalid"},
			msg:       "failed to initialize application",
			errorText: "parse log level:",
			workflows: true,
		},
		{
			name:      "missing workflows",
			env:       []string{"LOG_LEVEL=fatal"},
			msg:       "failed to initialize application",
			errorText: "workflows",
		},
		{
			name:      "incompatible workflow",
			msg:       "application failed",
			errorText: `workflow "test-review": base: profile "test-profile", template "test-template": incompatible_harness`,
			workflows: true,
		},
		{
			name:      "runtime failure",
			env:       []string{"LOG_LEVEL=debug", "ORPHEUS_WEB_BASE_URL=https://web.example.com:"},
			msg:       "application failed",
			errorText: "resolve authenticated GitLab reviewer:",
			workflows: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var item string
				switch r.URL.Path {
				case "/api/v1/profiles":
					item = `{"name":"test-profile","active":true,"account_active":true,"harness":"codex"}`
				case "/api/v1/templates":
					item = `{"name":"test-template","active":true,"harnesses":["codex"]}`
					if tt.name == "incompatible workflow" {
						item = `{"name":"test-template","active":true,"harnesses":["opencode"]}`
					}
				default:
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(`{"items":[` + item + `],"next_cursor":null,"prev_cursor":null}`))
			}))
			t.Cleanup(core.Close)
			dir := t.TempDir()
			if tt.configFile != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte(tt.configFile), 0o600))
			}
			if tt.workflows {
				require.NoError(t, os.Mkdir(filepath.Join(dir, "workflows"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "workflows", "review.md"), []byte("---\nid: test-review\nprofile: test-profile\nsandbox_template: test-template\nservices: []\n---\n# Review policy\n"), 0o600))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			binary, err := os.Executable()
			require.NoError(t, err)
			cmd := exec.CommandContext(ctx, binary, "-test.run=^TestStartupProcess$")
			cmd.Dir = dir
			// Use only test configuration so local credentials and .env cannot affect the child.
			cmd.Env = []string{
				"ORPHEUS_STARTUP_TEST=1",
				// Coverage-instrumented binaries need a directory even when main calls os.Exit.
				"GOCOVERDIR=" + t.TempDir(),
			}
			if tt.msg != "failed to load configuration" {
				cmd.Env = append(cmd.Env,
					"GITLAB_BASE_URL="+gitLab.URL,
					"GITLAB_TOKEN=test-token",
					"ORPHEUS_BASE_URL="+core.URL,
					"ORPHEUS_API_KEY=test-key",
					"WORKFLOWS_DIR=workflows",
					"HTTP_TIMEOUT_SECONDS=1",
					"SHUTDOWN_TIMEOUT_SECONDS=1",
				)
			}
			cmd.Env = append(cmd.Env, tt.env...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err = cmd.Run()
			require.NoError(t, ctx.Err(), "process timed out: %s", stdout.String())
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr)
			require.Equal(t, 1, exitErr.ExitCode())
			require.Empty(t, stderr.String())
			require.NotEmpty(t, stdout.String())
			require.True(t, strings.HasSuffix(stdout.String(), "\n"))

			var lastRecord map[string]any
			for line := range strings.SplitSeq(strings.TrimSuffix(stdout.String(), "\n"), "\n") {
				var record map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &record), "log record: %s", line)
				require.NotEmpty(t, record["timestamp"])
				require.NotEmpty(t, record["level"])
				require.NotEmpty(t, record["msg"])
				lastRecord = record
			}
			require.Equal(t, "error", lastRecord["level"])
			require.Equal(t, tt.msg, lastRecord["msg"])
			require.Contains(t, lastRecord["error"], tt.errorText)
		})
	}
}
