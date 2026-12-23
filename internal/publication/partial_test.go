package publication

import (
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-gitlab-mr-review/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestPartialBodyLimitsAndLocalizesChecks(t *testing.T) {
	bundle := protocol.Bundle{Stage: protocol.StagePartial, Blocked: make(protocol.BlockedChecks, 11)}
	bundle.Blocked[10].Summary = "hidden"
	body := partialBody(bundle, "")
	require.Contains(t, body, "Review incomplete.")
	require.Contains(t, body, "No findings confirmed.")
	require.Equal(t, 10, strings.Count(body, "One required check could not be completed."))
	require.Contains(t, body, "Additional unfinished checks: 1.")
	require.NotContains(t, body, "hidden")
	require.NotContains(t, body, "✅")
	bundle.Blocked[0].Summary = "*Проверка* [API]"
	body = partialBody(bundle, "RU-ru")
	require.Contains(t, body, "Ревью неполное.")
	require.Contains(t, body, "\\*Проверка\\* \\[API\\]")
	require.Contains(t, body, "Одну из обязательных проверок не удалось завершить.")
}
