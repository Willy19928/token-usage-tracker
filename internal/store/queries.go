package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
	"tokenusage/internal/sqlitedb"
)

type Status struct {
	Machine            model.Machine `json:"machine"`
	LastScan           *time.Time    `json:"last_scan,omitempty"`
	EventCount         int64         `json:"event_count"`
	SessionCount       int64         `json:"session_count"`
	WarningCount       int64         `json:"warning_count"`
	AccountingTimezone string        `json:"accounting_timezone"`
	CodexHomes         []HomeStatus  `json:"codex_homes"`
}

type HomeStatus struct {
	Path         string     `json:"path"`
	LastScan     *time.Time `json:"last_scan,omitempty"`
	StateDB      string     `json:"state_db,omitempty"`
	FilesScanned int64      `json:"files_scanned"`
	Warning      string     `json:"warning,omitempty"`
}

// Status describes the ledger and the last scan of each home.
func (s *Store) Status(ctx context.Context) (Status, error) {
	out := Status{Machine: s.machine, AccountingTimezone: s.Location().String()}
	reader := s.reader()
	var scanned time.Time
	if err := reader.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM usage_events),(SELECT COUNT(*) FROM sessions),
		(SELECT COUNT(*) FROM warnings),(SELECT COALESCE(MAX(last_scan),0) FROM scan_state)`).Scan(
		&out.EventCount, &out.SessionCount, &out.WarningCount, sqlitedb.Unix(&scanned)); err != nil {
		return out, err
	}
	out.LastScan = scanTime(scanned)
	var err error
	out.CodexHomes, err = sqlitedb.Collect(ctx, reader, func(rows *sql.Rows, item *HomeStatus) error {
		var last time.Time
		err := rows.Scan(&item.Path, sqlitedb.Unix(&last), &item.StateDB, &item.FilesScanned, &item.Warning)
		item.LastScan = scanTime(last)
		return err
	}, `SELECT codex_home,last_scan,state_db,files_scanned,warning FROM scan_state ORDER BY codex_home`)
	return out, err
}

// scanTime is nil when there was no scan yet.
func scanTime(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}

type SessionRow struct {
	Modes model.ModeUsage `json:"modes"`
	model.SessionInfo
	Usage      model.TokenUsage `json:"usage"`
	EventCount int64            `json:"event_count"`
	Confidence string           `json:"confidence,omitempty"`
	LastUsage  time.Time        `json:"last_usage,omitempty"`
}

type DimensionValues struct {
	Models   []string `json:"models"`
	Sources  []string `json:"sources"`
	Projects []string `json:"projects"`
}

// Summary adds up the events the filter selects.
func (s *Store) Summary(ctx context.Context, filter model.Filter) (model.Summary, error) {
	where, args := canonicalWhere(filter)
	var out model.Summary
	err := s.reader().QueryRowContext(ctx, `SELECT `+tokenSumSQL+`,COUNT(*),COUNT(DISTINCT NULLIF(e.session_id,'')),
		COALESCE(MIN(NULLIF(e.usage_at,0)),0),COALESCE(MAX(e.usage_at),0),
		EXISTS(SELECT 1 FROM warnings),`+modeSumSQL+` FROM usage_events e WHERE `+where, args...).Scan(
		row(tokenDest(&out.Usage), &out.EventCount, &out.SessionCount, sqlitedb.Unix(&out.FirstEvent), sqlitedb.Unix(&out.LastEvent), &out.CoverageIncomplete, modeDest(&out.Modes))...)
	if err != nil {
		return out, err
	}
	out.GrandTotal = out.Usage.Total
	out.Modes.Complete(out.Usage)
	return out, nil
}

// Timeseries adds up the events of each day, or of each hour.
func (s *Store) Timeseries(ctx context.Context, filter model.Filter, bucket string) ([]model.Point, error) {
	where, args := canonicalWhere(filter)
	column := "e.local_date"
	if bucket == "hour" {
		column = "e.hour_start"
	}
	return sqlitedb.Collect(ctx, s.reader(), func(rows *sql.Rows, point *model.Point) error {
		if err := rows.Scan(row(&point.Date, tokenDest(&point.Usage), modeDest(&point.Modes))...); err != nil {
			return err
		}
		if bucket == "hour" {
			unix, _ := strconv.ParseInt(point.Date, 10, 64)
			point.Time = time.Unix(unix, 0).UTC()
			point.Date = point.Time.In(s.Location()).Format("2006-01-02T15")
		} else {
			point.Time, _ = time.Parse("2006-01-02", point.Date)
		}
		point.Modes.Complete(point.Usage)
		return nil
	}, `SELECT `+column+`,`+tokenSumSQL+`,`+modeSumSQL+`
		FROM usage_events e WHERE `+where+` AND e.usage_at>0 AND `+column+`<>''
		GROUP BY `+column+` ORDER BY `+column, args...)
}

var dimensionColumns = map[string]string{
	"model":      "e.model",
	"source":     "e.source",
	"agent_type": "e.agent_type",
	"project":    "e.project_path",
	"thread":     "e.session_id", // whose names Breakdown looks up
	"confidence": "e.confidence",
	"provenance": "e.provenance",
}

// CheckDimension says whether usage can be broken down by a dimension.
func CheckDimension(dimension string) error {
	if dimensionColumns[dimension] == "" {
		return fmt.Errorf("不支援的分解維度 %q", dimension)
	}
	return nil
}

// Breakdown adds up the events by the values of one dimension, the largest
// first.
func (s *Store) Breakdown(ctx context.Context, filter model.Filter, dimension string) ([]model.BreakdownItem, error) {
	if err := CheckDimension(dimension); err != nil {
		return nil, err
	}
	column := dimensionColumns[dimension]
	where, args := canonicalWhere(filter)
	items, err := sqlitedb.Collect(ctx, s.reader(), func(rows *sql.Rows, item *model.BreakdownItem) error {
		err := rows.Scan(row(&item.Key, tokenDest(&item.Usage), &item.Events, &item.Sessions, modeDest(&item.Modes))...)
		item.Modes.Complete(item.Usage)
		return err
	}, `SELECT COALESCE(NULLIF(`+column+`,''),'`+model.Unknown+`') AS item,`+tokenSumSQL+`,COUNT(*),COUNT(DISTINCT NULLIF(e.session_id,'')),`+modeSumSQL+`
		FROM usage_events e WHERE `+where+` GROUP BY item ORDER BY SUM(e.total_tokens) DESC,item`, args...)
	if err != nil || dimension != "thread" {
		return items, err
	}
	return s.byName(ctx, items)
}

// byName adds up what was used by conversations of the same name: the one a
// conversation has now, or had when it was counted if it has none.
func (s *Store) byName(ctx context.Context, sessions []model.BreakdownItem) ([]model.BreakdownItem, error) {
	names := map[string]string{}
	read := func(rows *sql.Rows) error {
		var id, name string
		err := rows.Scan(&id, &name)
		names[id] = name
		return err
	}
	if err := sqlitedb.Each(ctx, s.reader(), read, `SELECT session_id,title FROM sessions WHERE title<>''`); err != nil {
		return nil, err
	}
	var unnamed []string
	for _, session := range sessions {
		if names[session.Key] == "" {
			unnamed = append(unnamed, session.Key)
		}
	}
	if len(unnamed) > 0 {
		ids, err := json.Marshal(unnamed)
		if err != nil {
			return nil, err
		}
		if err := sqlitedb.Each(ctx, s.reader(), read, `SELECT session_id,MAX(thread_title) FROM usage_events
			WHERE provenance=? AND session_id IN (SELECT value FROM json_each(?)) GROUP BY session_id`, model.ProvenanceSessionJSONL, string(ids)); err != nil {
			return nil, err
		}
	}
	items := []model.BreakdownItem{}
	place := map[string]int{}
	for _, session := range sessions {
		name := cmp.Or(names[session.Key], model.Unknown)
		i, found := place[name]
		if !found {
			i = len(items)
			place[name] = i
			items = append(items, model.BreakdownItem{Key: name})
		}
		item := &items[i]
		item.Usage, item.Modes = item.Usage.Add(session.Usage), item.Modes.Plus(session.Modes)
		item.Events, item.Sessions = item.Events+session.Events, item.Sessions+session.Sessions
	}
	slices.SortFunc(items, func(a, b model.BreakdownItem) int {
		return cmp.Or(cmp.Compare(b.Usage.Total, a.Usage.Total), cmp.Compare(a.Key, b.Key))
	})
	return items, nil
}

// Dimensions returns only distinct filter values. The dashboard uses this
// lightweight query lazily instead of running three full token breakdowns at
// startup merely to populate select controls.
func (s *Store) Dimensions(ctx context.Context) (DimensionValues, error) {
	var out DimensionValues
	for column, values := range map[string]*[]string{"model": &out.Models, "source": &out.Sources, "project_path": &out.Projects} {
		var err error
		*values, err = sqlitedb.Collect(ctx, s.reader(), func(rows *sql.Rows, value *string) error { return rows.Scan(value) },
			`SELECT `+column+` FROM usage_events WHERE provenance=? AND `+column+`<>''
			GROUP BY `+column+` ORDER BY `+column+` COLLATE NOCASE LIMIT 500`, model.ProvenanceSessionJSONL)
		if err != nil {
			return DimensionValues{}, err
		}
	}
	return out, nil
}

// Sessions adds up the events of each session, those last used first.
func (s *Store) Sessions(ctx context.Context, filter model.Filter) ([]SessionRow, error) {
	where, args := canonicalWhere(filter)
	return sqlitedb.Collect(ctx, s.reader(), func(rows *sql.Rows, item *SessionRow) error {
		err := rows.Scan(row(&item.SessionID, &item.RolloutPath, &item.CodexHome,
			&item.Title, &item.ProjectPath, &item.Model, &item.Source,
			&item.ThreadSource, &item.AgentType, &item.CLIValue, &item.TokensUsed,
			sqlitedb.Unix(&item.CreatedAt), sqlitedb.Unix(&item.UpdatedAt), &item.Archived, tokenDest(&item.Usage), &item.EventCount,
			&item.Confidence, sqlitedb.Unix(&item.LastUsage), modeDest(&item.Modes))...)
		item.Modes.Complete(item.Usage)
		return err
	}, sessionRowsSQL(where), args...)
}

// sessionRowsSQL adds the events up first and joins what is known of each
// session after, once per session.
func sessionRowsSQL(where string) string {
	totals := append(slices.Clone(tokenColumns), "event_count", "confidence", "last_usage")
	for _, part := range modeParts {
		for _, column := range tokenColumns {
			totals = append(totals, part.name+"_"+column)
		}
	}
	return `WITH totals(session_id,codex_home,title,project_path,model,source,agent_type,` + strings.Join(totals, ",") + `) AS (
		SELECT e.session_id,MAX(e.codex_home),MAX(e.thread_title),MAX(e.project_path),MAX(e.model),MAX(e.source),MAX(e.agent_type),
			` + tokenSumSQL + `,COUNT(*),
			CASE WHEN MAX(e.confidence='gap_fallback')=1 THEN 'gap_fallback' ELSE MAX(e.confidence) END,
			MAX(e.usage_at),` + modeSumSQL + `
		FROM usage_events e WHERE ` + where + ` GROUP BY e.session_id
	) SELECT COALESCE(NULLIF(a.session_id,''),'jsonl-unknown'),
		COALESCE(s.rollout_path,''),COALESCE(NULLIF(s.codex_home,''),a.codex_home,''),
		COALESCE(NULLIF(s.title,''),a.title,''),COALESCE(NULLIF(s.project_path,''),a.project_path,''),
		COALESCE(NULLIF(s.model,''),a.model,''),COALESCE(NULLIF(s.source,''),a.source,''),
		COALESCE(s.thread_source,''),COALESCE(NULLIF(s.agent_type,''),a.agent_type,'main'),
		COALESCE(s.cli_version,''),COALESCE(s.tokens_used,0),COALESCE(s.created_at,0),COALESCE(s.updated_at,0),COALESCE(s.archived,0),
		a.` + strings.Join(totals, ",a.") + `
	FROM totals a LEFT JOIN sessions s ON s.session_id=a.session_id ORDER BY a.last_usage DESC,a.session_id`
}

// WalkSessionPricingAggregates emits the pricing view for a bounded set of
// sessions in one query. It preserves model boundaries so sessions that switch
// models receive the same estimate as their underlying events.
func (s *Store) WalkSessionPricingAggregates(ctx context.Context, filter model.Filter, sessionIDs []string, fn func(event model.UsageEvent, long bool) error) error {
	if len(sessionIDs) == 0 {
		return nil
	}
	if len(sessionIDs) > 500 {
		return fmt.Errorf("Session 費用估算最多支援 500 項")
	}
	where, args := canonicalWhere(filter)
	for _, id := range sessionIDs {
		if id == "jsonl-unknown" {
			id = ""
		}
		args = append(args, id)
	}
	where += " AND e.session_id IN (?" + strings.Repeat(",?", len(sessionIDs)-1) + ")"
	return s.walkPricing(ctx, "COALESCE(NULLIF(e.session_id,''),'jsonl-unknown')",
		func(event *model.UsageEvent) any { return &event.SessionID }, where, args, fn)
}

// WalkPricingAggregates emits one aggregate per local day and model.
func (s *Store) WalkPricingAggregates(ctx context.Context, filter model.Filter, fn func(event model.UsageEvent, long bool) error) error {
	where, args := canonicalWhere(filter)
	return s.walkPricing(ctx, "e.local_date",
		func(event *model.UsageEvent) any { return &event.LocalDate }, where, args, fn)
}

// Whether the counts of an event fit together, how its price is found: by its
// categories, or not at all with only a total or without one, and whether it is
// a request with a long context.
var (
	pricingValidSQL = `(e.input_tokens>=0 AND e.cached_input_tokens>=0 AND e.cache_write_input_tokens>=0
		AND e.output_tokens>=0 AND e.reasoning_output_tokens>=0 AND e.total_tokens>=0
		AND e.cached_input_tokens+e.cache_write_input_tokens<=e.input_tokens
		AND e.reasoning_output_tokens<=e.output_tokens
		AND (e.total_tokens=0 OR e.input_tokens+e.output_tokens=0
			OR e.total_tokens=e.input_tokens+e.output_tokens))`
	pricingClassSQL = `CASE
		WHEN e.input_tokens=0 AND e.output_tokens=0 AND e.total_tokens>0 THEN 1
		WHEN e.total_tokens=0 AND e.input_tokens+e.output_tokens>0 THEN 2
		ELSE 0 END`
	longContextSQL = fmt.Sprintf(`(e.input_tokens>%d AND e.input_tokens<=%d)`, pricing.LongContextOver, pricing.MaxRequestInput)
)

// walkPricing adds events up by a key and their model as far as that prices
// them the same as one by one: sped up events stay apart, since fractional
// multipliers round per event, and so do those whose counts do not fit
// together, which pricing reports. fn is told whether they had a long context.
func (s *Store) walkPricing(ctx context.Context, key string, keyDest func(*model.UsageEvent) any, where string, args []any, fn func(event model.UsageEvent, long bool) error) error {
	return sqlitedb.Each(ctx, s.reader(), func(rows *sql.Rows) error {
		var event model.UsageEvent
		var long bool
		if err := rows.Scan(row(keyDest(&event), &event.Model, &event.ServiceMode.ServiceMode, sqlitedb.Unix(&event.Timestamp), &long, tokenDest(&event.Usage))...); err != nil {
			return err
		}
		return fn(event, long)
	}, `SELECT `+key+`,e.model,e.service_mode,COALESCE(MIN(NULLIF(e.usage_at,0)),0),`+longContextSQL+` AS long_context,`+tokenSumSQL+`
		FROM usage_events e WHERE `+where+`
		GROUP BY `+key+`,e.model,e.service_mode,long_context,`+pricingClassSQL+`,
			CASE WHEN `+acceleratedSQL+` OR NOT `+pricingValidSQL+` THEN e.id ELSE '' END`, args...)
}

// WalkEvents traverses the canonical export view in one stable SQLite read
// snapshot, newest first. A total ordering avoids duplicate or skipped rows
// when timestamps are equal, while avoiding the repeated work of OFFSET
// pagination.
func (s *Store) WalkEvents(ctx context.Context, filter model.Filter, fn func(model.UsageEvent) error) error {
	where, args := canonicalWhere(filter)
	return sqlitedb.Each(ctx, s.reader(), func(rows *sql.Rows) error {
		var item model.UsageEvent
		if err := rows.Scan(row(&item.ID, sqlitedb.Unix(&item.Timestamp), &item.LocalDate, &item.LocalHour, sqlitedb.Unix(&item.ObservedAt), &item.MachineID,
			&item.SessionID, &item.TurnID, &item.Model, &item.Source, &item.AgentType, &item.ProjectPath, &item.ThreadTitle,
			tokenDest(&item.Usage), &item.Provenance, &item.Confidence, &item.CodexHome,
			&item.ServiceMode.ServiceMode, &item.ServiceTier, &item.ModeSource)...); err != nil {
			return err
		}
		item.ServiceMode = item.ServiceMode.Normalized()
		return fn(item)
	}, `SELECT e.id,e.usage_at,e.local_date,e.local_hour,e.observed_at,e.machine_id,
		e.session_id,e.turn_id,e.model,e.source,e.agent_type,e.project_path,
		COALESCE(NULLIF((SELECT title FROM sessions WHERE session_id=e.session_id),''),e.thread_title),
		`+tokenSQL+`,e.provenance,e.confidence,e.codex_home,e.service_mode,e.service_tier,e.mode_source
		FROM usage_events e WHERE `+where+` ORDER BY e.usage_at DESC,e.observed_at DESC,e.id DESC`, args...)
}

// nextSecond is the first whole second that is not before a time. Usage is kept
// to the second, and what a time within one splits counts as before it.
func nextSecond(t time.Time) int64 {
	if t.Nanosecond() > 0 {
		return t.Unix() + 1
	}
	return t.Unix()
}

// canonicalWhere filters usage_events aliased as e.
func canonicalWhere(filter model.Filter) (string, []any) {
	parts := []string{"e.provenance='session_jsonl'"}
	var args []any
	add := func(predicate string, values ...any) {
		parts = append(parts, predicate)
		args = append(args, values...)
	}
	if !filter.Since.IsZero() || !filter.Until.IsZero() {
		// Zero is the sentinel for missing timestamps, not usage at the Unix
		// epoch. Such records cannot be attributed to a requested time range.
		add("e.usage_at<>0")
	}
	if filter.SinceDate != "" {
		add("e.local_date>=?", filter.SinceDate)
	} else if !filter.Since.IsZero() {
		add("e.usage_at>=?", nextSecond(filter.Since))
	}
	if filter.UntilDate != "" {
		add("e.local_date<?", filter.UntilDate)
	} else if !filter.Until.IsZero() {
		add("e.usage_at<?", nextSecond(filter.Until))
	}
	for _, field := range []struct{ column, value string }{
		{"model", filter.Model}, {"source", filter.Source}, {"agent_type", filter.AgentType},
		{"project_path", fspath.Project(filter.Project)}, {"session_id", filter.SessionID}, {"confidence", filter.Confidence},
	} {
		if field.value != "" {
			add("e."+field.column+"=?", field.value)
		}
	}
	switch filter.Mode {
	case "regular":
		add("NOT " + acceleratedSQL)
	case "fast":
		add(acceleratedSQL)
	case "fast_only":
		add("e.service_mode='fast'")
	case "ultrafast":
		add("e.service_mode='ultrafast'")
	case "unknown":
		add("e.service_mode='unknown'")
	}
	switch filter.Billing {
	case "subscription":
		add(billedByAPI + "=0")
	case "api":
		add(billedByAPI + "=1")
	}
	if filter.CodexHome != "" {
		add("tu_home_key(e.codex_home)=?", fspath.Key(filter.CodexHome))
	}
	if filter.Search != "" {
		// Search identifies sessions; the active date/model/mode filters select
		// all their usage. The same predicate is used by totals, pricing and
		// exports.
		matches := func(columns ...string) string {
			for range columns {
				args = append(args, likePattern(filter.Search))
			}
			return "(" + strings.Join(columns, " LIKE ? ESCAPE '~' OR ") + " LIKE ? ESCAPE '~')"
		}
		add(`e.session_id IN (SELECT session_id FROM sessions WHERE ` + matches("session_id", "title", "project_path", "model", "source") + `
			UNION SELECT session_id FROM usage_events WHERE provenance='session_jsonl' AND ` +
			matches("session_id", "thread_title", "project_path", "model", "source") + `)`)
	}
	return strings.Join(parts, " AND "), args
}

// UsageRevision changes whenever the usage recorded in the hours of
// [since, until) does.
func (s *Store) UsageRevision(ctx context.Context, since, until time.Time) (uint64, error) {
	var revision uint64
	err := s.reader().QueryRowContext(ctx, `SELECT COALESCE(SUM(revision),0) FROM usage_hours WHERE hour BETWEEN ? AND ?`,
		since.Unix()/3600, until.Unix()/3600).Scan(&revision)
	return revision, err
}
