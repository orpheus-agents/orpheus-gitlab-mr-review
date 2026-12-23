package connector

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/orpheus-agents/orpheus-gitlab-mr-review/internal/orpheus"
	"github.com/orpheus-agents/orpheus-gitlab-mr-review/internal/review"
	"github.com/orpheus-agents/orpheus-gitlab-mr-review/internal/workflow"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestHookFailurePublication(t *testing.T) {
	input := eligibleReviewInput()
	for _, tc := range []struct {
		name, language, template, want string
	}{
		{"current", "Russian", "Ошибка. {{ .Reason }}", "Ошибка. Не удалось определить адрес сервера Git через DNS."},
		{"English", "en", "Failed. {{ .Reason }}", "Failed. DNS could not resolve the Git server address."},
		{"omit", "ru", "Ошибка проверки", "Ошибка проверки"},
		{"old", "ru-RU", "{{ .Reason }}", "Не удалось подготовить репозиторий для ревью (before_run, код 10)."},
		{"language changed", "en", "Ошибка. {{ .Reason }}", "Ошибка. Could not prepare the repository for review (before_run, exit code 10)."},
		{"other id", "RU", "{{ .Reason }}", "Не удалось подготовить репозиторий для ревью (before_run, код 10)."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := workflow.Options{WorkflowID: "review", Language: tc.language, Instructions: "Check this diff.", Notes: review.NoteTemplates{Fail: tc.template}}
			metadata, err := workflow.DecodeMetadata(recoveredMetadata(t, input))
			require.NoError(t, err)
			metadata.Notes = &options.Notes
			if tc.name != "other id" {
				metadata.WorkflowID = options.WorkflowID
			}
			if tc.name == "language changed" {
				options.Language = "ru"
			}
			if tc.name != "old" {
				metadata.WorkflowRevision, err = workflow.Revision(options)
				require.NoError(t, err)
			}
			options.Language = tc.language
			raw, err := json.Marshal(metadata)
			require.NoError(t, err)
			const private = "secret @user https://private.test"
			client := &orpheusMock{
				find: func(context.Context, orpheus.ReviewSessionKey) ([]orpheus.Session, error) {
					return []orpheus.Session{{ID: "session", RunID: "run", Status: "failed", ErrorCode: "hook_failed", ErrorMessage: private, Hooks: []orpheus.HookResult{
						{Name: "before_run", Status: "failed", ErrorCode: "hook_failed", ExitCode: new(10), OutputCompleteness: "truncated", Output: private, ErrorMessage: private},
					}}}, nil
				},
				metadata: func(context.Context, string, string, string) (json.RawMessage, error) { return raw, nil },
			}
			pub := &reviewPublisherStub{}
			r := NewReconciler(zap.NewNop(), nil, client, testSessionContractBuilder, ReconcilerConfig{Publisher: pub, OptionsForProject: func(int64) workflow.Options { return options }})
			require.NoError(t, r.Reconcile(t.Context(), input))
			require.Equal(t, 1, pub.errorCalls)
			require.Equal(t, 1, client.metadataCalls)
			require.Zero(t, client.createCalls)
			note, err := review.RenderNote(pub.failure.Notes.Fail, review.NoteData{Reason: pub.failure.Message})
			require.NoError(t, err)
			require.Equal(t, tc.want, note)
		})
	}
}

func TestHookFailurePriority(t *testing.T) {
	d := failureDetails{current: true}
	h := orpheus.HookResult{Name: "after_run", Status: "failed", ErrorCode: "hook_failed", ExitCode: new(20)}
	s := orpheus.Session{ErrorCode: "hook_failed", Hooks: []orpheus.HookResult{h}}
	require.Equal(t, "Some checks remain unfinished. No findings were published.", d.message("run_failed", s))
	require.Contains(t, d.message("after_run_failed", s), "unfinished")
	for _, code := range []string{"harness_failed", "cancelled"} {
		s.ErrorCode = code
		s.ErrorMessage = "Primary failure"
		require.Equal(t, "Primary failure", d.message("run_failed", s))
		require.Equal(t, "Primary failure", d.message("run_cancelled", s))
	}
	for code, part := range map[string]string{
		"hook_timeout": "in time", "hook_environment_unavailable": "environment", "hook_launch_failed": "could not start", "hook_result_unavailable": "result is unavailable",
	} {
		s.ErrorCode = code
		s.Hooks[0].ErrorCode = code
		require.Contains(t, d.message("run_failed", s), part)
	}
	s.ErrorCode = "hook_failed"
	require.Equal(t, "A review hook failed.", d.message("run_failed", s))
	s.Hooks = []orpheus.HookResult{h, h}
	require.Equal(t, "A review hook failed.", d.message("run_failed", s))
	s.Hooks = []orpheus.HookResult{h}
	s.Hooks[0].ExitCode = new(10)
	require.Contains(t, d.message("run_failed", s), "after_run, exit code 10")
	s.Hooks[0].ExitCode = nil
	require.Contains(t, d.message("run_failed", s), "(after_run)")
	s.Hooks[0].Name = "private"
	require.Equal(t, "A review hook failed.", d.message("run_failed", s))
}

func TestExitReasons(t *testing.T) {
	for exit, want := range map[int]string{10: "DNS", 11: "connect", 12: "denied", 13: "requested revision", 14: "revision changed", 15: "timed out", 16: "interrupted", 17: "temporarily", 18: "certificate", 20: "unfinished", 21: "format"} {
		name := "before_run"
		if exit >= 20 {
			name = "after_run"
		}
		require.Contains(t, failureDetails{}.exitReason(name, exit), want)
		require.NotEmpty(t, failureDetails{language: "ru"}.exitReason(name, exit))
	}
	require.Empty(t, failureDetails{}.exitReason("before_run", 128))
	require.Empty(t, failureDetails{}.exitReason("before_run", 20))
}
