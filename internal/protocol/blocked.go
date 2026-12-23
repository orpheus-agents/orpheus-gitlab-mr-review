package protocol

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	artifactID    = regexp.MustCompile(`^F-[0-9]{4,}$`)
	unsafeSummary = regexp.MustCompile(`(?i)[@<>]|//|\b(?:www\.|(?:https?|ftps?|file|mailto|data|javascript|ssh|git):[^\s\p{Z}])|\b[\w-]+\.[a-z]{2,}[/#?]`)
)

func validID(id string, limit int) bool {
	return len(id) <= limit && artifactID.MatchString(id)
}

type BlockedCheck struct {
	ID      string `json:"id"`
	Summary string `json:"summary,omitempty"`
}

type BlockedChecks []BlockedCheck

// The array is absent in v1, required in v2 and never nullable.
func (checks *BlockedChecks) UnmarshalJSON(data []byte) error {
	var entries []struct {
		ID      string          `json:"id"`
		Summary json.RawMessage `json:"summary"`
	}
	if err := decodeSingleJSON(data, &entries); err != nil {
		return err
	}
	if entries == nil {
		return errors.New("expected blocked check array")
	}
	result := make(BlockedChecks, len(entries))
	for i, entry := range entries {
		result[i].ID = entry.ID
		if entry.Summary != nil {
			var text string
			if entry.Summary[0] != '"' || json.Unmarshal(entry.Summary, &text) != nil {
				return errors.New("expected blocked check summary string")
			}
			result[i].Summary = safeSummary(text)
		}
	}
	*checks = result
	return nil
}

// Match review_pack.py. Invalid public text loses only its description, never the check.
func safeSummary(text string) string {
	if len(text) > 512 || !utf8.ValidString(text) || unsafeSummary.MatchString(text) {
		return ""
	}
	for _, r := range text {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return ""
		}
	}
	return strings.TrimSpace(text)
}
