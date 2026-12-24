package usage

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// applyThreadTier records the thread's applied service tier as the one its turn
// had last. Each request keeps the tier in effect at its own record
// (recordMode); the turn's tier reaches only requests read with none, and an
// explicit turn_context tier outranks both.
func (s *Scanner) applyThreadTier(ctx context.Context, home string, cursor *store.FileCursor, turn string, at time.Time) error {
	if cursor.ServiceTier == "" || turn == "" || cursor.SessionID == "" {
		return nil
	}
	key := turn + "\x00" + cursor.ServiceTier
	if s.lastTurnMode == key {
		return nil
	}
	if err := s.Store.PutTurnModes(ctx, []store.TurnMode{{Home: home, SessionID: cursor.SessionID, TurnID: turn,
		Mode: model.ModeFromTier(cursor.ServiceTier, "jsonl_thread_settings"), Since: at}}); err != nil {
		return err
	}
	s.lastTurnMode = key
	return nil
}

// recordMode is the mode the thread settings in effect at a record give its
// request. Without a tier in effect the request takes its turn's mode.
func recordMode(cursor *store.FileCursor) model.ServiceMode {
	if cursor.ServiceTier == "" {
		return model.ServiceMode{}
	}
	return model.ModeFromTier(cursor.ServiceTier, "jsonl_thread_settings")
}

