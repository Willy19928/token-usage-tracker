package usage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A turn record longer than the read buffer, such as a turn_context carrying
// long instructions, still marks its turn: its later fragments do not undo
// what its start said. Lines the scanner does not use are passed over, and a
// last line still being written waits.
func TestRecordsKeepLongTurnLines(t *testing.T) {
	other := `{"timestamp":"2026-11-08T06:00:01Z","type":"response_item","payload":{}}` + "\n"
	turn := `{"timestamp":"2026-11-08T06:00:00Z","type":"turn_context","payload":{"turn_id":"t1","instructions":"` +
		strings.Repeat("x", 600<<10) + `"}}`
	path := filepath.Join(t.TempDir(), "rollout-a.jsonl")
	if err := os.WriteFile(path, []byte(other+turn+"\n"+other+`{"type":"turn_con`), 0600); err != nil {
		t.Fatal(err)
	}
	records, err := OpenRecords(context.Background(), path, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer records.Close()
	if !records.Next() || string(records.Line) != turn || records.TooLarge || records.Start != int64(len(other)) {
		t.Fatalf("turn line: %d bytes kept from %d, %v", len(records.Line), records.Start, records.Err)
	}
	if records.Next() || records.Err != nil || !records.Partial || records.Offset != int64(2*len(other)+len(turn)+1) {
		t.Fatalf("end: offset %d, partial %v, %v", records.Offset, records.Partial, records.Err)
	}
}
