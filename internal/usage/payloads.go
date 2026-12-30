package usage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"tokenusage/internal/model"
)

// The records of a rollout, with the fields the ledger is kept from.

type envelope struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// request is the request's usage record a record is, or a compaction carries;
// nil when there is none.
func (e envelope) request() *responseUsageRecord {
	switch e.Type {
	case "token_usage_record":
		var record responseUsageRecord
		if json.Unmarshal(e.Payload, &record) == nil {
			return &record
		}
	case "compacted":
		var payload compactedPayload
		if json.Unmarshal(e.Payload, &payload) == nil {
			return payload.Record
		}
	}
	return nil
}

type sessionMetaPayload struct {
	ID            string          `json:"id"`
	SessionID     string          `json:"session_id"`
	Timestamp     string          `json:"timestamp"`
	Cwd           string          `json:"cwd"`
	Originator    string          `json:"originator"`
	CLIValue      string          `json:"cli_version"`
	Source        json.RawMessage `json:"source"`
	ThreadSource  string          `json:"thread_source"`
	ModelProvider string          `json:"model_provider"`
	ForkedFromID  string          `json:"forked_from_id"`
	HistoryBase   json.RawMessage `json:"history_base"`
}

// historyElsewhere reports whether the file goes on from another one, which it
// names and copies nothing of: a fork, or a conversation taken back to an
// earlier point.
func (p sessionMetaPayload) historyElsewhere() bool { return !isNull(p.HistoryBase) }

// historyOfAnother reports whether the file it goes on from is of the thread
// this one was forked from, and not one of its own.
func (p sessionMetaPayload) historyOfAnother() bool {
	var base struct {
		ThreadID string `json:"thread_id"`
	}
	_ = json.Unmarshal(p.HistoryBase, &base)
	return p.historyElsewhere() && p.ForkedFromID != "" && base.ThreadID != p.thread()
}

// thread is the thread the metadata is of.
func (p sessionMetaPayload) thread() string { return firstNonEmpty(p.ID, p.SessionID) }

type turnContextPayload struct {
	ServiceTier json.RawMessage `json:"service_tier"`
	TurnID      string          `json:"turn_id"`
	Cwd         string          `json:"cwd"`
	Model       string          `json:"model"`
}

type eventPayload struct {
	Type           string          `json:"type"`
	ThreadID       string          `json:"thread_id"`
	TurnID         string          `json:"turn_id"`
	Info           json.RawMessage `json:"info"`
	RateLimits     json.RawMessage `json:"rate_limits"`
	StartedAt      int64           `json:"started_at"`
	CompletedAt    int64           `json:"completed_at"`
	ThreadSettings *threadSettings `json:"thread_settings"`
}

// threadSettings is the thread state newer Codex applies before a turn. It,
// not turn_context, carries the service tier there.
type threadSettings struct {
	Model       string          `json:"model"`
	ServiceTier json.RawMessage `json:"service_tier"`
}

// appliesTo reports whether settings recorded in a file belong to its owner;
// a fork can carry its parent's records.
func (p eventPayload) appliesTo(sessionID string) bool {
	return p.ThreadSettings != nil && (p.ThreadID == "" || sessionID == "" || p.ThreadID == sessionID)
}

// tierName is the service tier a record names; a missing or null value says
// nothing about the mode.
func tierName(raw json.RawMessage) string {
	var tier string
	if json.Unmarshal(raw, &tier) != nil {
		return ""
	}
	return strings.TrimSpace(tier)
}

type responseUsageRecord struct {
	ThreadID    string      `json:"thread_id"`
	TurnID      string      `json:"turn_id"`
	ResponseID  string      `json:"response_id"`
	Model       string      `json:"model"`
	Usage       tokenVector `json:"usage"`
	TurnUsage   tokenVector `json:"turn_token_usage"`
	ThreadUsage tokenVector `json:"thread_token_usage"`
}

// foreignTo reports whether the record names a thread other than the file's.
func (r *responseUsageRecord) foreignTo(sessionID string) bool {
	return r != nil && r.ThreadID != "" && sessionID != "" && r.ThreadID != sessionID
}

