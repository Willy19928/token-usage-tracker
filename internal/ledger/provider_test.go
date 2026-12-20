package ledger

import (
	"context"
	"testing"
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
		TokenSource: "steps-metadata", Session: "s1", AccountingRevision: 3, Totals: agTotals{Input: 1000, Output: 100, Total: 1100}}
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
