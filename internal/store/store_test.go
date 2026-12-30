package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
)

func TestHourlyTimeseriesUsesInclusiveSinceAndExclusiveUntil(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	base := time.Date(2026, 8, 10, 10, 59, 59, 0, st.Location())
	events := []model.UsageEvent{
		{ID: "before", Timestamp: base, SessionID: "hourly", Usage: model.TokenUsage{Input: 7, Output: 3, Total: 10}},
		{ID: "start", Timestamp: base.Add(time.Second), SessionID: "hourly", Usage: model.TokenUsage{Input: 12, CachedInput: 4, Output: 8, ReasoningOutput: 3, Total: 20}},
		{ID: "inside", Timestamp: base.Add(time.Hour), SessionID: "hourly", Usage: model.TokenUsage{Input: 20, CachedInput: 5, Output: 10, ReasoningOutput: 2, Total: 30}},
		{ID: "until", Timestamp: base.Add(time.Hour + time.Second), SessionID: "hourly", Usage: model.TokenUsage{Input: 30, Output: 10, Total: 40}},
	}
	for _, event := range events {
		event.Provenance = model.ProvenanceSessionJSONL
		event.Confidence = model.ConfidenceExact
		if _, err := st.InsertEvent(ctx, event, event.ID+".jsonl"); err != nil {
			t.Fatal(err)
		}
	}

	since := time.Date(2026, 8, 10, 11, 0, 0, 0, st.Location())
	until := since.Add(time.Hour)
	filter := model.Filter{Since: since, Until: until}
	points, err := st.Timeseries(ctx, filter, "hour")
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 1 {
		t.Fatalf("expected one complete hour, got %#v", points)
	}
	point := points[0]
	if point.Date != "2026-08-10T11" {
		t.Fatalf("unexpected local-hour key %q", point.Date)
	}
	if point.Usage.Total != 50 || point.Usage.Input != 32 || point.Usage.Output != 18 ||
		point.Usage.CachedInput != 9 || point.Usage.ReasoningOutput != 5 {
		t.Fatalf("unexpected hourly usage: %#v", point.Usage)
	}

	summary, err := st.Summary(ctx, filter)
	if err != nil {
		t.Fatal(err)
	}
	if summary.GrandTotal != 50 {
		t.Fatalf("summary and hourly bucket drifted: %#v", summary)
	}
}

