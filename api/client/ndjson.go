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

// DetailCursorTrailer is the final NDJSON line of a diff-review detail
// output, carrying the pagination cursor so it is never dropped (the same
// rule CellCursorTrailer applies to cell lists). NextCursor is nil when the
// page is the last.
type DetailCursorTrailer struct {
	SchemaVersion int     `json:"schemaVersion"`
	Kind          string  `json:"kind"`
	NextCursor    *string `json:"nextCursor"`
}

// DetailCursorTrailerKind is the kind value of the diff-review cursor
// trailer line.
const DetailCursorTrailerKind = "diff-detail-cursor"

// WriteDetailNDJSON renders one page (or a collected walk) of diff-review
// value details as NDJSON: each DiffDetail is one compact JSON line,
// followed by exactly one DetailCursorTrailer line carrying the pagination
// cursor. It mirrors WriteCellNDJSON's framing contract (buffered writer,
// flushed before returning) so the diff-review NDJSON shape is defined once
// in the public client and testable by the conformance suite against the
// real server (P4-009, CLT-004). It is implemented on top of
// DetailNDJSONWriter so the streaming walk path and the one-shot path emit
// byte-identical framing.
func WriteDetailNDJSON(w io.Writer, details []DiffDetail, nextCursor *string) error {
	stream := NewDetailNDJSONWriter(w)
	if err := stream.WritePage(details); err != nil {
		return err
	}
	return stream.WriteTrailer(nextCursor)
}

// DetailNDJSONWriter streams diff-review value details as NDJSON incrementally
// (P4-009 fix round H-1): each WritePage encodes that page's details as one
// compact JSON line each and FLUSHES, so a long --all walk emits durable
// output per page instead of buffering the entire result set in memory
// (peak allocation stays independent of the total result size). WriteTrailer
// encodes the single final cursor-trailer line — exactly one per stream, at
// exhaustion — preserving the WriteDetailNDJSON framing contract byte-for-byte.
// A mid-walk failure simply stops calling WritePage: the pages already
// written remain durable on the wire.
type DetailNDJSONWriter struct {
	buffered *bufio.Writer
	encoder  *json.Encoder
}

// NewDetailNDJSONWriter begins one NDJSON detail stream on w.
func NewDetailNDJSONWriter(w io.Writer) *DetailNDJSONWriter {
	buffered := bufio.NewWriter(w)
	return &DetailNDJSONWriter{buffered: buffered, encoder: json.NewEncoder(buffered)}
}

// WritePage encodes one page of details as NDJSON lines and flushes, making
// the page durable before the next page is fetched.
func (d *DetailNDJSONWriter) WritePage(details []DiffDetail) error {
	for _, detail := range details {
		if err := d.encoder.Encode(detail); err != nil {
			return &Error{Code: CodeLocalInternalError, Message: "could not encode an NDJSON detail line", err: err}
		}
	}
	if err := d.buffered.Flush(); err != nil {
		return &Error{Code: CodeLocalInternalError, Message: "could not write the NDJSON output", err: err}
	}
	return nil
}

// WriteTrailer encodes the single final cursor-trailer line and flushes. It
// must be called exactly once per stream, at exhaustion (nextCursor nil) or
// to carry the continuation cursor of a single-page render.
func (d *DetailNDJSONWriter) WriteTrailer(nextCursor *string) error {
	if err := d.encoder.Encode(DetailCursorTrailer{SchemaVersion: 1, Kind: DetailCursorTrailerKind, NextCursor: nextCursor}); err != nil {
		return &Error{Code: CodeLocalInternalError, Message: "could not encode the NDJSON cursor trailer", err: err}
	}
	if err := d.buffered.Flush(); err != nil {
		return &Error{Code: CodeLocalInternalError, Message: "could not write the NDJSON output", err: err}
	}
	return nil
}
