package connector

import (
	"fmt"
	"strings"

	"github.com/orpheus-agents/orpheus-gitlab-mr-review/internal/orpheus"
	"github.com/orpheus-agents/orpheus-gitlab-mr-review/internal/review"
)

type failureDetails struct {
	notes    review.NoteTemplates
	language string
	current  bool
}

func hookFailure(code string, session orpheus.Session) bool {
	return code == "after_run_failed" || (code == "run_failed" && strings.HasPrefix(session.ErrorCode, "hook_"))
}

// A failed cleanup hook must not mask cancellation or an earlier agent failure.
func (d failureDetails) message(code string, session orpheus.Session) string {
	if hookFailure(code, session) {
		return d.hookMessage(code, session)
	}
	switch code {
	case "run_failed", "run_cancelled":
		if strings.TrimSpace(session.ErrorMessage) != "" {
			return session.ErrorMessage
		}
		return session.AgentErrorMessage
	case "agent_not_completed":
		return session.AgentErrorMessage
	}
	return ""
}

func (d failureDetails) text(en, ru string) string {
	lang := strings.ToLower(d.language)
	if lang == "russian" || lang == "ru" || strings.HasPrefix(lang, "ru-") {
		return ru
	}
	return en
}

// Never interpolate hook output or upstream diagnostics into a review.
func (d failureDetails) hookMessage(code string, session orpheus.Session) string {
	unknown := d.text("A review hook failed.", "Не удалось выполнить хук ревью.")
	var failed *orpheus.HookResult
	for i := range session.Hooks {
		h := &session.Hooks[i]
		if h.Status != "failed" {
			continue
		}
		if code == "after_run_failed" {
			if h.Name != "after_run" {
				continue
			}
		} else if h.ErrorCode != session.ErrorCode {
			continue
		}
		if failed != nil {
			return unknown
		}
		failed = h
	}
	if failed == nil {
		return unknown
	}
	var stage string
	switch failed.Name {
	case "before_run":
		stage = d.text("Could not prepare the repository for review", "Не удалось подготовить репозиторий для ревью")
	case "after_run":
		stage = d.text("Could not collect the review results", "Не удалось собрать результаты ревью")
	default:
		return unknown
	}
	switch failed.ErrorCode {
	case "hook_timeout":
		return stage + d.text(" in time.", " за отведённое время.")
	case "hook_launch_failed":
		return stage + d.text(". The hook could not start.", ". Не удалось запустить хук.")
	case "hook_environment_unavailable":
		return stage + d.text(". The hook environment is unavailable.", ". Окружение хука недоступно.")
	case "hook_result_unavailable":
		return stage + d.text(". The hook result is unavailable.", ". Результат хука недоступен.")
	case "hook_failed":
		if d.current && failed.ExitCode != nil {
			if reason := d.exitReason(failed.Name, *failed.ExitCode); reason != "" {
				return reason
			}
		}
	}
	if failed.ExitCode == nil {
		return stage + " (" + failed.Name + ")."
	}
	return fmt.Sprintf("%s (%s, %s %d).", stage, failed.Name, d.text("exit code", "код"), *failed.ExitCode)
}

func (d failureDetails) exitReason(hook string, exit int) string {
	switch hook {
	case "before_run":
		switch exit {
		case 10:
			return d.text("DNS could not resolve the Git server address.", "Не удалось определить адрес сервера Git через DNS.")
		case 11:
			return d.text("Could not connect to the Git server.", "Не удалось подключиться к серверу Git.")
		case 12:
			return d.text("The Git server denied access to the repository.", "Сервер Git отказал в доступе к репозиторию.")
		case 13:
			return d.text("The Git server could not find the requested revision.", "Сервер Git не нашёл запрошенную версию для ревью.")
		case 14:
			return d.text("The revision changed during review preparation.", "За время подготовки ревью изменилась версия кода.")
		case 15:
			return d.text("The Git request timed out.", "Истекло время ожидания ответа от сервера Git.")
		case 16:
			return d.text("The repository download was interrupted.", "Загрузка репозитория прервалась.")
		case 17:
			return d.text("The Git server is temporarily unavailable.", "Сервер Git временно недоступен.")
		case 18:
			return d.text("Could not verify the Git server certificate.", "Не удалось проверить сертификат сервера Git.")
		}
	case "after_run":
		switch exit {
		case 20:
			return d.text("Some checks remain unfinished. No findings were published.", "Часть проверок осталась незавершённой. Замечания не опубликованы.")
		case 21:
			return d.text("The review results failed format validation.", "Результаты ревью не прошли проверку формата.")
		}
	}
	return ""
}
