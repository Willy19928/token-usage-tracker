package ledger

import (
	"cmp"
	"context"
	"database/sql"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"tokenusage/internal/fspath"
)

// claudeFingerprint is what a transcript's records were last read from. A
// transcript that still matches is not read again.
type claudeFingerprint struct {
	Parser int      `json:"parser"`
	File   [2]int64 `json:"file"` // size and modification time
}

// claudeParserVersion must change whenever the same transcript would give
// different records, so every transcript is read again once.
const claudeParserVersion = 3

// statTranscript is replaced by tests.
var statTranscript = os.Stat

// claudeFingerprintOf stats a transcript; ok is false when it could not be
// checked.
func claudeFingerprintOf(file string) (claudeFingerprint, bool) {
	st, err := statTranscript(file)
	if err != nil {
		return claudeFingerprint{}, false
	}
	return claudeFingerprint{Parser: claudeParserVersion, File: [2]int64{st.Size(), st.ModTime().UnixNano()}}, true
}

// claudeRead is what a scan read of the transcripts there are.
type claudeRead struct {
	// live names every transcript there is, and reread those read this time,
	// by their hashes.
	live, reread map[string]bool
	fingerprints map[string]claudeFingerprint
	// records are what the transcripts read hold, in the order in which
	// conversations own them.
	records []ClaudeRecord
	// issues are what the transcripts read hold that may need a look, by the
	// hash of each.
	issues map[string][]string
	scan   scanInfo
}

// claudeSource is a transcript that changed since it was last read.
type claudeSource struct {
	file    string
	records []ClaudeRecord
	// first and last are when the earliest and latest request were made.
	// repeats is 0 when the transcript opens on the conversation it is named
	// after, and 1 when on another it repeats.
	first, last string
	repeats     int
}

const (
	claudeFolderUnreadable = "有來源資料夾無法讀取"
	claudeCopiesConflict   = "相同請求出現互相衝突的分類計數，保留既有完整值"
	claudeCountsFell       = "來源請求計數小於已儲存值，保留帳本待核對"
)

func (r *claudeRead) issue(source, text string) {
	if !slices.Contains(r.issues[source], text) {
		r.issues[source] = append(r.issues[source], text)
	}
}

// findTranscripts lists the transcripts under the homes' projects.
func (r *claudeRead) findTranscripts(homes []string) (files []string) {
	seen := map[string]bool{}
	for _, home := range homes {
		root := filepath.Join(home, "projects")
		if _, err := os.Stat(root); err != nil {
			continue
		}
		// Only an error the visitor returns would end the walk.
		_ = fspath.Walk(root, func(path string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				r.scan.issue(claudeFolderUnreadable)
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
			case strings.HasSuffix(path, ".jsonl") && fspath.IsFile(path, d) && !seen[fspath.Key(path)]:
				seen[fspath.Key(path)] = true
				files = append(files, path)
			}
			return nil
		})
	}
	return files
}

// readClaudeHomes reads the transcripts that no longer match the fingerprint
// they were last read with.
func readClaudeHomes(homes []string, known map[string]claudeFingerprint) claudeRead {
	r := claudeRead{live: map[string]bool{}, reread: map[string]bool{}, fingerprints: map[string]claudeFingerprint{}, issues: map[string][]string{}}
	files := r.findTranscripts(homes)
	r.scan.SourceFiles = len(files)
	var changed []claudeSource
	for _, file := range files {
		// Files are checked before they are read, so a change made while
		// reading is seen by the next scan.
		hash := hashText(file)
		r.live[hash] = true
		fingerprint, checked := claudeFingerprintOf(file)
		if checked && known[hash] == fingerprint {
			r.fingerprints[hash] = fingerprint
			r.scan.UnchangedSources++
			continue
		}
		records, invalid, read := readClaudeTranscript(file)
		if !read {
			// It is tried again with every scan, which has nothing to save
			// until it can be read.
			if last, ok := known[hash]; ok {
				r.fingerprints[hash] = last
			}
			continue
		}
		r.reread[hash] = true
		// One that could not be checked has an empty fingerprint, which nothing
		// matches: it is read again, and missed once it is gone.
		r.fingerprints[hash] = fingerprint
		r.scan.FilesProcessed++
		r.scan.InvalidLines += invalid
		r.scan.Observations += len(records)
		if len(records) == 0 {
			continue
		}
		byTime := func(a, b ClaudeRecord) int { return cmp.Compare(a.Timestamp, b.Timestamp) }
		source := claudeSource{file: file, records: records,
			first: slices.MinFunc(records, byTime).Timestamp, last: slices.MaxFunc(records, byTime).Timestamp}
		if records[0].Session != hashText(claudeTranscriptName(file)) {
			source.repeats = 1
		}
		changed = append(changed, source)
	}
	// A request belongs to the conversation that made it, not to one continued
	// from there: that starts later or, as a copy of all of it, goes on longer.
	// When a file was written says nothing, as either can be written to again.
	slices.SortStableFunc(changed, func(a, b claudeSource) int {
		return cmp.Or(cmp.Compare(a.first, b.first), cmp.Compare(a.repeats, b.repeats), cmp.Compare(a.last, b.last), cmp.Compare(a.file, b.file))
	})
	for _, source := range changed {
		r.records = append(r.records, source.records...)
	}
	return r
}

