package client

import (
	"bufio"
	"encoding/json"
	"io"
)

// NDJSON output framing for translation cell lists (CLT-004 stable output).
// This lives in the public client — not the CLI command layer — so the
// framing contract is testable by the conformance suite against the real
// server (round-1 UX minor 8 / Spec minor m7: the former CLI-only rendering
// had no through-client NDJSON evidence).

// CellCursorTrailer is the final NDJSON line of a cell-list output, carrying
// the pagination cursor so it is never dropped (round-1 UX minor 4). NextCursor
// is nil when the page is the last.
type CellCursorTrailer struct {
	SchemaVersion int     `json:"schemaVersion"`
	Kind          string  `json:"kind"`
	NextCursor    *string `json:"nextCursor"`
}

// CellCursorTrailerKind is the kind value of the cursor trailer line.
const CellCursorTrailerKind = "translation-cell-cursor"

// WriteCellNDJSON renders one page of translation cells as NDJSON: each cell
// is one compact JSON line, followed by exactly one CellCursorTrailer line
// carrying the pagination cursor. The output is buffered through a
// bufio.Writer (round-1 MAJOR-7: unbuffered per-line writes measured ~173x
// slower) and takes []Cell directly (round-1 Perf minor 2: no []any boxing).
//
// The writer is flushed before returning; a flush failure is reported.
func WriteCellNDJSON(w io.Writer, cells []Cell, nextCursor *string) error {
	buffered := bufio.NewWriter(w)
	encoder := json.NewEncoder(buffered)
	for _, cell := range cells {
		if err := encoder.Encode(cell); err != nil {
			return &Error{Code: CodeLocalInternalError, Message: "could not encode an NDJSON cell line", err: err}
		}
	}
	if err := encoder.Encode(CellCursorTrailer{SchemaVersion: 1, Kind: CellCursorTrailerKind, NextCursor: nextCursor}); err != nil {
		return &Error{Code: CodeLocalInternalError, Message: "could not encode the NDJSON cursor trailer", err: err}
	}
	if err := buffered.Flush(); err != nil {
		// A flush failure (e.g. a broken pipe on stdout) is a local I/O
		// failure, not a network/transport error (round-2 NEW-m4a).
		return &Error{Code: CodeLocalInternalError, Message: "could not write the NDJSON output", err: err}
	}
	return nil
}
