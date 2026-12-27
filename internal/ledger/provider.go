package ledger

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"hash"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
	"tokenusage/internal/sqlitedb"
)

const (
	ProviderClaude      = "claude"
	ProviderAntigravity = "antigravity"
)

// Entry is one saved request in the shape shared by every dashboard query.
type Entry struct {
	ID          string
	Session     string
	Timestamp   time.Time
	Model       string
	Mode        string
	Precision   string
	TokenSource string
	Usage       model.TokenUsage
	Price       pricing.Cost
	// API is set on a request billed through an API (a relay or an API key)
	// rather than a subscription.
	API bool
}

// totals are the counts of one request as both ledgers save them. Input is
// what no cache took part in, and Output leaves out Reasoning.
type totals struct {
	Input         int64 `json:"input_tokens"`
	Cached        int64 `json:"cached_input_tokens"`
	CacheCreation int64 `json:"cache_creation_input_tokens"`
	Output        int64 `json:"output_tokens"`
	Reasoning     int64 `json:"reasoning_output_tokens"`
	Total         int64 `json:"total_tokens"`
}

func newTotals(input, cached, cacheCreation, output, reasoning int64) totals {
	return totals{input, cached, cacheCreation, output, reasoning, input + cached + cacheCreation + output + reasoning}
}

// usage is the counts as every dashboard query has them, where a part is
// within what it is part of.
func (t totals) usage() model.TokenUsage {
	return model.TokenUsage{
		Input: t.Input + t.Cached + t.CacheCreation, CachedInput: t.Cached, CacheWriteInput: t.CacheCreation,
		Output: t.Output + t.Reasoning, ReasoningOutput: t.Reasoning, Total: t.Total,
	}
}

type Provider struct {
	Name  string
	Label string
	// Location is the measurement time zone, whose days dated rates are
	// matched on. Set it before the first load; unset is the system's.
	Location *time.Location
	ledger   *ledgerDB
	scan     func(ctx context.Context) (scanned, error)
	load     func(ctx context.Context) ([]Entry, error)
	// rules names and prices the built-in models, notes are the pricing
	// dialog's notes, and separate1h prices one-hour cache writes apart.
	rules      modelRules
	notes      []string
	separate1h bool

	scanMu sync.Mutex
	// loadMu orders reloads, so an older view never replaces a newer one;
	// digest is what the current view was loaded from, and scanned the scan
	// it has everything of.
	loadMu   sync.Mutex
	digest   ledgerDigest
	scanned  scanMark
	loaded   bool
	mu       sync.RWMutex
	entries  []Entry
	revision atomic.Uint64
	busy     atomic.Bool
	lastErr  atomic.Value
}

func (p *Provider) Close() error { return p.ledger.Close() }

func (p *Provider) location() *time.Location { return cmp.Or(p.Location, time.Local) }
func (p *Provider) Busy() bool               { return p.busy.Load() }

// Revision changes whenever the in-memory view of the ledger is reloaded.
func (p *Provider) Revision() uint64 { return p.revision.Load() }

func (p *Provider) LastError() string {
	if value, ok := p.lastErr.Load().(string); ok {
		return value
	}
	return ""
}

func (p *Provider) Entries() []Entry {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.entries
}

// Reload rebuilds the in-memory view (including prices) from the ledger.
func (p *Provider) Reload(ctx context.Context) error { return p.reload(ctx, scanned{}, true) }

// reload rebuilds the view when the ledger differs from what it was loaded
// from, or always when forced. Only a rebuilt view changes the revision, so
// clients keep their caches across scans that import nothing. last is the scan
// just made, if any: an idle one that follows the last scan the view has
// everything of needs no look at the records, unless another process scanned
// in between.
func (p *Provider) reload(ctx context.Context, last scanned, force bool) error {
	p.loadMu.Lock()
	defer p.loadMu.Unlock()
	// The digest is taken first: a write landing during the load is seen as
	// a change by the next scan.
	digest := ledgerDigest{records: p.digest.records}
	var err error
	if !p.loaded || !last.idle || last.before != p.scanned {
		if digest.records, err = p.ledger.recordsDigest(ctx); err != nil {
			return err
		}
	}
	if digest.overrides, err = p.ledger.overridesDigest(ctx); err != nil {
		return err
	}
	if !force && p.loaded && digest == p.digest {
		p.scanned = cmp.Or(last.mark, p.scanned)
		return nil
	}
	entries, err := p.load(ctx)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.entries = entries
	p.mu.Unlock()
	p.digest, p.scanned, p.loaded = digest, cmp.Or(last.mark, p.scanned), true
	p.revision.Add(1)
	return nil
}

// Scan imports new local usage, then reloads if the ledger changed.
// Concurrent calls collapse.
func (p *Provider) Scan(ctx context.Context) error {
	if !p.scanMu.TryLock() {
		return nil
	}
	defer p.scanMu.Unlock()
	p.busy.Store(true)
	defer p.busy.Store(false)
	last, err := p.scan(ctx)
	if err != nil {
		last = scanned{}
	}
	if reloadErr := p.reload(ctx, last, false); err == nil {
		err = reloadErr
	}
	if err != nil {
		p.lastErr.Store(err.Error())
	} else {
		p.lastErr.Store("")
	}
	return err
}

// ledgerDigest fingerprints everything a load reads.
type ledgerDigest struct{ records, overrides [sha256.Size]byte }

// recordsDigest is that of the saved records in the order they were recorded.
func (l *ledgerDB) recordsDigest(ctx context.Context) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	h := sha256.New()
	if err := sqlitedb.Each(ctx, l.db, func(rows *sql.Rows) error {
		var id, payload sql.RawBytes
		if err := rows.Scan(&id, &payload); err != nil {
			return err
		}
		writeField(h, id)
		writeField(h, payload)
		return nil
	}, `SELECT id,payload FROM records ORDER BY rowid`); err != nil {
		return sum, err
	}
	h.Sum(sum[:0])
	return sum, nil
}

// overridesDigest is that of the custom rates.
func (l *ledgerDB) overridesDigest(ctx context.Context) ([sha256.Size]byte, error) {
	var overrides []byte
	_, err := sqlitedb.Row(ctx, l.db, []any{&overrides}, `SELECT payload FROM state WHERE id='pricing-overrides'`)
	return sha256.Sum256(overrides), err
}

// writeField adds a length-prefixed value, so adjacent values cannot run
// together.
func writeField(h hash.Hash, value []byte) {
	var size [8]byte
	binary.LittleEndian.PutUint64(size[:], uint64(len(value)))
	h.Write(size[:])
	h.Write(value)
}

// Problems are what could not be read or counted: why the latest scan failed,
// what it came across, and what the sources hold that needs a look.
func (p *Provider) Problems(ctx context.Context) []string {
	var out []string
	if failure := p.LastError(); failure != "" {
		out = append(out, failure)
	}
	var scan scanInfo
	if found, err := p.ledger.state(ctx, "scan", &scan); err == nil && found {
		out = append(out, scan.Issues...)
	}
	var sources map[string][]string
	if _, err := p.ledger.state(ctx, claudeIssues, &sources); err == nil {
		issues := slices.Concat(slices.Collect(maps.Values(sources))...)
		slices.Sort(issues)
		out = append(out, slices.Compact(issues)...)
	}
	return out
}
