package ledger

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/sqlitedb"
)

// Each scan reads the conversations that changed; saved records are never
// removed, so a conversation whose files are gone keeps its history.

// agSource is one conversation, whose files are named by its ID. Path names it
// in the ledger state: its transcript, or its database when it has no
// transcript (a conversation run by another agent, or one whose transcript is
// gone).
type agSource struct {
	ID         string
	Path       string
	Transcript string
	DB         string
}

// listAntigravitySources returns every conversation there is. Each Antigravity
// install has a folder with a "brain" folder of transcripts and a
// "conversations" folder of databases.
func listAntigravitySources(geminiHome string) (sources []agSource) {
	for _, install := range []string{"antigravity", "antigravity-ide", "antigravity-cli"} {
		brain := filepath.Join(geminiHome, install, "brain")
		conversations := filepath.Join(geminiHome, install, "conversations")
		withTranscript := map[string]bool{}
		var found []agSource
		// Either folder may be missing.
		entries, _ := os.ReadDir(brain)
		for _, entry := range entries {
			id := entry.Name()
			transcript := filepath.Join(brain, id, ".system_generated", "logs", "transcript.jsonl")
			if st, err := os.Stat(transcript); err != nil || !st.Mode().IsRegular() {
				continue
			}
			withTranscript[id] = true
			found = append(found, agSource{ID: id, Path: transcript, Transcript: transcript, DB: filepath.Join(conversations, id+".db")})
		}
		entries, _ = os.ReadDir(conversations)
		for _, entry := range entries {
			id, isDB := strings.CutSuffix(entry.Name(), ".db")
			db := filepath.Join(conversations, entry.Name())
			if !isDB || id == "" || strings.HasPrefix(id, ".") || !fspath.IsFile(db, entry) || withTranscript[id] {
				continue
			}
			found = append(found, agSource{ID: id, Path: db, DB: db})
		}
		slices.SortFunc(found, func(a, b agSource) int { return strings.Compare(a.Path, b.Path) })
		sources = append(sources, found...)
	}
	return sources
}

// agFingerprint is what a conversation's records were last read from. A
// conversation whose files all still match is not read again.
type agFingerprint struct {
	Parser     int      `json:"parser"`
	Transcript [2]int64 `json:"transcript"`
	DB         [2]int64 `json:"db"`
	WAL        [2]int64 `json:"wal"`
	// Retry is set when the files could not all be read: once that time, in
	// Unix seconds, has come, they are tried again even if they do not change.
	Retry int64 `json:"retry,omitempty"`
}

// antigravityRetry is how long a conversation that could not be read is left
// alone while its files stay the same. Another program may only be holding
// them, but a damaged database fails every time.
const antigravityRetry = 10 * time.Minute

// antigravityUnreadable is the issue of a conversation that could not be read
// in full. What is saved of it stays.
const antigravityUnreadable = "有 Antigravity 對話無法完整讀取"

// antigravityParserVersion must change whenever the same files would give
// different records, so every conversation is read again once.
const antigravityParserVersion = 8

// fingerprint stats the conversation's files; ok is false when one could not
// be checked.
func (s agSource) fingerprint() (agFingerprint, bool) {
	ok := true
	stat := func(path string) [2]int64 {
		if path == "" {
			return [2]int64{-1, 0}
		}
		st, err := os.Stat(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			ok = false
			return [2]int64{}
		}
		// An empty file is as good as none: reading a database can leave an
		// empty log beside it.
		if err != nil || st.Size() == 0 {
			return [2]int64{-1, 0}
		}
		return [2]int64{st.Size(), st.ModTime().UnixNano()}
	}
	fp := agFingerprint{Parser: antigravityParserVersion, Transcript: stat(s.Transcript), DB: stat(s.DB), WAL: stat(s.DB + "-wal")}
	return fp, ok
}

// parseAntigravityConversation reads one conversation: its transcript when it
// has one, and its database for every billed step the transcript does not
// hold. Those are a conversation run by another agent, which has no
// transcript, and the start of a long conversation, which Antigravity trims
// from the transcript. invalid counts the transcript lines that are not
// JSON. A later read may give better records when readable is false, as a file
// could not be read, or unfinished is set, as the transcript's last line may
// still be being written.
func parseAntigravityConversation(ctx context.Context, source agSource) (records []AntigravityRecord, invalid int, readable, unfinished bool) {
	session := hashText(source.ID)
	conv, readable := readConversationDB(ctx, source.DB)
	fromDB := agDatabaseRecords(conv, session)
	if source.Transcript == "" {
		return fromDB, 0, readable, false
	}
	data, err := os.ReadFile(source.Transcript)
	if err != nil {
		return nil, 0, false, false
	}
	events, invalid, unfinished := readAntigravityEvents(data)
	records = parseAntigravityTranscript(session, conv, events)
	covered := make(map[string]bool, len(records))
	for _, record := range records {
		covered[record.key()] = true
	}
	for _, record := range fromDB {
		if !covered[record.key()] {
			records = append(records, record)
		}
	}
	return records, invalid, readable, unfinished
}

