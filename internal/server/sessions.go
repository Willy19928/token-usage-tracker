package server

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"tokenusage/internal/ledger"
	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
	"tokenusage/internal/store"
)

// sessionList is every session a request selects, those last used first.
type sessionList struct {
	key      string // names all the list was counted from
	revision string
	rows     []store.SessionRow
	owners   map[string]*ledger.Provider // of the sessions that are not Codex's
}

// revision changes whenever any selected source changes. It lists each
// source's own revision instead of packing them into one number: the browser
// compares it as a string, and a packed number would pass 2^53, where
// JavaScript can no longer tell a single new import apart. The Codex revision
// is data's, so a handler reading a snapshot reports that of its snapshot.
func (s *Server) revision(ctx context.Context, data *store.Store, sel selection) (string, error) {
	var parts []string
	if sel.codex {
		value, err := data.DataRevision(ctx)
		if err != nil {
			return "", err
		}
		parts = append(parts, strconv.FormatUint(value, 10))
	}
	for _, p := range sel.ledgers {
		parts = append(parts, strconv.FormatUint(p.Revision(), 10))
	}
	return strings.Join(parts, "."), nil
}

// sessions lists the sessions with usage the filter selects, with all of it
// added up.
func (s *Server) sessions(ctx context.Context, data *store.Store, filter model.Filter, sel selection) (sessionList, error) {
	revision, err := s.revision(ctx, data, sel)
	if err != nil {
		return sessionList{}, err
	}
	names := []string{}
	for _, p := range sel.ledgers {
		names = append(names, p.Name)
	}
	encoded, err := json.Marshal([]any{revision, sel.codex, names, filter})
	if err != nil {
		return sessionList{}, err
	}
	key := string(encoded)
	return s.sessionCache.load(key, func() (sessionList, error) {
		out := sessionList{key: key, revision: revision, rows: []store.SessionRow{}, owners: map[string]*ledger.Provider{}}
		if sel.codex {
			if out.rows, err = data.Sessions(ctx, filter); err != nil {
				return out, err
			}
		}
		for _, p := range sel.ledgers {
			for _, row := range p.Sessions(p.Select(filter, s.location())) {
				out.owners[row.SessionID] = p
				out.rows = append(out.rows, row)
			}
		}
		ledger.SortSessions(out.rows)
		for i := range out.rows {
			out.rows[i].Title = shortTitle(out.rows[i].Title)
		}
		return out, nil
	})
}

// shortTitle keeps a session whose title is a whole prompt from filling the
// answer.
func shortTitle(title string) string {
	const limit = 240
	runes := []rune(title)
	if len(runes) <= limit {
		return title
	}
	return strings.TrimSpace(string(runes[:limit])) + "…"
}

// prices estimates what the filtered usage of some sessions costs, each by the
// rules of its own source. One without any costs zero.
func (s *Server) prices(ctx context.Context, data *store.Store, filter model.Filter, list sessionList, ids []string) (map[string]pricing.Estimate, error) {
	overrides, err := s.LoadPricingOverrides()
	if err != nil {
		return nil, err
	}
	key, err := json.Marshal([]any{list.key, overrides, ids})
	if err != nil {
		return nil, err
	}
	return s.estimateCache.load(string(key), func() (map[string]pricing.Estimate, error) {
		builders := make(map[string]*pricing.Builder, len(ids))
		var codex []string
		owners := map[*ledger.Provider]bool{}
		for _, id := range ids {
			builders[id] = pricing.NewBuilder(overrides, data.Location())
			if owner := list.owners[id]; owner != nil {
				owners[owner] = true
			} else {
				codex = append(codex, id)
			}
		}
		for chunk := range slices.Chunk(codex, 500) {
			if err := data.WalkSessionPricingAggregates(ctx, filter, chunk, func(event model.UsageEvent, long bool) error {
				return builders[event.SessionID].Add(event, long)
			}); err != nil {
				return nil, err
			}
		}
		for owner := range owners {
			bySession := map[string][]ledger.Entry{}
			for _, e := range owner.Select(filter, s.location()) {
				if builders[e.Session] != nil {
					bySession[e.Session] = append(bySession[e.Session], e)
				}
			}
			for id, entries := range bySession {
				if err := s.addCosts(builders[id], owner, entries); err != nil {
					return nil, err
				}
			}
		}
		out := make(map[string]pricing.Estimate, len(builders))
		for id, builder := range builders {
			out[id] = builder.Report().Summary
		}
		return out, nil
	})
}

type sessionEstimate struct {
	SessionID string           `json:"session_id"`
	Estimate  pricing.Estimate `json:"estimate"`
}

// sessionPage lists sessions, and sessionEstimates what the same page of them
// costs, which takes longer. Both give the revision they were read at, so the
// page can tell that an estimate is of a newer list than the one it shows.
func (s *Server) sessionPage(_ http.ResponseWriter, r *http.Request) (any, error) {
	return s.readSessions(r, func(_ *store.Store, _ model.Filter, _ sessionList, rows []store.SessionRow) (any, error) {
		return rows, nil
	})
}

func (s *Server) sessionEstimates(_ http.ResponseWriter, r *http.Request) (any, error) {
	return s.readSessions(r, func(data *store.Store, filter model.Filter, list sessionList, rows []store.SessionRow) (any, error) {
		ids := make([]string, len(rows))
		for i, row := range rows {
			ids[i] = row.SessionID
		}
		prices, err := s.prices(r.Context(), data, filter, list, ids)
		out := make([]sessionEstimate, len(ids))
		for i, id := range ids {
			out[i] = sessionEstimate{SessionID: id, Estimate: prices[id]}
		}
		return out, err
	})
}

func (s *Server) readSessions(r *http.Request, items func(*store.Store, model.Filter, sessionList, []store.SessionRow) (any, error)) (any, error) {
	filter, sel, err := s.request(r)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = s.Store.ReadSnapshot(r.Context(), func(data *store.Store) error {
		list, err := s.sessions(r.Context(), data, filter, sel)
		if err != nil {
			return err
		}
		from, to := page(r.URL.Query(), len(list.rows), 500)
		found, err := items(data, filter, list, list.rows[from:to])
		out = map[string]any{"items": found, "count": len(list.rows), "data_revision": list.revision}
		return err
	})
	return out, err
}

// page is the part of a list a request asks for.
func page(query url.Values, length, most int) (from, to int) {
	from = min(number(query, "offset", 0, math.MaxInt), length)
	return from, min(from+number(query, "limit", min(100, most), most), length)
}
