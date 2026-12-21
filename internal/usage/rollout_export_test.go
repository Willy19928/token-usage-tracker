package usage

import (
	"bufio"
	"strings"
	"testing"
)

// A turn record longer than the read buffer, such as a turn_context carrying
// long instructions, still marks its turn: its later fragments do not undo
// what its start said.
func TestReadRecordKeepsLongTurnLines(t *testing.T) {
	turn := `{"timestamp":"2026-11-08T06:00:00Z","type":"turn_context","payload":{"turn_id":"t1","instructions":"` +
		strings.Repeat("x", 600<<10) + `"}}` + "\n"
	other := `{"timestamp":"2026-11-08T06:00:01Z","type":"response_item","payload":{}}` + "\n"
	reader := bufio.NewReaderSize(strings.NewReader(turn+other), 256<<10)
	line, consumed, complete, err := ReadRecord(reader)
	if err != nil || !complete || string(line)+"\n" != turn || consumed != int64(len(turn)) {
		t.Fatalf("turn line: %d bytes kept, consumed %d, complete %v, %v", len(line), consumed, complete, err)
	}
	line, consumed, complete, err = ReadRecord(reader)
	if err != nil || !complete || len(line) != 0 || consumed != int64(len(other)) {
		t.Fatalf("other line: %q, consumed %d, complete %v, %v", line, consumed, complete, err)
	}
}
