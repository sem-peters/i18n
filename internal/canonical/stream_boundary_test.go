package canonical_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/sempeters/i18n/benchmark/datasetadapter"
	canonical "github.com/sempeters/i18n/internal/canonical"
)

type independentChunkReader struct {
	data []byte
	max  int
}

func (reader *independentChunkReader) Read(buffer []byte) (int, error) {
	if len(reader.data) == 0 {
		return 0, io.EOF
	}
	if len(buffer) == 0 {
		return 0, nil
	}
	limit := reader.max
	if limit <= 0 {
		limit = 1
	}
	if limit > len(buffer) {
		limit = len(buffer)
	}
	if limit > len(reader.data) {
		limit = len(reader.data)
	}
	copy(buffer, reader.data[:limit])
	reader.data = reader.data[limit:]
	return limit, nil
}

type independentErrorReader struct {
	data []byte
	err  error
}

func (reader *independentErrorReader) Read(buffer []byte) (int, error) {
	if len(reader.data) != 0 {
		count := copy(buffer, reader.data)
		reader.data = reader.data[count:]
		return count, nil
	}
	return 0, reader.err
}

type independentCancelReader struct {
	data     []byte
	cancel   context.CancelFunc
	canceled bool
}

func (reader *independentCancelReader) Read(buffer []byte) (int, error) {
	if !reader.canceled {
		reader.canceled = true
		reader.cancel()
	}
	if len(reader.data) == 0 {
		return 0, io.EOF
	}
	limit := 64 * 1024
	if limit > len(buffer) {
		limit = len(buffer)
	}
	if limit > len(reader.data) {
		limit = len(reader.data)
	}
	copy(buffer, reader.data[:limit])
	reader.data = reader.data[limit:]
	return limit, nil
}

type independentWriterFunc func([]byte) (int, error)

func (writer independentWriterFunc) Write(buffer []byte) (int, error) {
	return writer(buffer)
}

func independentFrame(records ...[]byte) []byte {
	var framed []byte
	for _, record := range records {
		framed = append(framed, record...)
		framed = append(framed, '\n')
	}
	return framed
}

func independentPayloadHash(records ...[]byte) string {
	var payload []byte
	for _, record := range records {
		payload = binary.BigEndian.AppendUint32(payload, uint32(len(record)))
		payload = append(payload, record...)
	}
	return independentDigest(payload)
}

// These two builders emit only the fixed ASCII snapshot shape used here. Their
// output is anchored to literal goldens below; production Marshal is not used.
func independentNDJSONHeader(locales []string, namespace *string, namespaces []string, structureRevision string) []byte {
	var record strings.Builder
	record.WriteString(`{"kind":"snapshot-ndjson-header","locales":`)
	independentWriteArray(&record, locales)
	record.WriteString(`,"namespace":`)
	if namespace == nil {
		record.WriteString("null")
	} else {
		record.WriteString(strconv.Quote(*namespace))
	}
	record.WriteString(`,"namespaces":`)
	independentWriteArray(&record, namespaces)
	record.WriteString(`,"revisionVector":{"contentRevision":"42","exportStructureHash":`)
	record.WriteString(strconv.Quote(independentStructureHash(locales, namespaces)))
	record.WriteString(`,"structureRevision":`)
	record.WriteString(strconv.Quote(structureRevision))
	record.WriteString(`},"schemaVersion":1,"target":{"application":"acme","environment":"prod"}}`)
	return []byte(record.String())
}

func independentNDJSONKey(namespace, key string) []byte {
	record := `{"key":` + strconv.Quote(key) +
		`,"kind":"snapshot-ndjson-key","namespace":` + strconv.Quote(namespace) +
		`,"revisions":{"en":"1","fr":"0"},"schemaVersion":1,"values":{"en":"Hello","fr":null}}`
	return []byte(record)
}