// backfillJSONLModes reads a file counted by an earlier version once, up to its
// offset, and brings what that version recorded to the current rules: the
// turns' service modes, the turn and model of the requests a turn made before
// its turn_context, the times of a file Codex rewrote with one time on every
// record, and the file's state at the offset. It also removes the copies that
// earlier versions counted: before 1.1.19 another thread's counter, for a thread
// opening on that thread's compacted context, and before 1.1.27 the last turn's,
// repeated by a new turn. The existing fork inspector supplies the physical child boundary; where that moved, so does what the
// fork counted. It reports whether it read the file.
func (s *Scanner) backfillJSONLModes(ctx context.Context, home, path string, meta model.SessionInfo,
	cursor *store.FileCursor, result *fileScanResult) (bool, error) {
	if cursor.Offset <= 0 || s.Store.ModeFileChecked(ctx, path) {
		return false, nil
	}
	start, tier := int64(0), ""
	// state follows the live scan's turn, models, times and counter, whose
	// categories a token count that leaves some out keeps.
	var state store.FileCursor
	// A turn that goes on from the session's earlier file keeps the tier
	// that file applied to it until this one applies another.
	carryTurn, carryTier := "", ""
	if cursor.ForkedFromID != "" {
		inspection, err := s.inspectRollout(ctx, path)
		if err != nil {
			return false, err
		}
		if inspection.ReplayOffset <= 0 {
			return false, nil
		}
		start = inspection.ReplayOffset
		if err := s.moveReplayBoundary(ctx, home, path, meta, *cursor, inspection, result); err != nil {
			return false, err
		}
		cursor.ReplayOffset = inspection.persistedReplayOffset()
		tier, state.SettingsModel = inspection.settingsBefore(start)
		state.Rewrite.MetaAt = inspection.MetaAt
	} else {
		var err error
		if carryTurn, carryTier, err = s.Store.SessionFileBefore(ctx, cursor.SessionID, path); err != nil {
			return false, err
		}
	}
	f, err := openRolloutAt(path, start)
	if err != nil {
		return false, err
	}
	defer f.Close()
	reader := bufio.NewReaderSize(io.LimitReader(f, cursor.Offset-start), 64<<10)
	var items []store.TurnMode
	var applied []time.Time // the outer time of each item's record
	var events []store.EventMode
	var fixes []store.EventFix
	turns := map[string]bool{}
	// inEffect is the thread's tier at the current record for a turn.
	inEffect := func(turn string) string {
		if tier == "" && turn != "" && turn == carryTurn {
			return carryTier
		}
		return tier
	}
	last := ""
	// at is the record's time. A rollout Codex rewrote has one time on every
	// record; there a tier is timed by its turn, once the whole file is read.
	var at time.Time
	var clock TurnClock
	// before are the turns earlier versions were in: until 1.1.24 a turn's
	// start did not enter it, and 1.1.25 also entered the turns a rewrite adds.
	var before [2]string
	add := func(turn, tier, source string) {
		if turn == "" {
			return
		}
		turns[turn] = true
		if tier == "" || last == turn+"\x00"+tier+"\x00"+source {
			return
		}
		last = turn + "\x00" + tier + "\x00" + source
		items = append(items, store.TurnMode{Home: home, SessionID: cursor.SessionID, TurnID: turn, Mode: model.ModeFromTier(tier, source)})
		applied = append(applied, at)
	}
	// counted gives an event the tier in effect where the file first counts
	// it, or none: the turn's own tier is only for events no record names.
	known := map[string]bool{}
	counted := func(id, turn string) {
		if known[id] {
			return
		}
		known[id] = true
		event := store.EventMode{ID: id}
		if t := inEffect(turn); t != "" {
			event.Mode = model.ModeFromTier(t, "jsonl_thread_settings")
		}
		events = append(events, event)
	}
	// opened is the model of a request its turn makes before its turn_context.
	opened := func(turn string) string {
		if state.ContextTurn == turn {
			return ""
		}
		return turnModel(&store.FileCursor{TurnID: turn, ContextTurn: state.ContextTurn,
			Model: state.Model, SettingsModel: state.SettingsModel}, model.SessionInfo{})
	}
	request := func(r *responseUsageRecord) {
		if r == nil || r.ThreadID != cursor.SessionID || r.ResponseID == "" {
			return
		}
		id := responseEventID(r.ThreadID, r.ResponseID)
		if m := opened(r.TurnID); m != "" && r.Model == "" && !known[id] {
			fixes = append(fixes, store.EventFix{From: id, ID: id, OldTurn: r.TurnID, Turn: r.TurnID, Model: m})
		}
		counted(id, r.TurnID)
	}
	// count follows a token count's possible events: of its own total, on a
	// branch, or for a gap before it.
	count := func(total, current, lastUsage model.TokenUsage) {
		turn, m := state.TurnID, opened(state.TurnID)
		named := []string{stableJSONLEventID(cursor.SessionID+"\x00branch", 0, total)}
		if base, ok := requestOf(total, lastUsage); ok {
			named = append(named, stableJSONLEventID(cursor.SessionID+"\x00gap", 0, base))
		}
		for _, usage := range []model.TokenUsage{total, current} {
			id := scopedEventID(cursor.SessionID, &state, usage)
			for _, old := range append(before[:], turn) {
				from := scopedEventID(cursor.SessionID, &store.FileCursor{TurnID: old}, usage)
				if !known[from] && !known[id] && (from != id || m != "") {
					fixes = append(fixes, store.EventFix{From: from, ID: id, OldTurn: old, Turn: turn, Model: m})
				}
			}
		}
		for _, id := range named {
			for _, old := range append(before[:], turn) {
				if !known[id] && (old != turn || m != "") {
					fixes = append(fixes, store.EventFix{From: id, ID: id, OldTurn: old, Turn: turn, Model: m})
				}
			}
		}
		for _, id := range append(named, scopedEventID(cursor.SessionID, &state, total), scopedEventID(cursor.SessionID, &state, current)) {
			counted(id, turn)
		}
	}
	enter := func(turn string, named bool) {
		enterTurn(&state, turn)
		if turn != "" && named {
			before[0] = turn
		}
		before[1] = firstNonEmpty(turn, before[1])
	}
	opening := start == 0
	var inherited *model.TokenUsage
	copies := map[string]model.TokenUsage{}
	for first := start == 0; ; first = false {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		record, n, complete, large, err := readSelectiveRecord(reader, s.MaxRelevantRecord)
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		if n == 0 {
			break
		}
		if !complete || large {
			continue
		}
		var env envelope
		if json.Unmarshal(record, &env) != nil {
			continue
		}
		clock.Observe(record)
		at, _ = parseTimestamp(env.Timestamp)
		switch env.Type {
		case "session_meta":
			if first {
				state.Rewrite.MetaAt = env.Timestamp
			}
		case "turn_context":
			var p turnContextPayload
			if json.Unmarshal(env.Payload, &p) != nil {
				continue
			}
			enter(p.TurnID, true)
			state.Model = firstNonEmpty(p.Model, state.Model)
			if p.TurnID == "" {
				continue
			}
			if p.Model != "" {
				state.ContextTurn = p.TurnID
			}
			var explicit string
			if len(p.ServiceTier) > 0 && string(p.ServiceTier) != "null" && json.Unmarshal(p.ServiceTier, &explicit) == nil {
				add(p.TurnID, explicit, "jsonl_turn_context")
			}
			add(p.TurnID, inEffect(p.TurnID), "jsonl_thread_settings")
		case "compacted":
			var p compactedPayload
			if json.Unmarshal(env.Payload, &p) != nil {
				continue
			}
			if base, ok := p.Record.inheritedBase(); ok && opening && p.Record.foreignTo(cursor.SessionID) {
				inherited = &base
				// Versions before 1.1.19 marked this opening a rewrite of the
				// file's own thread; keep the inherited counter instead.
				cursor.Rewrite = store.RolloutRewrite{Inherited: &base}
			}
			opening = false
			if !p.Record.foreignTo(cursor.SessionID) {
				settleTimes(&state, env.Timestamp)
				if p.Record != nil {
					add(p.Record.TurnID, inEffect(p.Record.TurnID), "jsonl_thread_settings")
				}
			}
			state.Model = firstNonEmpty(state.Model, p.previousModel())
			request(p.Record)
		case "token_usage_record":
			opening = false
			var r responseUsageRecord
			if json.Unmarshal(env.Payload, &r) != nil || r.TurnID == "" || r.ThreadID != cursor.SessionID {
				continue
			}
			settleTimes(&state, env.Timestamp)
			enter(r.TurnID, true)
			add(r.TurnID, inEffect(r.TurnID), "jsonl_thread_settings")
			request(&r)
		case "event_msg":
			var e eventPayload
			if json.Unmarshal(env.Payload, &e) != nil {
				continue
			}
			switch e.Type {
			case "thread_settings_applied":
				if e.appliesTo(cursor.SessionID) {
					tier = e.ThreadSettings.tier()
					state.Model = firstNonEmpty(state.Model, e.ThreadSettings.Model)
					state.SettingsModel = firstNonEmpty(e.ThreadSettings.Model, state.SettingsModel)
				}
			case "task_started":
				enter(e.TurnID, false)
				if !rewriteTurn(e.TurnID) {
					add(e.TurnID, inEffect(e.TurnID), "jsonl_thread_settings")
				}
			case "token_count":
				// As in the live scan, a count without usage belongs to no turn.
				info, ok, err := countedInfo(e.Info)
				if err != nil || !ok {
					continue
				}
				opening = false
				total := info.Total.usage()
				if inherited == nil || !total.Equal(*inherited) {
					settleTimes(&state, env.Timestamp)
				}
				enter(e.TurnID, true)
				add(state.TurnID, inEffect(state.TurnID), "jsonl_thread_settings")
				if resentSnapshot(&state, info) {
					for _, turn := range append(before[:], state.TurnID) {
						id := scopedEventID(cursor.SessionID, &store.FileCursor{TurnID: turn}, total)
						if turn != "" && turn != state.Accounting.LastTurnID && !known[id] {
							copies[id] = total
						}
					}
					continue
				}
				state.Accounting.LastTurnID, state.Accounting.OneRequest = state.TurnID, info.oneRequest()
				state.Cumulative = info.Total.withMissingSubsets(state.Cumulative)
				if state.TurnID != "" {
					count(total, state.Cumulative, info.Last.usage())
				}
				if inherited != nil && total.Equal(*inherited) {
					copies[scopedEventID(cursor.SessionID, &state, total)] = total
				}
				inherited = nil
			}
		}
	}
	// Events take their turn first and then their time, which tells which of
	// them a tier applied within a turn reaches.
	if err := s.Store.FixEvents(ctx, path, fixes); err != nil {
		return false, err
	}
	for _, fix := range fixes {
		if cursor.LastEventID == fix.From {
			cursor.LastEventID = fix.ID
			break
		}
	}
	flat := time.Time{}
	if state.Rewrite.Flat {
		if flat, err = parseTimestamp(state.Rewrite.MetaAt); err != nil {
			return false, err
		}
		if state.Rewrite.TurnStarts, err = s.retimeTurns(ctx, cursor.SessionID, &clock, flat); err != nil {
			return false, err
		}
	}
	for i, at := range applied {
		if items[i].Mode.ModeSource == "jsonl_thread_settings" {
			items[i].Since = clock.TimeOf(items[i].TurnID, at, flat)
		}
	}
	if err := s.Store.ReplaceThreadSettingsModes(ctx, home, cursor.SessionID, path, turns, items, events); err != nil {
		return false, err
	}
	s.lastTurnMode = ""
	for id, usage := range copies {
		if err := s.Store.DeleteCopiedEvent(ctx, id, cursor.SessionID, usage); err != nil {
			return false, err
		}
	}
	cursor.ServiceTier, cursor.SettingsModel, cursor.ContextTurn = tier, state.SettingsModel, state.ContextTurn
	cursor.TurnID = firstNonEmpty(state.TurnID, cursor.TurnID)
	if last := state.Accounting; last.LastTurnID != "" {
		cursor.Accounting.LastTurnID, cursor.Accounting.OneRequest = last.LastTurnID, last.OneRequest
	}
	cursor.Rewrite.MetaAt, cursor.Rewrite.Flat, cursor.Rewrite.TurnStarts = state.Rewrite.MetaAt, state.Rewrite.Flat, state.Rewrite.TurnStarts
	return true, s.Store.MarkModeFileChecked(ctx, path)
}

