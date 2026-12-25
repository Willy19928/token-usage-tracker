package ledger

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"tokenusage/internal/sqlitedb"
)

// A scan that writes no record keeps the view and its revision for every
// ledger; a record written by any means is loaded by the next scan, and an
// explicit reload always gives a new revision.
func TestProviderScanReloadsOnlyWhenTheLedgerChanged(t *testing.T) {
	ctx := context.Background()
	p := openAntigravityHome(t, t.TempDir())
	if err := p.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	revision := p.Revision()
	if err := p.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if p.Revision() != revision {
		t.Fatalf("scan without changes moved the revision %d -> %d", revision, p.Revision())
	}
	record := AntigravityRecord{Line: 1, Timestamp: "2026-12-19T00:00:00Z", Model: "gemini-helium", Precision: "recorded",
		TokenSource: "steps-metadata", Session: "s1", Totals: totals{Input: 1000, Output: 100, Total: 1100}}
	payload, err := marshalJS(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ledger.db.ExecContext(ctx, `INSERT INTO records(id,payload) VALUES(?,?)`, record.key(), payload); err != nil {
		t.Fatal(err)
	}
	if err := p.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if p.Revision() == revision || len(p.Entries()) != 1 {
		t.Fatalf("changed ledger not loaded: revision %d -> %d, entries %d", revision, p.Revision(), len(p.Entries()))
	}
	revision = p.Revision()
	if err := p.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if p.Revision() == revision {
		t.Fatal("explicit reload kept the revision")
	}
}

// Changing a custom rate changes the digest, so a view loaded before the
// change is not mistaken for current.
func TestProviderDigestCoversCustomRates(t *testing.T) {
	ctx := context.Background()
	p := openClaudeFixture(t, claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""))
	before, err := p.ledger.contentDigest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SetOverrides(ctx, []DatedOverride{{Model: "glm-4.6", Unpriced: true}}); err != nil {
		t.Fatal(err)
	}
	after, err := p.ledger.contentDigest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Fatal("custom rates are not part of the digest")
	}
}

// savedScan is the latest scan as saved.
func savedScan(t *testing.T, p *Provider) (scan scanInfo) {
	t.Helper()
	if found, err := p.ledger.state(context.Background(), "scan", &scan); err != nil || !found {
		t.Fatalf("scan state found=%v err=%v", found, err)
	}
	return scan
}

// A ledger of a released version ignored records without the accounting
// revision it wrote in each; opened now, it takes them, and a step it saved is
// read again without a change being seen in it.
func TestLedgerOfAReleasedVersionTakesNewRecords(t *testing.T) {
	ctx := context.Background()
	directory, home := t.TempDir(), t.TempDir()
	db, err := sqlitedb.Create(filepath.Join(directory, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	session := hashText("conv-1")
	saved := `{"line":1,"stepIndex":1,"responseId":null,"timestamp":"2026-12-01T00:00:00Z","model":"antigravity-unknown","selectedModel":null,"reportedModel":null,` +
		`"precision":"recorded","tokenSource":"transcript-counters","modelCode":null,"outputSplit":"combined",` +
		`"totals":{"input_tokens":100,"cached_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":10,"reasoning_output_tokens":0,"total_tokens":110,` +
		`"billable_total_tokens":110,"total_cost_usd":0,"conversation_count":1},"session":"` + session + `","accountingRevision":3}`
	if _, err := db.Exec(`
		CREATE TABLE records(id TEXT PRIMARY KEY, payload TEXT NOT NULL);
		CREATE TABLE state(id TEXT PRIMARY KEY, payload TEXT NOT NULL);
		CREATE TRIGGER records_revision_guard_insert BEFORE INSERT ON records
			WHEN EXISTS(SELECT 1 FROM state WHERE id='accounting-revision' AND payload='3') AND coalesce(json_extract(NEW.payload,'$.accountingRevision'),0)<3 BEGIN SELECT RAISE(IGNORE); END;
		CREATE TRIGGER records_revision_guard_update BEFORE UPDATE ON records
			WHEN coalesce(json_extract(OLD.payload,'$.accountingRevision'),0)>=3 AND coalesce(json_extract(NEW.payload,'$.accountingRevision'),0)<3 BEGIN SELECT RAISE(IGNORE); END;
		INSERT INTO state VALUES('accounting-revision','3'),('known-sources','[]');
		INSERT INTO records VALUES(?,?)`, "step-v2:"+session+":1", saved); err != nil {
		t.Fatal(err)
	}
	db.Close()
	writeLines(t, agTranscriptPath(home, "conv-1"), agPlannerLine(1, "2026-12-01T00:00:00Z", 100, 10), agPlannerLine(2, "2026-12-01T00:01:00Z", 200, 20))
	p, err := OpenAntigravity(directory, home)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	scanOK(t, p)
	if scan := savedScan(t, p); scan.Inserted != 1 || scan.Updated != 0 || len(p.Entries()) != 2 {
		t.Fatalf("scan = %+v, entries %+v", scan, p.Entries())
	}
	rows, err := records(ctx, p.ledger.db)
	if err != nil || rows[0].Payload != saved {
		t.Fatalf("saved step = %+v, err %v", rows, err)
	}
	if left, err := sqlitedb.Column[string](ctx, p.ledger.db, `SELECT id FROM state ORDER BY id`); err != nil || !slices.Equal(left, []string{"scan", "source-fingerprints"}) {
		t.Fatalf("state = %v, err %v", left, err)
	}
}