func TestIndependentNDJSONFixedHashAnchors(t *testing.T) {
	raw := []byte("{}\n")
	calls := 0
	hashes, err := canonical.ReadNDJSON(context.Background(), bytes.NewReader(raw), 0, func(_ context.Context, record uint64, rawRecord []byte, object canonical.Object) error {
		calls++
		if record != 1 || !bytes.Equal(rawRecord, []byte("{}")) || len(object) != 0 {
			t.Errorf("handler record = %d, %q, %#v", record, rawRecord, object)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	lengthPrefixed := []byte{0, 0, 0, 2, '{', '}'}
	want := canonical.NDJSONHashes{
		PayloadSHA256:        independentEmptyObjectPayloadSHA256,
		RepresentationSHA256: independentEmptyObjectLFSHA256,
		RecordCount:          1,
		ByteCount:            3,
	}
	if independentDigest(lengthPrefixed) != independentEmptyObjectPayloadSHA256 || independentDigest(raw) != independentEmptyObjectLFSHA256 {
		t.Fatal("supplied empty-object NDJSON anchors do not match direct crypto/sha256")
	}
	if calls != 1 || !reflect.DeepEqual(hashes, want) {
		t.Fatalf("hashes = %+v, calls %d; want %+v", hashes, calls, want)
	}
}

func TestIndependentNDJSONMultipleRecordHashDomain(t *testing.T) {
	first := []byte("{}")
	second := []byte(`{"a":1}`)
	raw := independentFrame(first, second)
	hashes, err := canonical.ReadNDJSON(context.Background(), bytes.NewReader(raw), len(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := canonical.NDJSONHashes{
		PayloadSHA256:        independentPayloadHash(first, second),
		RepresentationSHA256: independentDigest(raw),
		RecordCount:          2,
		ByteCount:            int64(len(raw)),
	}
	if !reflect.DeepEqual(hashes, want) {
		t.Fatalf("hashes = %+v, want independent %+v", hashes, want)
	}
	if hashes.PayloadSHA256 == hashes.RepresentationSHA256 {
		t.Fatal("payload and representation hash domains were conflated")
	}
}

func TestIndependentNDJSONRecordSizeBoundaries(t *testing.T) {
	record := []byte(`{"k":"v"}`)
	exact := independentFrame(record)
	if _, err := canonical.ReadNDJSON(context.Background(), bytes.NewReader(exact), len(record), nil); err != nil {
		t.Fatalf("record at exact maxRecordBytes rejected: %v", err)
	}
	if _, err := canonical.ReadNDJSON(context.Background(), bytes.NewReader(exact), len(record)-1, nil); !errors.Is(err, canonical.ErrInvalidNDJSON) {
		t.Fatalf("record above maxRecordBytes error = %v", err)
	}
	tooLong := independentFrame([]byte(`{"k":"vv"}`))
	if len(tooLong) != len(exact)+1 {
		t.Fatal("invalid max+1 test fixture")
	}
	if _, err := canonical.ReadNDJSON(context.Background(), bytes.NewReader(tooLong), len(record), nil); !errors.Is(err, canonical.ErrInvalidNDJSON) {
		t.Fatalf("max+1 record error = %v", err)
	}
	if _, err := canonical.ReadNDJSON(context.Background(), bytes.NewReader(tooLong), len(record)+1, nil); err != nil {
		t.Fatalf("record at new exact max+1 limit rejected: %v", err)
	}

	unicodeRecord := []byte(`{"k":"é"}`)
	unicodeRaw := independentFrame(unicodeRecord)
	if _, err := canonical.ReadNDJSON(context.Background(), bytes.NewReader(unicodeRaw), len(unicodeRecord), nil); err != nil {
		t.Fatalf("UTF-8 record at byte limit rejected: %v", err)
	}
	if _, err := canonical.ReadNDJSON(context.Background(), bytes.NewReader(unicodeRaw), len(unicodeRecord)-1, nil); !errors.Is(err, canonical.ErrInvalidNDJSON) {
		t.Fatalf("UTF-8 record above byte limit error = %v", err)
	}

	// The addition of the framing LF must not overflow a typed int limit.
	maxInt := int(^uint(0) >> 1)
	if _, err := canonical.ReadNDJSON(context.Background(), bytes.NewReader([]byte("{}\n")), maxInt, nil); err != nil {
		t.Errorf("small record rejected with MaxInt maxRecordBytes: %v", err)
	}
	for _, limit := range []int{0, -1} {
		if _, err := canonical.ReadNDJSON(context.Background(), bytes.NewReader([]byte("{}\n")), limit, nil); err != nil {
			t.Errorf("default limit %d rejected small record: %v", limit, err)
		}
	}
}

func TestIndependentNDJSONFragmentationAndChunkedReaders(t *testing.T) {
	value := strings.Repeat("x", 128*1024)
	record := []byte(`{"k":"` + value + `"}`)
	raw := independentFrame(record)
	want := canonical.NDJSONHashes{
		PayloadSHA256:        independentPayloadHash(record),
		RepresentationSHA256: independentDigest(raw),
		RecordCount:          1,
		ByteCount:            int64(len(raw)),
	}
	readers := []struct {
		name   string
		reader func() io.Reader
	}{
		{name: "buffer fragments", reader: func() io.Reader { return bytes.NewReader(raw) }},
		{name: "one byte chunks", reader: func() io.Reader { return &independentChunkReader{data: append([]byte(nil), raw...), max: 1} }},
		{name: "odd chunks", reader: func() io.Reader { return &independentChunkReader{data: append([]byte(nil), raw...), max: 97} }},
		{name: "64KiB minus one", reader: func() io.Reader { return &independentChunkReader{data: append([]byte(nil), raw...), max: 65535} }},
		{name: "64KiB", reader: func() io.Reader { return &independentChunkReader{data: append([]byte(nil), raw...), max: 65536} }},
		{name: "64KiB plus one", reader: func() io.Reader { return &independentChunkReader{data: append([]byte(nil), raw...), max: 65537} }},
	}
	for _, test := range readers {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			hashes, err := canonical.ReadNDJSON(context.Background(), test.reader(), len(record), func(_ context.Context, index uint64, got []byte, object canonical.Object) error {
				calls++
				if index != 1 || !bytes.Equal(got, record) || object["k"] != value {
					t.Errorf("fragmented handler record changed: index %d, bytes %d", index, len(got))
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if calls != 1 || !reflect.DeepEqual(hashes, want) {
				t.Fatalf("hashes = %+v, calls %d; want %+v", hashes, calls, want)
			}
		})
	}
	chunked := &independentChunkReader{data: append([]byte(nil), raw...), max: 97}
	if _, err := canonical.ReadNDJSON(context.Background(), chunked, len(record)-1, nil); !errors.Is(err, canonical.ErrInvalidNDJSON) {
		t.Fatalf("fragmented max-1 limit error = %v", err)
	}
}

func TestIndependentNDJSONCancellation(t *testing.T) {
	t.Run("pre-canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		reader := &independentChunkReader{data: []byte("{}\n"), max: 1}
		calls := 0
		_, err := canonical.ReadNDJSON(ctx, reader, 0, func(context.Context, uint64, []byte, canonical.Object) error {
			calls++
			return nil
		})
		if !errors.Is(err, context.Canceled) || calls != 0 || len(reader.data) != 3 {
			t.Fatalf("error = %v, calls %d, unread %d", err, calls, len(reader.data))
		}
	})
	t.Run("cancel during fragmented read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		record := []byte(`{"k":"` + strings.Repeat("z", 128*1024) + `"}`)
		reader := &independentCancelReader{data: independentFrame(record), cancel: cancel}
		_, err := canonical.ReadNDJSON(ctx, reader, len(record), nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	})
	t.Run("cancel between records", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		_, err := canonical.ReadNDJSON(ctx, strings.NewReader("{}\n{}\n"), 0, func(context.Context, uint64, []byte, canonical.Object) error {
			calls++
			cancel()
			return nil
		})
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("error = %v, calls %d", err, calls)
		}
	})
}

func TestIndependentStreamErrorsAndShortWrites(t *testing.T) {
	sentinel := errors.New("independent sentinel stream failure")
	t.Run("representation reader error", func(t *testing.T) {
		reader := &independentErrorReader{data: []byte("abc"), err: sentinel}
		hash, count, err := canonical.RepresentationHash(reader)
		if !errors.Is(err, sentinel) || hash != "" || count != 3 {
			t.Fatalf("hash %q, count %d, error %v", hash, count, err)
		}
	})
	t.Run("NDJSON reader error", func(t *testing.T) {
		reader := &independentErrorReader{data: []byte("{}"), err: sentinel}
		calls := 0
		_, err := canonical.ReadNDJSON(context.Background(), reader, 0, func(context.Context, uint64, []byte, canonical.Object) error {
			calls++
			return nil
		})
		if !errors.Is(err, sentinel) || calls != 0 {
			t.Fatalf("error = %v, calls %d", err, calls)
		}
	})
	t.Run("handler error", func(t *testing.T) {
		calls := 0
		_, err := canonical.ReadNDJSON(context.Background(), strings.NewReader("{}\n{}\n"), 0, func(context.Context, uint64, []byte, canonical.Object) error {
			calls++
			return sentinel
		})
		if !errors.Is(err, sentinel) || calls != 1 {
			t.Fatalf("error = %v, calls %d", err, calls)
		}
	})
	t.Run("writer error", func(t *testing.T) {
		writer := independentWriterFunc(func([]byte) (int, error) { return 0, sentinel })
		if err := canonical.WriteNDJSONRecord(context.Background(), writer, canonical.Object{}); !errors.Is(err, sentinel) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("short write", func(t *testing.T) {
		writer := independentWriterFunc(func(buffer []byte) (int, error) { return len(buffer) - 1, nil })
		if err := canonical.WriteNDJSONRecord(context.Background(), writer, canonical.Object{}); !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("error = %v, want io.ErrShortWrite", err)
		}
	})
	t.Run("short write with writer error", func(t *testing.T) {
		writer := independentWriterFunc(func(buffer []byte) (int, error) { return len(buffer) - 1, sentinel })
		if err := canonical.WriteNDJSONRecord(context.Background(), writer, canonical.Object{}); !errors.Is(err, sentinel) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("canceled writer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		calls := 0
		writer := independentWriterFunc(func(buffer []byte) (int, error) { calls++; return len(buffer), nil })
		if err := canonical.WriteNDJSONRecord(ctx, writer, canonical.Object{}); !errors.Is(err, context.Canceled) || calls != 0 {
			t.Fatalf("error = %v, calls %d", err, calls)
		}
	})
	t.Run("nil stream endpoints", func(t *testing.T) {
		//nolint:staticcheck // Intentionally verify that ReadNDJSON rejects a nil context.
		if _, err := canonical.ReadNDJSON(nil, strings.NewReader("{}\n"), 0, nil); err == nil {
			t.Error("nil context accepted")
		}
		if _, err := canonical.ReadNDJSON(context.Background(), nil, 0, nil); err == nil {
			t.Error("nil reader accepted")
		}
		//nolint:staticcheck // Intentionally verify that WriteNDJSONRecord rejects a nil context.
		if err := canonical.WriteNDJSONRecord(nil, io.Discard, canonical.Object{}); err == nil {
			t.Error("nil writer context accepted")
		}
		if err := canonical.WriteNDJSONRecord(context.Background(), nil, canonical.Object{}); err == nil {
			t.Error("nil writer accepted")
		}
	})

	var success bytes.Buffer
	if err := canonical.WriteNDJSONRecord(context.Background(), &success, canonical.Object{}); err != nil || !bytes.Equal(success.Bytes(), []byte("{}\n")) {
		t.Fatalf("object write = %q, %v", success.Bytes(), err)
	}
	for _, value := range []any{nil, true, "x", canonical.Number("1"), []any{}} {
		var output bytes.Buffer
		if err := canonical.WriteNDJSONRecord(context.Background(), &output, value); err == nil {
			t.Errorf("non-object %T written as NDJSON record %q", value, output.Bytes())
		}
	}
}

func TestIndependentNDJSONFramingRejectsMalformedInput(t *testing.T) {
	invalid := [][]byte{
		{},
		[]byte("{}"),
		[]byte("\n"),
		[]byte("{}\n\n"),
		[]byte("{}\r\n"),
		append([]byte{0xef, 0xbb, 0xbf}, []byte("{}\n")...),
		[]byte("{} {}\n"),
		[]byte("null\n"),
		[]byte("[]\n"),
		[]byte("{\"a\":1,\"a\":2}\n"),
		[]byte("{ \"a\":1}\n"),
		[]byte("{}\n{}"),
	}
	for _, raw := range invalid {
		if _, err := canonical.ValidateNDJSON(raw); !errors.Is(err, canonical.ErrInvalidNDJSON) {
			t.Errorf("ValidateNDJSON(%q) error = %v", raw, err)
		}
	}
}

func TestIndependentSnapshotNDJSONGoldenAndEmptyNamespace(t *testing.T) {
	locales := []string{"en", "fr"}
	web := "web"
	header := independentNDJSONHeader(locales, &web, []string{"web"}, "7")
	key := independentNDJSONKey("web", "k")
	const headerGolden = `{"kind":"snapshot-ndjson-header","locales":["en","fr"],"namespace":"web","namespaces":["web"],"revisionVector":{"contentRevision":"42","exportStructureHash":"sha256:698deac867571267f1428974945507a06c6d8ae4e28b39549e988d6be16e5a91","structureRevision":"7"},"schemaVersion":1,"target":{"application":"acme","environment":"prod"}}`
	const keyGolden = `{"key":"k","kind":"snapshot-ndjson-key","namespace":"web","revisions":{"en":"1","fr":"0"},"schemaVersion":1,"values":{"en":"Hello","fr":null}}`
	if string(header) != headerGolden || string(key) != keyGolden {
		t.Fatalf("independent NDJSON golden construction changed\nheader: %s\nkey: %s", header, key)
	}
	raw := independentFrame(header, key)
	snapshot, hashes, err := canonical.DecodeSnapshotNDJSON(context.Background(), bytes.NewReader(raw), len(raw))
	if err != nil {
		t.Fatal(err)
	}
	if want := independentNamespacedSnapshot(); !reflect.DeepEqual(snapshot, want) {
		t.Fatalf("snapshot = %#v, want %#v", snapshot, want)
	}
	wantHashes := canonical.NDJSONHashes{
		PayloadSHA256:        independentPayloadHash(header, key),
		RepresentationSHA256: independentDigest(raw),
		RecordCount:          2,
		ByteCount:            int64(len(raw)),
	}
	if !reflect.DeepEqual(hashes, wantHashes) {
		t.Fatalf("hashes = %+v, want %+v", hashes, wantHashes)
	}

	empty := "empty"
	emptyHeader := independentNDJSONHeader(locales, &empty, []string{"empty"}, "7")
	if !bytes.Contains(emptyHeader, []byte(independentEmptyStructureSHA256)) {
		t.Fatalf("empty namespace header lacks fixed structure anchor: %s", emptyHeader)
	}
	emptySnapshot, emptyHashes, err := canonical.ParseSnapshotNDJSON(independentFrame(emptyHeader))
	if err != nil {
		t.Fatalf("declared empty namespace rejected: %v", err)
	}
	if emptySnapshot.Namespace == nil || *emptySnapshot.Namespace != "empty" || len(emptySnapshot.Namespaces) != 1 || emptySnapshot.Namespaces[0].Slug != "empty" || len(emptySnapshot.Namespaces[0].Keys) != 0 || emptyHashes.RecordCount != 1 {
		t.Fatalf("empty namespace changed: %+v, hashes %+v", emptySnapshot, emptyHashes)
	}

	sortedHeader := independentNDJSONHeader(locales, nil, []string{"empty", "web"}, "7")
	sortedRaw := independentFrame(sortedHeader, independentNDJSONKey("web", "a"), independentNDJSONKey("web", "b"))
	sortedSnapshot, _, err := canonical.ParseSnapshotNDJSON(sortedRaw)
	if err != nil {
		t.Fatalf("sorted namespaces/keys with declared empty namespace rejected: %v", err)
	}
	if len(sortedSnapshot.Namespaces) != 2 || len(sortedSnapshot.Namespaces[0].Keys) != 0 || len(sortedSnapshot.Namespaces[1].Keys) != 2 || sortedSnapshot.Namespaces[1].Keys[0].Key != "a" || sortedSnapshot.Namespaces[1].Keys[1].Key != "b" {
		t.Fatalf("sorted snapshot order changed: %+v", sortedSnapshot.Namespaces)
	}
}

func TestIndependentSnapshotNDJSONWrongHeadersScopesAndDuplicates(t *testing.T) {
	locales := []string{"en", "fr"}
	web := "web"
	header := independentNDJSONHeader(locales, &web, []string{"web"}, "7")
	key := independentNDJSONKey("web", "k")
	replace := func(raw []byte, old, new string) []byte {
		return []byte(strings.Replace(string(raw), old, new, 1))
	}
	outsideHeader := independentNDJSONHeader(locales, &web, []string{"other", "web"}, "7")
	tests := []struct {
		name string
		raw  []byte
	}{
		{name: "wrong header kind", raw: independentFrame(replace(header, `"kind":"snapshot-ndjson-header"`, `"kind":"snapshot-ndjson-key"`))},
		{name: "wrong header schema", raw: independentFrame(replace(header, `"schemaVersion":1`, `"schemaVersion":2"`))},
		{name: "missing header locales", raw: independentFrame(replace(header, `"locales":["en","fr"],`, ""))},
		{name: "missing header namespace", raw: independentFrame(replace(header, `,"namespace":"web"`, ""))},
		{name: "wrong namespaces type", raw: independentFrame(replace(header, `"namespaces":["web"]`, `"namespaces":"web"`))},
		{name: "malformed header hash", raw: independentFrame(replace(header, independentWebStructureSHA256, "sha256:ABC"))},
		{name: "duplicate header", raw: independentFrame(header, header)},
		{name: "key precedes header", raw: independentFrame(key, header)},
		{name: "wrong key kind", raw: independentFrame(header, replace(key, `"kind":"snapshot-ndjson-key"`, `"kind":"snapshot-ndjson-header"`))},
		{name: "wrong key schema", raw: independentFrame(header, replace(key, `"schemaVersion":1`, `"schemaVersion":2"`))},
		{name: "missing key values", raw: independentFrame(header, replace(key, `,"values":{"en":"Hello","fr":null}`, ""))},
		{name: "undeclared key namespace", raw: independentFrame(header, independentNDJSONKey("other", "k"))},
		{name: "key outside requested scope", raw: independentFrame(outsideHeader, independentNDJSONKey("other", "k"))},
		{name: "header scope mismatch", raw: independentFrame(independentNDJSONHeader(locales, &web, []string{"other"}, "7"))},
		{name: "duplicate key", raw: independentFrame(header, key, key)},
		{name: "unsorted keys", raw: independentFrame(header, independentNDJSONKey("web", "b"), independentNDJSONKey("web", "a"))},
		{name: "duplicate namespaces", raw: independentFrame(independentNDJSONHeader(locales, nil, []string{"web", "web"}, "7"))},
		{name: "unsorted namespaces", raw: independentFrame(independentNDJSONHeader(locales, nil, []string{"web", "empty"}, "7"))},
		{name: "empty namespace slug", raw: independentFrame(independentNDJSONHeader(locales, nil, []string{""}, "7"))},
		{name: "duplicate header locales", raw: independentFrame(independentNDJSONHeader([]string{"en", "en"}, nil, []string{"web"}, "7"))},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, _, err := canonical.ParseSnapshotNDJSON(test.raw); err == nil {
				t.Fatal("invalid snapshot NDJSON accepted")
			}
		})
	}
}

func TestIndependentWriteSnapshotNDJSONGoldenAndErrors(t *testing.T) {
	snapshot := independentBaseSnapshot()
	header := independentNDJSONHeader(snapshot.Locales, nil, []string{"web"}, "7")
	key := independentNDJSONKey("web", "k")
	want := independentFrame(header, key)
	var output bytes.Buffer
	if err := canonical.WriteSnapshotNDJSON(context.Background(), &output, snapshot); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(output.Bytes(), want) {
		t.Fatalf("WriteSnapshotNDJSON\n got %q\nwant %q", output.Bytes(), want)
	}

	writes := 0
	shortOnKey := independentWriterFunc(func(buffer []byte) (int, error) {
		writes++
		if writes == 1 {
			return len(buffer), nil
		}
		return len(buffer) - 1, nil
	})
	if err := canonical.WriteSnapshotNDJSON(context.Background(), shortOnKey, snapshot); !errors.Is(err, io.ErrShortWrite) || writes != 2 {
		t.Fatalf("short key write error = %v, writes %d", err, writes)
	}
	sentinel := errors.New("independent snapshot writer failure")
	failHeader := independentWriterFunc(func([]byte) (int, error) { return 0, sentinel })
	if err := canonical.WriteSnapshotNDJSON(context.Background(), failHeader, snapshot); !errors.Is(err, sentinel) {
		t.Fatalf("header writer error = %v", err)
	}
}

func independentResponseETag(snapshot canonical.Snapshot, body []byte) canonical.ETag {
	return independentETag(canonical.ETagInput{
		ExportSchemaVersion: 1,
		Target: canonical.ETagTarget{
			Application: snapshot.Target.Application,
			Environment: snapshot.Target.Environment,
			Namespace:   snapshot.Namespace,
		},
		Format:               "canonical-json",
		ContentRevision:      snapshot.RevisionVector.ContentRevision,
		ExportStructureHash:  snapshot.RevisionVector.ExportStructureHash,
		RepresentationSHA256: independentDigest(body),
	})
}

func independentCheckResponseCoherence(t *testing.T, response datasetadapter.CJSONHTTPResponse, snapshot canonical.Snapshot, uncompressed []byte, encoding string) {
	t.Helper()
	expectedETag := independentResponseETag(snapshot, uncompressed)
	if !reflect.DeepEqual(response.ETag, expectedETag) || !reflect.DeepEqual(response.Snapshot, snapshot) {
		t.Errorf("response snapshot/ETag = %+v / %+v, want %+v / %+v", response.Snapshot, response.ETag, snapshot, expectedETag)
	}
	expectedHeaderETag := expectedETag.Strong
	if encoding == "gzip" {
		expectedHeaderETag = expectedETag.Weak
	}
	for header, want := range map[string]string{
		"Content-Type":          canonical.JSONMediaType,
		"Content-Encoding":      encoding,
		"Vary":                  "Accept-Encoding",
		"Content-Revision":      snapshot.RevisionVector.ContentRevision,
		"Structure-Revision":    snapshot.RevisionVector.StructureRevision,
		"Export-Structure-Hash": snapshot.RevisionVector.ExportStructureHash,
		"ETag":                  expectedHeaderETag,
	} {
		if got := response.Header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	if response.RepresentationSHA256 != independentDigest(uncompressed) {
		t.Errorf("representation hash = %q, want direct %q", response.RepresentationSHA256, independentDigest(uncompressed))
	}
}

func independentResponseBody(t *testing.T, response datasetadapter.CJSONHTTPResponse, encoding string) []byte {
	t.Helper()
	if response.StatusCode == 304 {
		if len(response.Body) != 0 {
			t.Fatalf("304 contains %d body bytes", len(response.Body))
		}
		return nil
	}
	if encoding == "identity" {
		return response.Body
	}
	reader, err := gzip.NewReader(bytes.NewReader(response.Body))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestIndependentConditionalResponseReorderCoherence(t *testing.T) {
	// This exercises the existing public response model read-only. It is not a
	// running-server, storage, datasetadapter acceptance, or incarnation claim.
	baseSnapshot := independentNamespacedSnapshot()
	baseView, validation, err := datasetadapter.NewCJSONView(context.Background(), baseSnapshot, datasetadapter.CJSONFormatJSON)
	if err != nil || !validation.Valid {
		t.Fatalf("base view validation = %+v, %v", validation, err)
	}
	const baseGolden = `{"kind":"snapshot","locales":["en","fr"],"namespace":"web","namespaces":[{"keys":[{"key":"k","revisions":{"en":"1","fr":"0"},"values":{"en":"Hello","fr":null}}],"slug":"web"}],"revisionVector":{"contentRevision":"42","exportStructureHash":"sha256:698deac867571267f1428974945507a06c6d8ae4e28b39549e988d6be16e5a91","structureRevision":"7"},"schemaVersion":1,"target":{"application":"acme","environment":"prod"}}`
	baseBody := []byte(baseGolden)
	if !bytes.Equal(baseView.Body, baseBody) {
		t.Fatalf("base view bytes\n got %s\nwant %s", baseView.Body, baseBody)
	}

	reorderedSnapshot := independentCloneSnapshot(baseSnapshot)
	reorderedSnapshot.RevisionVector.StructureRevision = "8"
	reorderedView, validation, err := datasetadapter.NewCJSONView(context.Background(), reorderedSnapshot, datasetadapter.CJSONFormatJSON)
	if err != nil || !validation.Valid {
		t.Fatalf("reordered view validation = %+v, %v", validation, err)
	}
	reorderedBody := []byte(strings.Replace(baseGolden, `"structureRevision":"7"`, `"structureRevision":"8"`, 1))
	if bytes.Equal(reorderedBody, baseBody) || !bytes.Equal(reorderedView.Body, reorderedBody) {
		t.Fatalf("reordered view bytes\n got %s\nwant %s", reorderedView.Body, reorderedBody)
	}
	if independentDigest(reorderedBody) == independentDigest(baseBody) || reorderedSnapshot.RevisionVector.ExportStructureHash != baseSnapshot.RevisionVector.ExportStructureHash {
		t.Fatal("reorder fixture does not preserve structure hash while changing exact bytes")
	}

	for _, encoding := range []string{"identity", "gzip"} {
		t.Run(encoding, func(t *testing.T) {
			baseResponse, err := datasetadapter.ConditionalCJSONResponse(baseView, "", encoding)
			if err != nil {
				t.Fatal(err)
			}
			if baseResponse.StatusCode != 200 {
				t.Fatalf("base status = %d", baseResponse.StatusCode)
			}
			independentCheckResponseCoherence(t, baseResponse, baseSnapshot, baseBody, encoding)
			if body := independentResponseBody(t, baseResponse, encoding); !bytes.Equal(body, baseBody) {
				t.Fatalf("base decoded body differs: %q", body)
			}

			oldValidator, err := datasetadapter.ConditionalCJSONResponse(reorderedView, baseResponse.Header.Get("ETag"), encoding)
			if err != nil {
				t.Fatal(err)
			}
			if oldValidator.StatusCode != 200 {
				t.Fatalf("old validator status = %d, want 200", oldValidator.StatusCode)
			}
			independentCheckResponseCoherence(t, oldValidator, reorderedSnapshot, reorderedBody, encoding)
			if body := independentResponseBody(t, oldValidator, encoding); !bytes.Equal(body, reorderedBody) {
				t.Fatalf("old validator did not receive new body: %q", body)
			}
			if oldValidator.Header.Get("ETag") == baseResponse.Header.Get("ETag") {
				t.Fatal("reorder retained the stale ETag")
			}

			currentValidator, err := datasetadapter.ConditionalCJSONResponse(reorderedView, oldValidator.Header.Get("ETag"), encoding)
			if err != nil {
				t.Fatal(err)
			}
			if currentValidator.StatusCode != 304 {
				t.Fatalf("current validator status = %d, want 304", currentValidator.StatusCode)
			}
			independentCheckResponseCoherence(t, currentValidator, reorderedSnapshot, reorderedBody, encoding)
			independentResponseBody(t, currentValidator, encoding)
			if !reflect.DeepEqual(currentValidator.Header, oldValidator.Header) {
				t.Fatalf("304 headers differ from coherent 200 headers\n304: %+v\n200: %+v", currentValidator.Header, oldValidator.Header)
			}
		})
	}
}