// inheritedBase is the thread counter a compacted record carries over.
func (r *responseUsageRecord) inheritedBase() (model.TokenUsage, bool) {
	if r == nil {
		return model.TokenUsage{}, false
	}
	base := r.ThreadUsage.usage()
	return base, base.Consistent() && !base.IsZero()
}

type compactedPayload struct {
	WindowNumber   int64                `json:"window_number"`
	Record         *responseUsageRecord `json:"latest_token_usage_record"`
	ResumeMetadata *struct {
		PreviousTurnSettings *struct {
			Model string `json:"model"`
		} `json:"previous_turn_settings"`
	} `json:"resume_metadata"`
}

func (p compactedPayload) previousModel() string {
	if p.ResumeMetadata == nil || p.ResumeMetadata.PreviousTurnSettings == nil {
		return ""
	}
	return p.ResumeMetadata.PreviousTurnSettings.Model
}

type tokenInfo struct {
	Total tokenVector `json:"total_token_usage"`
	Last  tokenVector `json:"last_token_usage"`
}

// oneRequest reports a snapshot whose counter holds only its last request.
func (i tokenInfo) oneRequest() bool { return i.Total.usage().Equal(i.Last.usage()) }

// countedInfo is a token_count's usage when it counts: a record with no usage
// or an empty one is a status line, not a request.
func countedInfo(raw json.RawMessage) (tokenInfo, bool, error) {
	var info tokenInfo
	if isNull(raw) {
		return info, false, nil
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return info, false, &recordError{err}
	}
	if info.Total.usage().IsZero() {
		return info, false, nil
	}
	if !info.Total.usage().NonNegative() {
		return info, false, &recordError{fmt.Errorf("invalid token vector")}
	}
	return info, true, nil
}

type tokenVector struct {
	Input           *int64 `json:"input_tokens"`
	CachedInput     *int64 `json:"cached_input_tokens"`
	CacheWriteInput *int64 `json:"cache_write_input_tokens"`
	Output          *int64 `json:"output_tokens"`
	ReasoningOutput *int64 `json:"reasoning_output_tokens"`
	Total           *int64 `json:"total_tokens"`
}

func (v tokenVector) usage() model.TokenUsage {
	return model.TokenUsage{
		Input:           int64Value(v.Input),
		CachedInput:     int64Value(v.CachedInput),
		CacheWriteInput: int64Value(v.CacheWriteInput),
		Output:          int64Value(v.Output),
		ReasoningOutput: int64Value(v.ReasoningOutput),
		Total:           int64Value(v.Total),
	}.Compatible()
}

func (v tokenVector) withMissingSubsets(previous model.TokenUsage) model.TokenUsage {
	current := v.usage()
	if v.CachedInput == nil {
		current.CachedInput = previous.CachedInput
	}
	if v.CacheWriteInput == nil {
		current.CacheWriteInput = previous.CacheWriteInput
	}
	if v.ReasoningOutput == nil {
		current.ReasoningOutput = previous.ReasoningOutput
	}
	return current
}

func int64Value(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}

// recordError is a fault of one record: the scan notes it and reads on.
type recordError struct{ error }

func isRecordError(err error) bool {
	var record *recordError
	return errors.As(err, &record)
}

// isNull reports a value that is missing or null.
func isNull(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || string(raw) == "null"
}

func parseTimestamp(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, errors.New("缺少 timestamp")
	}
	// The layout also takes fractions of a second.
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("無法解析 timestamp %q", value)
	}
	return parsed.UTC(), nil
}

// rawText names a session's source, given as text or as a structure.
func rawText(raw json.RawMessage) string {
	var text string
	if len(raw) == 0 || json.Unmarshal(raw, &text) == nil {
		return text
	}
	if kind := model.SourceKind(string(raw)); kind != "" {
		return kind
	}
	var value map[string]any
	if json.Unmarshal(raw, &value) == nil {
		for _, key := range []string{"type", "name", "source"} {
			if v, ok := value[key].(string); ok && v != "" {
				return v
			}
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