// scanClaude imports the transcripts that changed since they were last read.
func scanClaude(ctx context.Context, db *ledgerDB, homes []string) (scanned, error) {
	var known map[string]claudeFingerprint
	if _, err := db.state(ctx, "source-fingerprints", &known); err != nil {
		return scanned{}, err
	}
	read := readClaudeHomes(homes, known)
	idle := read.scan.FilesProcessed == 0 && maps.Equal(read.fingerprints, known)
	return saveScan(ctx, db, &read.scan, read.fingerprints, idle, func(tx *sql.Tx) error { return read.save(ctx, tx) })
}

// save merges the records read with the saved ones. A request saved from a
// transcript that was not read again is still backed by that transcript, so a
// copy of it elsewhere is merged with the saved row as if both had been read.
func (r *claudeRead) save(ctx context.Context, tx *sql.Tx) error {
	rows, err := records(ctx, tx)
	if err != nil {
		return err
	}
	saved := make([]ClaudeRecord, len(rows))
	byID := make(map[string]ClaudeRecord, len(rows))
	for i, row := range rows {
		if err := jsonUnmarshal(row.Payload, &saved[i]); err != nil {
			return err
		}
		byID[saved[i].ID] = saved[i]
	}
	// Parent replays in sidechains are dropped, without suppressing the
	// sidechains' own responses.
	parents := map[string]bool{}
	for _, list := range [][]ClaudeRecord{r.records, saved} {
		for _, record := range list {
			if !record.IsSidechain {
				parents[record.MessageKey] = true
			}
		}
	}
	merged := map[string]ClaudeRecord{}
	var order []string
	for _, record := range r.records {
		if record.IsSidechain && parents[record.MessageKey] {
			continue
		}
		if prior, ok := merged[record.ID]; ok {
			record = r.mergeCopies(prior, record)
		} else {
			order = append(order, record.ID)
		}
		merged[record.ID] = record
	}
	for _, id := range order {
		before, known := byID[id]
		if !known {
			r.scan.Inserted++
			if err := putClaude(ctx, tx, merged[id]); err != nil {
				return err
			}
			continue
		}
		next := r.follow(before, merged[id])
		if next == before {
			continue
		}
		if next.Totals != before.Totals {
			r.scan.Updated++
			if err := r.revise(ctx, tx, before, next); err != nil {
				return err
			}
		}
		if err := putClaude(ctx, tx, next); err != nil {
			return err
		}
	}
	// The original sidechain row is kept for audit, but proven parent replays
	// are excluded.
	for _, old := range saved {
		if !old.IsSidechain || !parents[old.MessageKey] || old.Excluded != "" {
			continue
		}
		if current, ok := merged[old.ID]; ok && !current.IsSidechain {
			continue
		}
		next := old
		next.Excluded = "parent-sidechain-replay"
		if err := r.revise(ctx, tx, old, next); err != nil {
			return err
		}
		if err := putClaude(ctx, tx, next); err != nil {
			return err
		}
	}
	return r.keepIssues(ctx, tx)
}

// claudeIssues is the state that holds what each transcript was last read with
// that may need a look.
const claudeIssues = "source-issues"

// keepIssues saves the issues found. Those of a transcript that was not read
// again stand as long as it is there.
func (r *claudeRead) keepIssues(ctx context.Context, tx *sql.Tx) error {
	var known map[string][]string
	if _, err := state(ctx, tx, claudeIssues, &known); err != nil {
		return err
	}
	for source, issues := range known {
		if r.live[source] && !r.reread[source] {
			r.issues[source] = issues
		}
	}
	return putState(ctx, tx, claudeIssues, r.issues)
}

