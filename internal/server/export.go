package server

import (
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/model"
)

// exportColumns are the columns of a CSV export.
var exportColumns = []struct {
	name  string
	value func(model.UsageEvent) string
}{
	{"timestamp", func(e model.UsageEvent) string {
		if e.Timestamp.IsZero() {
			return ""
		}
		return e.Timestamp.Format(time.RFC3339Nano)
	}},
	{"machine_id", func(e model.UsageEvent) string { return CSVText(e.MachineID) }},
	{"session_id", func(e model.UsageEvent) string { return CSVText(e.SessionID) }},
	{"turn_id", func(e model.UsageEvent) string { return CSVText(e.TurnID) }},
	{"model", func(e model.UsageEvent) string { return CSVText(e.Model) }},
	{"source", func(e model.UsageEvent) string { return CSVText(e.Source) }},
	{"agent_type", func(e model.UsageEvent) string { return CSVText(e.AgentType) }},
	{"project_path", func(e model.UsageEvent) string { return CSVText(e.ProjectPath) }},
	{"thread_title", func(e model.UsageEvent) string { return CSVText(e.ThreadTitle) }},
	{"input", func(e model.UsageEvent) string { return strconv.FormatInt(e.Usage.Input, 10) }},
	{"cached_input", func(e model.UsageEvent) string { return strconv.FormatInt(e.Usage.CachedInput, 10) }},
	{"cache_write_input", func(e model.UsageEvent) string { return strconv.FormatInt(e.Usage.CacheWriteInput, 10) }},
	{"output", func(e model.UsageEvent) string { return strconv.FormatInt(e.Usage.Output, 10) }},
	{"reasoning_output", func(e model.UsageEvent) string { return strconv.FormatInt(e.Usage.ReasoningOutput, 10) }},
	{"total", func(e model.UsageEvent) string { return strconv.FormatInt(e.Usage.Total, 10) }},
	{"provenance", func(e model.UsageEvent) string { return CSVText(e.Provenance) }},
	{"confidence", func(e model.UsageEvent) string { return CSVText(e.Confidence) }},
	{"codex_home", func(e model.UsageEvent) string { return CSVText(e.CodexHome) }},
	{"service_mode", func(e model.UsageEvent) string { return CSVText(e.ServiceMode.ServiceMode) }},
	{"service_tier", func(e model.UsageEvent) string { return CSVText(e.ServiceTier) }},
	{"mode_source", func(e model.UsageEvent) string { return CSVText(e.ModeSource) }},
	{"mode_assumed", func(e model.UsageEvent) string { return strconv.FormatBool(e.ModeAssumed) }},
}

// CSVText keeps a spreadsheet from reading a text cell as a formula.
func CSVText(value string) string {
	if value != "" && strings.ContainsRune("=+-@\t\r", rune(value[0])) {
		return "'" + value
	}
	return value
}

func (s *Server) export(w http.ResponseWriter, r *http.Request) (any, error) {
	filter, sel, err := s.request(r)
	if err != nil {
		return nil, err
	}
	format := cmp.Or(strings.ToLower(r.URL.Query().Get("format")), "json")
	write, mediaType := writeJSONExport, "application/json"
	switch format {
	case "json":
	case "csv":
		write, mediaType = writeCSVExport, "text/csv"
	default:
		return nil, badRequest("format 只能是 json 或 csv")
	}
	allowLongResponse(w)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", mediaType+"; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="token-usage-%s.%s"`, time.Now().Format("20060102-150405"), format))
	if err := write(w, func(each func(model.UsageEvent) error) error { return s.walkEvents(r.Context(), filter, sel, each) }); err != nil {
		// Part of the file may be sent already. Breaking the connection is what
		// tells the browser that the download is not complete.
		log.Printf("export: %v", err)
		panic(http.ErrAbortHandler)
	}
	return nil, nil
}

// walkEvents goes through the requests of each source, the newest first.
func (s *Server) walkEvents(ctx context.Context, filter model.Filter, sel selection, each func(model.UsageEvent) error) error {
	if sel.codex {
		if err := s.Store.WalkEvents(ctx, filter, each); err != nil {
			return err
		}
	}
	machine := s.Store.Machine().ID
	for _, p := range sel.ledgers {
		for _, entry := range slices.Backward(p.Select(filter, s.location())) {
			if err := each(p.Event(entry, machine, s.location())); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeCSVExport(w io.Writer, walk func(func(model.UsageEvent) error) error) error {
	// The mark at the start tells a spreadsheet that the text is UTF-8.
	if _, err := io.WriteString(w, "\ufeff"); err != nil {
		return err
	}
	writer := csv.NewWriter(w)
	cells := make([]string, len(exportColumns))
	for i, column := range exportColumns {
		cells[i] = column.name
	}
	if err := writer.Write(cells); err != nil {
		return err
	}
	if err := walk(func(event model.UsageEvent) error {
		for i, column := range exportColumns {
			cells[i] = column.value(event)
		}
		return writer.Write(cells)
	}); err != nil {
		return err
	}
	writer.Flush()
	return writer.Error()
}

func writeJSONExport(w io.Writer, walk func(func(model.UsageEvent) error) error) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	separator := "[\n"
	if err := walk(func(event model.UsageEvent) error {
		if _, err := io.WriteString(w, separator); err != nil {
			return err
		}
		separator = ",\n"
		return encoder.Encode(event)
	}); err != nil {
		return err
	}
	end := "]\n"
	if separator == "[\n" {
		end = "[\n]\n"
	}
	_, err := io.WriteString(w, end)
	return err
}
