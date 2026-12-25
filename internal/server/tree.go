package server

import (
	"net/http"
	"sort"

	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
	"tokenusage/internal/store"
)

// taskNode is a session with the ones it started below it.
type taskNode struct {
	store.SessionRow
	ParentID           string           `json:"parent_id,omitempty"`
	Depth              int              `json:"depth"`
	Children           int              `json:"children"`
	ContextOnly        bool             `json:"context_only"`
	RelationshipStatus string           `json:"relationship_status,omitempty"`
	SubtreeUsage       model.TokenUsage `json:"subtree_usage"`
	SubtreeModes       model.ModeUsage  `json:"subtree_modes"`
	Estimate           pricing.Estimate `json:"estimate"`
}

// buildTaskTree retains ancestors as context-only nodes under filters. Invalid
// edges become visible roots; no guessed ownership and no recursive traversal.
func buildTaskTree(rows []store.SessionRow, metadata map[string]model.SessionInfo) (map[string]*taskNode, map[string][]string, []string) {
	nodes := map[string]*taskNode{}
	for _, row := range rows {
		meta := metadata[row.SessionID]
		row.ParentSessionID, row.ForkedFromID = meta.ParentSessionID, meta.ForkedFromID
		nodes[row.SessionID] = &taskNode{SessionRow: row, ParentID: meta.ParentSessionID, SubtreeUsage: row.Usage, SubtreeModes: row.Modes}
	}
	for _, row := range rows {
		id := nodes[row.SessionID].ParentID
		for id != "" {
			if _, ok := nodes[id]; ok {
				break
			}
			meta, ok := metadata[id]
			if !ok {
				break
			}
			nodes[id] = &taskNode{SessionRow: store.SessionRow{SessionInfo: meta}, ParentID: meta.ParentSessionID, ContextOnly: true}
			id = meta.ParentSessionID
		}
	}
	ids := make([]string, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	visited := map[string]bool{}
	for _, start := range ids {
		path := []string{}
		active := map[string]bool{}
		for id := start; id != "" && !visited[id]; {
			n := nodes[id]
			if n == nil {
				break
			}
			if active[id] {
				n.ParentID = ""
				n.RelationshipStatus = "cycle"
				break
			}
			active[id] = true
			path = append(path, id)
			if n.ParentID != "" && nodes[n.ParentID] == nil {
				n.ParentID = ""
				n.RelationshipStatus = "missing_parent"
			}
			id = n.ParentID
		}
		for _, id := range path {
			visited[id] = true
		}
	}
	children := map[string][]string{}
	for _, id := range ids {
		n := nodes[id]
		children[n.ParentID] = append(children[n.ParentID], id)
	}
	order := []string{}
	stack := append([]string{}, children[""]...)
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		order = append(order, id)
		stack = append(stack, children[id]...)
	}
	for i := len(order) - 1; i >= 0; i-- {
		n := nodes[order[i]]
		n.Children = len(children[n.SessionID])
		if p := nodes[n.ParentID]; p != nil {
			p.SubtreeUsage = p.SubtreeUsage.Add(n.SubtreeUsage)
			p.SubtreeModes.Fast = p.SubtreeModes.Fast.Add(n.SubtreeModes.Fast)
			p.SubtreeModes.Unknown = p.SubtreeModes.Unknown.Add(n.SubtreeModes.Unknown)
			p.SubtreeModes.Complete(p.SubtreeUsage)
			if n.LastUsage.After(p.LastUsage) {
				p.LastUsage = n.LastUsage
			}
		}
	}
	for _, siblings := range children {
		sort.Slice(siblings, func(i, j int) bool {
			a, b := nodes[siblings[i]], nodes[siblings[j]]
			if a.LastUsage.Equal(b.LastUsage) {
				return a.SessionID < b.SessionID
			}
			return a.LastUsage.After(b.LastUsage)
		})
	}
	return nodes, children, children[""]
}

func (s *Server) sessionTree(_ http.ResponseWriter, r *http.Request) (any, error) {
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
		metadata, err := data.SessionRelationships(r.Context())
		if err != nil {
			return err
		}
		nodes, children, roots := buildTaskTree(list.rows, metadata)
		from, to := page(r.URL.Query(), len(roots), 100)
		items := []*taskNode{}
		ids := []string{}
		var add func(siblings []string, depth int)
		add = func(siblings []string, depth int) {
			for _, id := range siblings {
				node := nodes[id]
				node.Depth, node.Title = depth, shortTitle(node.Title)
				items, ids = append(items, node), append(ids, id)
				add(children[id], depth+1)
			}
		}
		add(roots[from:to], 0)
		prices, err := s.prices(r.Context(), data, filter, list, ids)
		for _, node := range items {
			node.Estimate = prices[node.SessionID]
		}
		out = map[string]any{"items": items, "root_count": len(roots), "data_revision": list.revision}
		return err
	})
	return out, err
}