// follow is what a saved request becomes now that record was read of it.
func (r *claudeRead) follow(before, record ClaudeRecord) ClaudeRecord {
	source := record.Source
	switch {
	case before.Excluded != "":
	case !r.reread[before.Source]:
		// The transcript of the saved copy was not read again, or is gone.
		saved := before
		if !r.live[before.Source] && before.Session == record.Session {
			// It may just have moved.
			saved = before.readWith(record)
		}
		record = r.mergeCopies(saved, record)
		if record == before {
			return before
		}
	case before.Session != record.Session && before.IsSidechain == record.IsSidechain && before.Totals.Total == record.Totals.Total:
		// Read again along with a conversation that repeats it.
		record = record.readWith(before)
	}
	if before.Totals.Total > record.Totals.Total {
		r.issue(source, claudeCountsFell)
		if before.IsSidechain && !record.IsSidechain {
			before.IsSidechain, before.Excluded = false, ""
		}
		return before
	}
	return record
}

func (r *claudeRead) mergeCopies(prior, record ClaudeRecord) ClaudeRecord {
	kept, ok := mergeClaudeCopies(prior, record)
	if !ok {
		r.issue(record.Source, claudeCopiesConflict)
	}
	return kept
}

func putClaude(ctx context.Context, tx *sql.Tx, record ClaudeRecord) error {
	payload, err := marshalJS(record)
	if err != nil {
		return err
	}
	return putRecord(ctx, tx, record.ID, payload)
}

// revise keeps what a correction replaces.
func (r *claudeRead) revise(ctx context.Context, tx *sql.Tx, before, next ClaudeRecord) error {
	old, err := marshalJS(before)
	if err != nil {
		return err
	}
	payload, err := marshalJS(next)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO revisions(id,old_payload,new_payload,at) VALUES(?,?,?,?)`, before.ID, old, payload, r.scan.LastScan)
	return err
}

// monotonicFrom reports whether t could be a later observation of o. Output
// is compared as a whole: thinking is part of output_tokens, and a copy that
// first reports its thinking split moves tokens from text to thinking.
func (t totals) monotonicFrom(o totals) bool {
	return t.Input >= o.Input && t.Cached >= o.Cached && t.CacheCreation >= o.CacheCreation && t.Output+t.Reasoning >= o.Output+o.Reasoning
}

// mergeClaudeCopies keeps the later of two observations of one request, at the
// earlier time. Two with the same counts are one observation: it has what
// either tells about them, and stays where it was read first, as a conversation
// continued in another transcript repeats the requests before it. How long the
// cache writes last holds for any two that wrote as much. ok is false
// when neither can follow the other; the prior copy is then kept. A copy in
// the main conversation shows the request is that conversation's own, not a
// sidechain's replay.
func mergeClaudeCopies(prior, r ClaudeRecord) (kept ClaudeRecord, ok bool) {
	follows, precedes := r.Totals.monotonicFrom(prior.Totals), prior.Totals.monotonicFrom(r.Totals)
	kept = prior
	if follows && (!precedes || r.detail() >= prior.detail()) {
		kept = r
	}
	if follows || precedes {
		kept.Timestamp = min(prior.Timestamp, r.Timestamp)
		for _, told := range []ClaudeRecord{prior, r} {
			if !kept.CacheDurationKnown && told.CacheDurationKnown && told.Totals.CacheCreation == kept.Totals.CacheCreation {
				kept.Cache5m, kept.Cache1h, kept.CacheDurationKnown = told.Cache5m, told.Cache1h, true
			}
		}
	}
	if follows && precedes {
		for _, told := range []ClaudeRecord{prior, r} {
			if kept.OutputSplit != "split" && told.OutputSplit == "split" {
				kept.OutputSplit, kept.Totals = told.OutputSplit, told.Totals
			}
		}
		if prior.IsSidechain && !r.IsSidechain {
			kept = kept.readWith(r)
		} else {
			kept = kept.readWith(prior)
		}
	}
	kept.IsSidechain = prior.IsSidechain && r.IsSidechain
	return kept, follows || precedes
}

// readWith returns the record as read where other was: in its conversation, at
// its place.
func (r ClaudeRecord) readWith(other ClaudeRecord) ClaudeRecord {
	r.Session, r.MessageKey, r.Source, r.SourceLine = other.Session, other.MessageKey, other.Source, other.SourceLine
	return r
}

// detail counts what a copy tells beyond its totals: the thinking split and
// how long its cache writes last.
func (r ClaudeRecord) detail() (n int) {
	if r.OutputSplit == "split" {
		n++
	}
	if r.CacheDurationKnown {
		n++
	}
	return n
}