func TestReadPoolRemainsAvailableWhileWriterConnectionIsBusy(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.InsertEvent(ctx, model.UsageEvent{
		ID: "committed", Timestamp: time.Now(), Usage: model.TokenUsage{Input: 8, Output: 2, Total: 10},
		Provenance: model.ProvenanceSessionJSONL, Confidence: model.ConfidenceExact,
	}, "fixture.jsonl"); err != nil {
		t.Fatal(err)
	}
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=value WHERE key='machine'`); err != nil {
		t.Fatal(err)
	}
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	summary, err := st.Summary(readCtx, model.Filter{})
	if err != nil {
		t.Fatalf("read query waited behind writer: %v", err)
	}
	if summary.GrandTotal != 10 {
		t.Fatalf("unexpected committed view: %+v", summary)
	}
}

// addRequest prices events one by one, each by its own context.
func addRequest(b *pricing.Builder) func(model.UsageEvent) error {
	return func(event model.UsageEvent) error {
		return b.Add(event, event.Usage.Input > 272_000 && event.Usage.Input <= 922_000)
	}
}

func TestPricingAggregatesMatchRawEventsAndDimensions(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	base := time.Date(2026, 7, 30, 1, 0, 0, 0, time.UTC)
	events := []model.UsageEvent{
		{ID: "a", Timestamp: base, SessionID: "s1", Model: "gpt-5.4", Source: "desktop", ProjectPath: "/p1", Usage: model.TokenUsage{Input: 80, CachedInput: 20, Output: 20, ReasoningOutput: 5, Total: 100}},
		{ID: "b", Timestamp: base.Add(time.Hour), SessionID: "s2", Model: "gpt-5.4", Source: "cli", ProjectPath: "/p2", Usage: model.TokenUsage{Input: 40, CachedInput: 10, Output: 10, Total: 50}},
		{ID: "missing", Timestamp: base.Add(time.Hour), SessionID: "s3", Model: "gpt-5.4", Source: "desktop", ProjectPath: "/p1", Usage: model.TokenUsage{Total: 12}},
		{ID: "zero-total", Timestamp: base.Add(time.Hour), SessionID: "s3", Model: "gpt-5.4", Source: "desktop", ProjectPath: "/p1", Usage: model.TokenUsage{Input: 3, Output: 2}},
		{ID: "invalid", Timestamp: base.Add(25 * time.Hour), SessionID: "s3", Model: "gpt-5.4", Source: "desktop", ProjectPath: "/p1", Usage: model.TokenUsage{Input: 8, CachedInput: 9, Output: 4, Total: 12}},
		{ID: "internal", Timestamp: base.Add(24 * time.Hour), SessionID: "s4", Model: "internal", Source: "desktop", ProjectPath: "/p1", Usage: model.TokenUsage{Input: 8, Output: 2, Total: 10}},
		// Requests with a long context cost more, whatever else is added up with
		// them; one above what a request can hold is a sum and does not.
		{ID: "short", Timestamp: base, SessionID: "s1", Model: "gpt-5.4", Usage: model.TokenUsage{Input: 272_000, Output: 10, Total: 272_010}},
		{ID: "long", Timestamp: base, SessionID: "s1", Model: "gpt-5.4", Usage: model.TokenUsage{Input: 272_001, CachedInput: 272_000, Output: 10, Total: 272_011}},
		{ID: "longest", Timestamp: base, SessionID: "s1", Model: "gpt-5.4", Usage: model.TokenUsage{Input: 922_000, Output: 10, Total: 922_010}},
		{ID: "several", Timestamp: base, SessionID: "s1", Model: "gpt-5.4", Usage: model.TokenUsage{Input: 922_001, Output: 10, Total: 922_011}},
		// Individually invalid totals whose opposite errors cancel after SUM. They
		// must remain separate or aggregate pricing would incorrectly accept both.
		{ID: "mismatch-high", Timestamp: base.Add(2 * time.Hour), SessionID: "s5", Model: "gpt-5.4", Source: "desktop", ProjectPath: "/p1", Usage: model.TokenUsage{Input: 10, Total: 12}},
		{ID: "mismatch-low", Timestamp: base.Add(3 * time.Hour), SessionID: "s5", Model: "gpt-5.4", Source: "desktop", ProjectPath: "/p1", Usage: model.TokenUsage{Input: 10, Total: 8}},
	}
	for _, event := range events {
		event.Provenance = model.ProvenanceSessionJSONL
		event.Confidence = model.ConfidenceExact
		if _, err := st.InsertEvent(ctx, event, event.ID+".jsonl"); err != nil {
			t.Fatal(err)
		}
	}
	raw := pricing.NewBuilder(nil, time.Local)
	if err := st.WalkEvents(ctx, model.Filter{}, addRequest(raw)); err != nil {
		t.Fatal(err)
	}
	aggregated := pricing.NewBuilder(nil, time.Local)
	if err := st.WalkPricingAggregates(ctx, model.Filter{}, aggregated.Add); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(raw.Report(), aggregated.Report()) {
		t.Fatalf("aggregate pricing drifted\nraw=%#v\naggregated=%#v", raw.Report(), aggregated.Report())
	}
	rawSessions := map[string]*pricing.Builder{}
	for _, sessionID := range []string{"s1", "s2", "s3", "s4", "s5"} {
		rawSessions[sessionID] = pricing.NewBuilder(nil, time.Local)
	}
	if err := st.WalkEvents(ctx, model.Filter{}, func(event model.UsageEvent) error {
		return addRequest(rawSessions[event.SessionID])(event)
	}); err != nil {
		t.Fatal(err)
	}
	aggregatedSessions := map[string]*pricing.Builder{}
	for sessionID := range rawSessions {
		aggregatedSessions[sessionID] = pricing.NewBuilder(nil, time.Local)
	}
	if err := st.WalkSessionPricingAggregates(ctx, model.Filter{}, []string{"s1", "s2", "s3", "s4", "s5"}, func(event model.UsageEvent, long bool) error {
		return aggregatedSessions[event.SessionID].Add(event, long)
	}); err != nil {
		t.Fatal(err)
	}
	for sessionID, rawBuilder := range rawSessions {
		if !reflect.DeepEqual(rawBuilder.Report().Summary, aggregatedSessions[sessionID].Report().Summary) {
			t.Fatalf("session %s pricing drifted\nraw=%#v\naggregated=%#v", sessionID, rawBuilder.Report().Summary, aggregatedSessions[sessionID].Report().Summary)
		}
	}
	dimensions, err := st.Dimensions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dimensions.Models, []string{"gpt-5.4", "internal"}) ||
		!reflect.DeepEqual(dimensions.Sources, []string{"cli", "desktop"}) ||
		!reflect.DeepEqual(dimensions.Projects, []string{"/p1", "/p2"}) {
		t.Fatalf("unexpected dimensions: %#v", dimensions)
	}
	sessions, err := st.Sessions(ctx, model.Filter{Search: "p2"})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].SessionID != "s2" {
		t.Fatalf("session search mismatch: %#v", sessions)
	}
}

func TestWalkEventsUsesStableOrderAndPropagatesCallbackErrors(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	at := time.Date(2026, 8, 10, 1, 2, 3, 0, time.UTC)
	for _, event := range []model.UsageEvent{
		{ID: "b", Timestamp: at, ObservedAt: at, Model: "gpt-5.4"},
		{ID: "a", Timestamp: at, ObservedAt: at, Model: "gpt-5.4"},
		{ID: "ignored", Timestamp: at.Add(time.Hour), ObservedAt: at.Add(time.Hour), Model: "internal"},
		{ID: "c", Timestamp: at, ObservedAt: at, Model: "gpt-5.4"},
	} {
		event.Provenance = model.ProvenanceSessionJSONL
		event.Confidence = model.ConfidenceExact
		event.Usage = model.TokenUsage{Input: 8, Output: 2, Total: 10}
		if _, err := st.InsertEvent(ctx, event, event.ID+".jsonl"); err != nil {
			t.Fatal(err)
		}
	}
	var ids []string
	if err := st.WalkEvents(ctx, model.Filter{Model: "gpt-5.4"}, func(event model.UsageEvent) error {
		ids = append(ids, event.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ids, []string{"c", "b", "a"}) {
		t.Fatalf("unstable event order: %v", ids)
	}
	sentinel := errors.New("stop export")
	if err := st.WalkEvents(ctx, model.Filter{}, func(model.UsageEvent) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("callback error was not propagated: %v", err)
	}
}

func TestSessionMetadataAdvancesRevisionOnlyWhenChanged(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	info := model.SessionInfo{SessionID: "session", Title: "before", UpdatedAt: time.Unix(10, 0)}
	before := st.Revision()
	if err := st.UpsertSession(ctx, info); err != nil {
		t.Fatal(err)
	}
	afterInsert := st.Revision()
	if afterInsert <= before {
		t.Fatalf("session insert did not advance revision: before=%d after=%d", before, afterInsert)
	}
	if err := st.UpsertSession(ctx, info); err != nil {
		t.Fatal(err)
	}
	if got := st.Revision(); got != afterInsert {
		t.Fatalf("no-op session upsert advanced revision: before=%d after=%d", afterInsert, got)
	}
	info.Title = "after"
	if err := st.UpsertSession(ctx, info); err != nil {
		t.Fatal(err)
	}
	if got := st.Revision(); got <= afterInsert {
		t.Fatalf("session metadata update did not advance revision: before=%d after=%d", afterInsert, got)
	}
}

func TestWarningsAreGroupedByKindAndPath(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, detail := range []string{"第一次", "第二次", "第三次"} {
		if err := st.AddWarning(ctx, "jsonl_record", "same.jsonl", detail); err != nil {
			t.Fatal(err)
		}
	}
	warnings, err := st.Warnings(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || warnings[0].Occurrences != 3 || warnings[0].Detail != "第三次" {
		t.Fatalf("warning grouping mismatch: %+v", warnings)
	}
	status, err := st.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.WarningCount != 1 {
		t.Fatalf("unexpected status: %+v", status)
	}
}

func TestCanonicalViewsUseOnlyJSONL(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	at := time.Date(2026, 7, 30, 10, 0, 0, 0, time.UTC)
	for _, event := range []model.UsageEvent{
		{ID: "json", Timestamp: at, SessionID: "session", Usage: model.TokenUsage{Input: 80, Output: 20, Total: 100}, Provenance: model.ProvenanceSessionJSONL, Confidence: model.ConfidenceExact},
		{ID: "other", Timestamp: at, Usage: model.TokenUsage{Input: 120, Output: 30, Total: 150}, Provenance: "other", Confidence: model.ConfidenceExact},
		{ID: "another", Usage: model.TokenUsage{Total: 90}, Provenance: "another", Confidence: model.ConfidenceExact},
	} {
		if _, err := st.InsertEvent(ctx, event, event.ID); err != nil {
			t.Fatal(err)
		}
	}
	summary, err := st.Summary(ctx, model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if summary.Usage.Total != 100 || summary.GrandTotal != 100 {
		t.Fatalf("non-JSONL provenance affected totals: %+v", summary)
	}
}

func TestTimeseriesKeepsIngestionLocalDateAfterTimezoneChange(t *testing.T) {
	t.Setenv("TOKEN_USAGE_TIMEZONE", "Asia/Shanghai")
	previousLocal := time.Local
	time.Local = time.FixedZone("UTC+8", 8*60*60)
	t.Cleanup(func() { time.Local = previousLocal })
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	at := time.Date(2026, 7, 30, 16, 1, 0, 0, time.UTC)
	if _, err := st.InsertEvent(ctx, model.UsageEvent{
		ID: "event", Timestamp: at, Usage: model.TokenUsage{Input: 8, Output: 2, Total: 10},
		Provenance: model.ProvenanceSessionJSONL, Confidence: model.ConfidenceExact,
	}, "fixture.jsonl"); err != nil {
		t.Fatal(err)
	}
	time.Local = time.FixedZone("UTC-7", -7*60*60)
	points, err := st.Timeseries(ctx, model.Filter{SinceDate: "2026-07-31", UntilDate: "2026-08-01"}, "day")
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 1 || points[0].Date != "2026-07-31" || points[0].Usage.Total != 10 {
		t.Fatalf("stored local day drifted with query timezone: %+v", points)
	}
}

// A rebuild derives everything from the sources again, so it leaves no row of
// any table but the settings in meta, whatever tables later versions add.
func TestResetHistoricalEmptiesEveryDerivedTable(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tables := func() []string {
		rows, err := st.db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT IN ('meta','sqlite_sequence') ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			out = append(out, name)
		}
		return out
	}
	for _, table := range tables() {
		rows, err := st.db.Query(`SELECT name,type FROM pragma_table_info(?)`, table)
		if err != nil {
			t.Fatal(err)
		}
		var columns, marks []string
		var values []any
		for rows.Next() {
			var name, kind string
			if err := rows.Scan(&name, &kind); err != nil {
				t.Fatal(err)
			}
			columns, marks = append(columns, name), append(marks, "?")
			if strings.Contains(strings.ToUpper(kind), "INT") {
				values = append(values, 1)
			} else {
				values = append(values, "x")
			}
		}
		rows.Close()
		if _, err := st.db.Exec(`INSERT INTO `+table+`(`+strings.Join(columns, ",")+`) VALUES(`+strings.Join(marks, ",")+`)`, values...); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
	}
	if err := st.ResetHistorical(ctx); err != nil {
		t.Fatal(err)
	}
	for _, table := range tables() {
		// The hours keep counting changes, so no total counted before the
		// rebuild passes for one of after it.
		if table == "usage_hours" {
			continue
		}
		var n int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s keeps %d rows after a rebuild (%v)", table, n, err)
		}
	}
	for _, key := range []string{"machine", "accounting_timezone", "schema_version", "mode_backfill_version", "provider_backfill_version"} {
		var value string
		if err := st.db.QueryRow(`SELECT value FROM meta WHERE key=?`, key).Scan(&value); err != nil || value == "" {
			t.Errorf("meta %s lost: %v", key, err)
		}
	}
}

// The pages load again when a warning appears, changes or goes, not each time
// the same one is met.
func TestWarningsMoveTheRevisionOnlyWhenTheyChange(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	for _, step := range []struct {
		name  string
		do    func() error
		moves bool
	}{
		{"new", func() error { return st.AddWarning(ctx, "rollout_truncated", "a", "cut") }, true},
		{"met again", func() error { return st.AddWarning(ctx, "rollout_truncated", "a", "cut") }, false},
		{"another detail", func() error { return st.AddWarning(ctx, "rollout_truncated", "a", "cut more") }, true},
		{"resolved", func() error { return st.ClearResolvedFileWarnings(ctx, "a") }, true},
		{"nothing to resolve", func() error { return st.ClearResolvedFileWarnings(ctx, "a") }, false},
	} {
		before, err := st.DataRevision(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := step.do(); err != nil {
			t.Fatal(err)
		}
		if after, err := st.DataRevision(ctx); err != nil || (after != before) != step.moves {
			t.Fatalf("%s: revision %d to %d, %v", step.name, before, after, err)
		}
	}
}

// Usage is told under the name its conversation has now. One no session is
// known of keeps the name it was counted with.
func TestUsageIsToldUnderTheNameOfItsConversation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	want := map[string]string{"named": "now", "renamed": "now", "unnamed": "then", "gone": "then"}
	for id, title := range map[string]string{"named": "", "renamed": "then", "unnamed": "then", "gone": "then"} {
		if _, err := st.InsertEvent(ctx, model.UsageEvent{ID: id, SessionID: id, ThreadTitle: title, Timestamp: time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC),
			Usage: model.TokenUsage{Input: 10, Total: 10}, Provenance: model.ProvenanceSessionJSONL, Confidence: model.ConfidenceExact}, id+".jsonl"); err != nil {
			t.Fatal(err)
		}
	}
	for id, title := range map[string]string{"named": "now", "renamed": "now", "unnamed": ""} {
		if err := st.UpsertSession(ctx, model.SessionInfo{SessionID: id, Title: title}); err != nil {
			t.Fatal(err)
		}
	}
	names := map[string]string{}
	if err := st.WalkEvents(ctx, model.Filter{}, func(event model.UsageEvent) error {
		names[event.ID] = event.ThreadTitle
		return nil
	}); err != nil || !reflect.DeepEqual(names, want) {
		t.Errorf("events are named %v, %v", names, err)
	}
	// Only what counts gives a name.
	if _, err := st.InsertEvent(ctx, model.UsageEvent{ID: "other", SessionID: "gone", ThreadTitle: "zzz", Timestamp: time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC),
		Usage: model.TokenUsage{Input: 10, Total: 10}, Provenance: "other", Confidence: model.ConfidenceExact}, "other.jsonl"); err != nil {
		t.Fatal(err)
	}
	items, err := st.Breakdown(ctx, model.Filter{}, "thread")
	if err != nil || len(items) != 2 || items[0].Key != "now" || items[0].Usage.Total != 20 || items[1].Key != "then" || items[1].Usage.Total != 20 {
		t.Errorf("breakdown = %+v, %v", items, err)
	}
}
