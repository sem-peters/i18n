package client

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestWriteCellNDJSONFraming(t *testing.T) {
	cursor := "cursor-abc"
	cells := []Cell{
		{NamespaceSlug: "ns", TranslationKey: "a", Locale: "en", Value: stringPtr("1"), ValueRevision: "1"},
		{NamespaceSlug: "ns", TranslationKey: "b", Locale: "en", Value: nil, ValueRevision: "0"},
	}
	var buffer bytes.Buffer
	if err := WriteCellNDJSON(&buffer, cells, &cursor); err != nil {
		t.Fatalf("WriteCellNDJSON: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(buffer.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("NDJSON lines = %d, want 3 (2 cells + cursor trailer): %q", len(lines), buffer.String())
	}
	// Each cell line is compact, valid JSON.
	for i, line := range lines[:2] {
		var cell Cell
		if err := json.Unmarshal([]byte(line), &cell); err != nil {
			t.Fatalf("cell line %d is not valid JSON: %v", i, err)
		}
	}
	// The trailer carries the cursor (UX minor 4: never dropped).
	var trailer CellCursorTrailer
	if err := json.Unmarshal([]byte(lines[2]), &trailer); err != nil {
		t.Fatalf("trailer line is not valid JSON: %v", err)
	}
	if trailer.Kind != CellCursorTrailerKind {
		t.Errorf("trailer kind = %q, want %q", trailer.Kind, CellCursorTrailerKind)
	}
	if trailer.NextCursor == nil || *trailer.NextCursor != cursor {
		t.Errorf("trailer nextCursor = %v, want %q", trailer.NextCursor, cursor)
	}
	if trailer.SchemaVersion != 1 {
		t.Errorf("trailer schemaVersion = %d, want 1", trailer.SchemaVersion)
	}
}

func TestWriteCellNDJSONExhaustedCursorIsExplicitNull(t *testing.T) {
	var buffer bytes.Buffer
	if err := WriteCellNDJSON(&buffer, []Cell{{NamespaceSlug: "ns", TranslationKey: "a", Locale: "en", ValueRevision: "0"}}, nil); err != nil {
		t.Fatalf("WriteCellNDJSON: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(buffer.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("NDJSON lines = %d, want 2", len(lines))
	}
	// The trailer must carry an explicit "nextCursor": null (present, not omitted).
	var trailer map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &trailer); err != nil {
		t.Fatalf("trailer is not valid JSON: %v", err)
	}
	cursor, present := trailer["nextCursor"]
	if !present {
		t.Error("trailer nextCursor is omitted; want an explicit null")
	}
	if cursor != nil {
		t.Errorf("trailer nextCursor = %v, want nil", cursor)
	}
}

func TestWriteCellNDJSONEmptyListStillEmitsTrailer(t *testing.T) {
	var buffer bytes.Buffer
	if err := WriteCellNDJSON(&buffer, nil, nil); err != nil {
		t.Fatalf("WriteCellNDJSON: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(buffer.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("empty list NDJSON lines = %d, want 1 (trailer only)", len(lines))
	}
	var trailer CellCursorTrailer
	if err := json.Unmarshal([]byte(lines[0]), &trailer); err != nil {
		t.Fatalf("trailer is not valid JSON: %v", err)
	}
	if trailer.Kind != CellCursorTrailerKind {
		t.Errorf("trailer kind = %q", trailer.Kind)
	}
}

// MAJOR-7: the writer buffers through bufio.Writer. This test pins that the
// framing goes through a single buffered flush by using a writer that counts
// Write calls — a buffered writer collapses many line writes into few underlying
// writes.
func TestWriteCellNDJSONBuffersWrites(t *testing.T) {
	cells := make([]Cell, 500)
	for i := range cells {
		cells[i] = Cell{NamespaceSlug: "ns", TranslationKey: "key", Locale: "en", ValueRevision: "0"}
	}
	counter := &countingWriter{}
	if err := WriteCellNDJSON(counter, cells, nil); err != nil {
		t.Fatalf("WriteCellNDJSON: %v", err)
	}
	// 501 lines (500 cells + trailer) through a bufio.Writer must collapse to
	// far fewer underlying Write calls than lines.
	if counter.writes >= 501 {
		t.Errorf("underlying Write calls = %d for 501 lines; want buffering to collapse them", counter.writes)
	}
	if counter.writes == 0 {
		t.Error("no writes recorded")
	}
}

type countingWriter struct {
	writes int
	buf    bytes.Buffer
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes++
	return w.buf.Write(p)
}

// stringPtr returns a pointer to one string literal.
func stringPtr(value string) *string { return &value }