// moveReplayBoundary brings what a fork counted to where its own records
// begin. Versions before 1.1.26 knew a child's first turn only by a UUIDv7:
// they skipped the turns with other IDs before it as the parent's, or with no
// such turn at all, counted the parent's replay as the child's.
func (s *Scanner) moveReplayBoundary(ctx context.Context, home, path string, meta model.SessionInfo,
	cursor store.FileCursor, inspection rolloutInspection, result *fileScanResult) error {
	before, start := cursor.ReplayOffset, inspection.ReplayOffset
	if before == implicitForkReplayOffset && !inspection.Implicit {
		if err := s.Store.DeleteTurnEvents(ctx, path, cursor.SessionID, inspection.copied); err != nil {
			return err
		}
		// The first request's base is a state of both.
		if err := s.eachFilePoint(ctx, path, 0, start, func(state, last model.TokenUsage) error {
			return s.Store.ForgetSessionPoint(ctx, cursor.SessionID, state, last)
		}); err != nil {
			return err
		}
		return s.eachFilePoint(ctx, path, start, cursor.Offset, func(state, last model.TokenUsage) error {
			return s.Store.RecordSessionPoint(ctx, cursor.SessionID, state, last)
		})
	}
	if before <= start || cursor.Offset < before {
		return nil
	}
	// The skipped part is read as if first in the file. The session's own
	// progress is already past it and stays.
	progress, segment, known, err := s.Store.GetSessionProgress(ctx, cursor.SessionID)
	if err != nil {
		return err
	}
	accounting, err := s.Store.SessionAccounting(ctx, cursor.SessionID)
	if err != nil {
		return err
	}
	// Versions before 1.1.26 could note the part they skipped as counted.
	if err := s.eachFilePoint(ctx, path, start, before, func(state, last model.TokenUsage) error {
		return s.Store.ForgetSessionPoint(ctx, cursor.SessionID, state, last)
	}); err != nil {
		return err
	}
	cursor.Accounting, cursor.Cumulative, cursor.InheritedBaseline = store.AccountingState{}, inspection.Baseline, false
	cursor.TurnID, cursor.ContextTurn, cursor.LastEventID, cursor.Segment = "", "", "", 0
	cursor.Rewrite = store.RolloutRewrite{MetaAt: inspection.MetaAt}
	cursor.ServiceTier, cursor.SettingsModel = inspection.settingsBefore(start)
	file, err := openRolloutAt(path, start)
	if err != nil {
		return err
	}
	defer file.Close()
	reader := bufio.NewReaderSize(io.LimitReader(file, before-start), 64<<10)
	for offset := start; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		record, n, complete, large, err := readSelectiveRecord(reader, s.MaxRelevantRecord)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if n == 0 || !complete {
			break
		}
		if !large && len(record) > 0 {
			if err := s.processRecord(ctx, record, offset, path, home, meta, &cursor, result); err != nil && !isRecordError(err) {
				return err
			}
		}
		offset += n
	}
	if !known {
		return nil
	}
	return s.Store.PutSessionProgress(ctx, cursor.SessionID, segment, progress, accounting)
}