// scanAntigravity imports the conversations that changed since they were last
// read.
func scanAntigravity(ctx context.Context, db *ledgerDB, geminiHome string) (scanned, error) {
	var known map[string]agFingerprint
	if _, err := db.state(ctx, "source-fingerprints", &known); err != nil {
		return scanned{}, err
	}
	sources := listAntigravitySources(geminiHome)
	scan := scanInfo{SourceFiles: len(sources)}
	fingerprints := map[string]agFingerprint{}
	now := time.Now()
	var read []AntigravityRecord
	for _, source := range sources {
		// Files are checked before they are read, so a change made while
		// reading is seen by the next scan.
		fingerprint, checked := source.fingerprint()
		last := known[source.Path]
		fingerprint.Retry = last.Retry
		if checked && last == fingerprint && (last.Retry == 0 || now.Unix() < last.Retry) {
			fingerprints[source.Path] = last
			scan.UnchangedSources++
			if last.Retry != 0 {
				scan.issue(antigravityUnreadable)
			}
			continue
		}
		records, invalid, readable, unfinished := parseAntigravityConversation(ctx, source)
		fingerprint.Retry = 0
		if !readable {
			fingerprint.Retry = now.Add(antigravityRetry).Unix()
			scan.issue(antigravityUnreadable)
		}
		if checked && !unfinished {
			fingerprints[source.Path] = fingerprint
		}
		scan.FilesProcessed++
		scan.InvalidLines += invalid
		scan.Observations += len(records)
		read = append(read, records...)
	}
	idle := scan.FilesProcessed == 0 && maps.Equal(fingerprints, known)
	return saveScan(ctx, db, &scan, fingerprints, idle, func(tx *sql.Tx) error {
		rows, err := records(ctx, tx)
		if err != nil {
			return err
		}
		saver := agSaver{tx: tx, scan: &scan, saved: make(map[string]string, len(rows))}
		for _, row := range rows {
			saver.saved[row.ID] = row.Payload
		}
		for _, record := range read {
			if err := saver.add(ctx, record); err != nil {
				return err
			}
		}
		return nil
	})
}

// agSaver merges the records a scan read into the saved ones, whose payloads
// it holds by key.
type agSaver struct {
	tx    *sql.Tx
	scan  *scanInfo
	saved map[string]string
}

func (s *agSaver) record(id string) (record AntigravityRecord, found bool, err error) {
	payload, found := s.saved[id]
	if found {
		err = jsonUnmarshal(payload, &record)
	}
	return record, found, err
}

// add saves what was read of a step.
func (s *agSaver) add(ctx context.Context, record AntigravityRecord) error {
	if record.StepIndex != nil && record.Superseded == "" {
		prior, found, err := s.record(record.key())
		if err != nil {
			return err
		}
		if found && !prior.sameUse(record) {
			// The step index was reused, after a rewind or in a new CLI turn:
			// the saved request is an earlier use, kept with everything it
			// recorded, and this one takes its key.
			prior.Superseded = cmp.Or(prior.Timestamp, "undated")
			if err := s.merge(ctx, prior); err != nil {
				return err
			}
			return s.put(ctx, record)
		}
	}
	if record.Superseded != "" && !record.fromDatabaseUsage() {
		if err := s.takeSavedUsage(ctx, &record); err != nil {
			return err
		}
	}
	return s.merge(ctx, record)
}

// merge saves a record unless the one saved under its key says more.
func (s *agSaver) merge(ctx context.Context, record AntigravityRecord) error {
	id := record.key()
	prior, found, err := s.record(id)
	if err != nil {
		return err
	}
	if !found {
		s.scan.Inserted++
		return s.put(ctx, record)
	}
	switch {
	// Never replace a richer exact split with transcript-only or estimated data.
	case prior.Precision == "recorded" && record.Precision != "recorded",
		prior.fromDatabaseUsage() && record.TokenSource == agUsageFromTranscript,
		// A step read from its transcript keeps the model the transcript
		// showed when the transcript is later gone.
		record.Source == agSourceDatabase && prior.Source != agSourceDatabase,
		reflect.DeepEqual(prior, record):
		return nil
	}
	if prior.Totals != record.Totals || prior.Precision != record.Precision {
		s.scan.Updated++
		payload, err := marshalJS(record)
		if err != nil {
			return err
		}
		if _, err := s.tx.ExecContext(ctx, `INSERT OR IGNORE INTO record_revisions(id,old_hash,old_payload,new_payload,reason,changed_at) VALUES(?,?,?,?,?,?)`,
			id, hashText(s.saved[id]), s.saved[id], payload, "native-usage-schema-v3", s.scan.LastScan); err != nil {
			return err
		}
	}
	return s.put(ctx, record)
}

func (s *agSaver) put(ctx context.Context, record AntigravityRecord) error {
	id := record.key()
	payload, err := marshalJS(record)
	if err != nil {
		return err
	}
	s.saved[id] = payload
	return putRecord(ctx, s.tx, id, payload)
}

// takeSavedUsage gives an earlier use of a reused step, which only its
// transcript counters still describe, the database usage saved for it while
// it was the latest use: the step's record then, or a revision of it. The
// counts must agree.
func (s *agSaver) takeSavedUsage(ctx context.Context, record *AntigravityRecord) error {
	latest := *record
	latest.Superseded = ""
	id := latest.key()
	payloads, err := sqlitedb.Column[string](ctx, s.tx, `SELECT old_payload FROM record_revisions WHERE id=?`, id)
	if err != nil {
		return err
	}
	if payload, ok := s.saved[id]; ok {
		payloads = slices.Insert(payloads, 0, payload)
	}
	for _, payload := range payloads {
		var saved AntigravityRecord
		if err := jsonUnmarshal(payload, &saved); err != nil {
			return err
		}
		if saved.fromDatabaseUsage() && saved.sameUse(*record) && saved.sameCounts(*record) {
			record.ResponseID, record.ReportedModel, record.ModelCode = saved.ResponseID, saved.ReportedModel, saved.ModelCode
			record.Totals, record.Precision, record.TokenSource, record.OutputSplit = saved.Totals, saved.Precision, saved.TokenSource, saved.OutputSplit
			return nil
		}
	}
	return nil
}
