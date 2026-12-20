package ledger

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"hash"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"tokenusage/internal/model"
)

const (
	ProviderClaude      = "claude"
	ProviderAntigravity = "antigravity"
)

// Price is a cost already evaluated by a provider's own date-effective rate
// card, split into the same categories as the Codex estimator (nano-USD).
type Price struct {
	Priced                                  bool
	RegularNano, CachedNano, CacheWriteNano int64
	OutputNano                              int64
	ReasonKind, Reason                      string
}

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
	Price       Price
	// API is set on a request billed through an API (a relay or an API key)
	// rather than a subscription.
	API bool
}

// ScanInfo is the latest scan summary kept in the ledger state table.
type ScanInfo map[string]any

type Provider struct {
	Name  string
	Label string
	// ScanInterval is the time between background scans, from which a scan
	// reports when the next one runs. Set it before the first scan.
	ScanInterval time.Duration
	// Location is the measurement time zone, whose days dated rates are
	// matched on. Set it before the first load; unset is the system's.
	Location *time.Location
	ledger   *ledgerDB
	scan     func(ctx context.Context) error
	load     func(ctx context.Context) ([]Entry, error)
	// rules names and prices the built-in models, notes are the pricing
	// dialog's notes, and separate1h prices one-hour cache writes apart.
	rules      modelRules
	notes      []string
	separate1h bool

	scanMu sync.Mutex
	// loadMu orders reloads, so an older view never replaces a newer one;
	// digest is what the current view was loaded from.
	loadMu   sync.Mutex
	digest   [sha256.Size]byte
	loaded   bool
	mu       sync.RWMutex
	entries  []Entry
	revision atomic.Uint64
	busy     atomic.Bool
	lastErr  atomic.Value
}

func (p *Provider) Close() error { return p.ledger.Close() }

func (p *Provider) location() *time.Location { return cmp.Or(p.Location, time.Local) }
func (p *Provider) Path() string             { return p.ledger.path }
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
func (p *Provider) Reload(ctx context.Context) error { return p.reload(ctx, true) }

// reload rebuilds the view when the ledger differs from what it was loaded
// from, or always when forced. Only a rebuilt view changes the revision, so
// clients keep their caches across scans that import nothing.
func (p *Provider) reload(ctx context.Context, force bool) error {
	p.loadMu.Lock()
	defer p.loadMu.Unlock()
	// The digest is taken first: a write landing during the load is seen as
	// a change by the next scan.
	digest, err := p.ledger.contentDigest(ctx)
	if err != nil {
		return err
	}
	if !force && p.loaded && digest == p.digest {
		return nil
	}
	entries, err := p.load(ctx)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.entries = entries
	p.mu.Unlock()
	p.digest, p.loaded = digest, true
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
	err := p.scan(ctx)
	if err != nil {
		p.lastErr.Store(err.Error())
	} else {
		p.lastErr.Store("")
	}
	if reloadErr := p.reload(ctx, false); err == nil {
		err = reloadErr
	}
	return err
}

// contentDigest fingerprints everything a load reads: the saved records in
// the order they were recorded, and the custom rates.
func (l *ledgerDB) contentDigest(ctx context.Context) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	h := sha256.New()
	rows, err := l.db.QueryContext(ctx, `SELECT id,payload FROM records ORDER BY rowid`)
	if err != nil {
		return sum, err
	}
	for rows.Next() {
		var id, payload []byte
		if err := rows.Scan(&id, &payload); err != nil {
			rows.Close()
			return sum, err
		}
		writeField(h, id)
		writeField(h, payload)
	}
	if err := rows.Close(); err != nil {
		return sum, err
	}
	if err := rows.Err(); err != nil {
		return sum, err
	}
	var overrides []byte
	err = l.db.QueryRowContext(ctx, `SELECT payload FROM state WHERE id='pricing-overrides'`).Scan(&overrides)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return sum, err
	}
	writeField(h, overrides)
	h.Sum(sum[:0])
	return sum, nil
}

// writeField adds a length-prefixed value, so adjacent values cannot run
// together.
func writeField(h hash.Hash, value []byte) {
	var size [8]byte
	binary.LittleEndian.PutUint64(size[:], uint64(len(value)))
	h.Write(size[:])
	h.Write(value)
}

func (p *Provider) ScanInfo(ctx context.Context) ScanInfo {
	var info ScanInfo
	if found, err := p.ledger.state(ctx, "scan", &info); err != nil || !found {
		return nil
	}
	return info
}

// usdNano converts tokens × USD-per-million into nano-USD.
func usdNano(tokens int64, perMillion float64) int64 {
	return int64(math.Round(float64(tokens) * perMillion * 1000))
}

func unpriced(kind, reason string) Price { return Price{ReasonKind: kind, Reason: reason} }