// retimeTurns moves the events an earlier version left at a rewritten file's
// one time to the times its turns report, as observeTurnTime does while
// reading, and returns the starts of the turns that have not ended.
func (s *Scanner) retimeTurns(ctx context.Context, sessionID string, clock *TurnClock, flat time.Time) (map[string]int64, error) {
	open := map[string]int64{}
	for turn, unix := range clock.started {
		started := time.Unix(unix, 0).UTC()
		if clock.completed[turn] > 0 || !started.After(flat) {
			continue
		}
		open[turn] = unix
		if _, err := s.Store.RetimeTurnEvents(ctx, sessionID, turn, started, flat); err != nil {
			return nil, err
		}
	}
	for turn, unix := range clock.completed {
		if completed := time.Unix(unix, 0).UTC(); completed.After(flat) {
			from := []time.Time{flat}
			if started := clock.started[turn]; started > 0 {
				from = append(from, time.Unix(started, 0).UTC())
			}
			if _, err := s.Store.RetimeTurnEvents(ctx, sessionID, turn, completed, from...); err != nil {
				return nil, err
			}
		}
	}
	return open, nil
}

type debugToken struct {
	text   string
	quoted bool
}

// Lex Debug output before looking up fields: user text may contain entire fake submissions.
func debugTokens(body string) ([]debugToken, bool) {
	var out []debugToken
	for i := 0; i < len(body); {
		c := body[i]
		if c == ' ' || c == '\n' || c == '\r' || c == '\t' {
			i++
			continue
		}
		if c == '"' {
			start := i
			i++
			closed := false
			for i < len(body) {
				if body[i] == '\\' {
					i += 2
					continue
				}
				if body[i] == '"' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed || i > len(body) {
				return nil, false
			}
			// Long prompt strings need only a boundary, never their contents.
			value := ""
			if i-start <= 256 {
				value, _ = strconv.Unquote(body[start:i])
			}
			out = append(out, debugToken{value, true})
			continue
		}
		if strings.ContainsRune("{}[]():,=", rune(c)) {
			out = append(out, debugToken{string(c), false})
			i++
			continue
		}
		start := i
		for i < len(body) && !strings.ContainsRune(" \n\r\t{}[]():,=\"", rune(body[i])) {
			i++
		}
		out = append(out, debugToken{body[start:i], false})
	}
	return out, true
}

func debugField(tokens []debugToken, name string) []debugToken {
	// Value is either { ... } or Type { ... }; fields must be direct members.
	start := 0
	for start < len(tokens) && tokens[start].text != "{" {
		start++
	}
	start++
	depth := 0
	for i := start; i+1 < len(tokens); i++ {
		t := tokens[i]
		if t.quoted {
			continue
		}
		if depth == 0 && t.text == "}" {
			break
		}
		if depth == 0 && t.text == name && tokens[i+1].text == ":" {
			j := i + 2
			d := 0
			for ; j < len(tokens); j++ {
				v := tokens[j]
				if v.quoted {
					continue
				}
				if d == 0 && (v.text == "," || v.text == "}") {
					break
				}
				if strings.Contains("{[(", v.text) {
					d++
				}
				if strings.Contains("}])", v.text) {
					d--
				}
			}
			return tokens[i+2 : j]
		}
		if strings.Contains("{[(", t.text) {
			depth++
		}
		if strings.Contains("}])", t.text) {
			depth--
		}
	}
	return nil
}

func debugTier(v []debugToken) (model.ServiceMode, bool) {
	parts := []string{}
	for _, t := range v {
		if t.quoted {
			parts = append(parts, strconv.Quote(t.text))
		} else {
			parts = append(parts, t.text)
		}
	}
	s := strings.Join(parts, "")
	if s == "None" || s == "" {
		return model.ServiceMode{}, false
	}
	if s == "Some(None)" {
		return model.ModeFromTier("default", "diagnostic_turn_input"), true
	}
	for _, prefix := range []string{"Some(Some(", "Some("} {
		suffix := ")"
		if prefix == "Some(Some(" {
			suffix = "))"
		}
		if strings.HasPrefix(s, prefix) && strings.HasSuffix(s, suffix) {
			tier, err := strconv.Unquote(strings.TrimSuffix(strings.TrimPrefix(s, prefix), suffix))
			if err == nil {
				return model.ModeFromTier(tier, "diagnostic_turn_input"), true
			}
		}
	}
	return model.ServiceMode{}, false
}

func parseDiagnosticMode(body string) (string, model.ServiceMode, bool) {
	tokens, ok := debugTokens(body)
	if !ok {
		return "", model.ServiceMode{}, false
	}
	for i := 0; i+4 < len(tokens); i++ {
		if tokens[i].quoted || tokens[i].text != "Submission" || tokens[i+1].text != "sub" || tokens[i+2].text != "=" || tokens[i+3].text != "Submission" || tokens[i+4].text != "{" {
			continue
		}
		sub := tokens[i+3:]
		id := debugField(sub, "id")
		op := debugField(sub, "op")
		if len(id) != 1 || !id[0].quoted || id[0].text == "" || len(op) == 0 || op[0].text != "TurnInput" {
			return "", model.ServiceMode{}, false
		}
		request := debugField(op, "request")
		if len(request) == 0 || request[0].text != "TurnInputRequest" {
			return "", model.ServiceMode{}, false
		}
		settings := debugField(request, "thread_settings")
		mode, found := debugTier(debugField(settings, "service_tier"))
		// Accept a direct start setting, but do not guess precedence if two
		// explicit fields in this request disagree about the mode.
		if startMode, startFound := debugTier(debugField(debugField(request, "start"), "service_tier")); startFound {
			if found && mode.ServiceMode != startMode.ServiceMode {
				return id[0].text, model.ServiceMode{ServiceMode: model.ModeUnknown, ModeSource: "diagnostic_turn_input_conflict", ModeAssumed: true}, true
			}
			mode, found = startMode, true
		}
		return id[0].text, mode, found
	}
	return "", model.ServiceMode{}, false
}

// Run after JSONL ingestion, in the existing background scan. Each bounded batch
// commits only mode metadata; SQLite readers continue serving the dashboard.
func (s *Scanner) scanDiagnosticModes(ctx context.Context, home string) {
	paths, _ := filepath.Glob(filepath.Join(home, "logs_*.sqlite"))
	for _, path := range paths {
		progress, err := s.Store.DiagnosticCursor(ctx, path)
		if err != nil {
			continue
		}
		if err = s.scanDiagnosticFile(ctx, home, path, &progress); err != nil {
			progress.State = "unavailable"
		}
		_ = s.Store.PutDiagnosticCursor(ctx, progress)
	}
}

func (s *Scanner) scanDiagnosticFile(ctx context.Context, home, path string, p *store.DiagnosticProgress) error {
	db, err := store.OpenDiagnostics(path)
	if err != nil {
		return err
	}
	defer db.Close()
	var first, last int64
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MIN(id),0),COALESCE(MAX(id),0) FROM logs`).Scan(&first, &last); err != nil {
		return err
	}
	if last < p.LastID {
		p.LastID, p.LastTS = 0, 0
	}
	if p.LastID > 0 && p.LastTS > 0 {
		var stamp int64
		err := db.QueryRowContext(ctx, `SELECT ts FROM logs WHERE id=?`, p.LastID).Scan(&stamp)
		if err == nil && stamp != p.LastTS {
			p.LastID, p.LastTS = 0, 0
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if p.LastID < first-1 {
		p.LastID = first - 1
	}
	p.TargetID = last
	p.State = "pending"
	if err := s.Store.PutDiagnosticCursor(ctx, *p); err != nil {
		return err
	}
	for p.LastID < last {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(p.LastID+20000, last)
		rows, err := db.QueryContext(ctx, `SELECT thread_id,feedback_log_body FROM logs WHERE id>? AND id<=?
			AND target='codex_core::session::handlers' AND thread_id IS NOT NULL
			AND length(feedback_log_body)<=8388608`, p.LastID, end)
		if err != nil {
			return err
		}
		items := []store.TurnMode{}
		for rows.Next() {
			var thread, body string
			if err := rows.Scan(&thread, &body); err != nil {
				rows.Close()
				return err
			}
			if turn, mode, ok := parseDiagnosticMode(body); ok {
				items = append(items, store.TurnMode{Home: home, SessionID: thread, TurnID: turn, Mode: mode})
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if err := s.Store.PutTurnModes(ctx, items); err != nil {
			return err
		}
		p.LastID = end
		p.LastTS = 0
		err = db.QueryRowContext(ctx, `SELECT ts FROM logs WHERE id=?`, end).Scan(&p.LastTS)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := s.Store.PutDiagnosticCursor(ctx, *p); err != nil {
			return err
		}
	}
	p.State = "complete"
	return nil
}
