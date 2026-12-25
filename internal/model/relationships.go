package model

import (
	"encoding/json"
	"strings"
)

// SpawnParent accepts only explicit metadata, never titles, prompts or inferred
// naming conventions. Fork lineage is a separate relationship.
func SpawnParent(source json.RawMessage) string {
	var value struct {
		Subagent struct {
			ThreadSpawn struct {
				Parent string `json:"parent_thread_id"`
			} `json:"thread_spawn"`
		} `json:"subagent"`
	}
	if json.Unmarshal(source, &value) != nil {
		return ""
	}
	return value.Subagent.ThreadSpawn.Parent
}

// SourceKind names the kind of agent a structured source describes, "" for
// none of the known ones.
func SourceKind(source string) string {
	lower := strings.ToLower(source)
	switch {
	case strings.Contains(lower, `"guardian"`):
		return "guardian"
	case strings.Contains(lower, `"memory"`):
		return "memory"
	case strings.Contains(lower, `"subagent"`), strings.Contains(lower, `"thread_spawn"`):
		return "subagent"
	}
	return ""
}
