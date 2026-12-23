package datasetadapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/internal/canonical"
)

// CJSONStreamOptions bounds the memory used by namespace NDJSON validation.
// Zero MaxNamespaceKeys selects the reference 200-key bound; zero
// MaxRecordBytes selects canonical.DefaultMaxRecordBytes. Larger custom shapes
// require an explicit larger key bound.
type CJSONStreamOptions struct {
	SnapshotOptions  CJSONSnapshotOptions
	MaxNamespaceKeys int
	MaxRecordBytes   int
}

// CJSONStreamValidation describes one actual NDJSON namespace representation.
// ContentValid is kept separate from Valid so supplied-evidence failure does
// not rewrite the observed content findings.
type CJSONStreamValidation struct {
	Valid                  bool              `json:"valid"`
	ContentValid           bool              `json:"content_valid"`
	Evidence               CJSONViewEvidence `json:"evidence"`
	Errors                 []string          `json:"errors,omitempty"`
	ExpectedValues         int64             `json:"expected_values"`
	ObservedValues         int64             `json:"observed_values"`
	PresentValues          int64             `json:"present_values"`
	NonEmptyValues         int64             `json:"non_empty_values"`
	InitialRevisionValues  int64             `json:"initial_revision_values"`
	InvalidRevisionValues  int64             `json:"invalid_revision_values"`
	RecordCount            uint64            `json:"record_count"`
	ByteCount              int64             `json:"byte_count"`
	MaxObservedRecordBytes int               `json:"max_observed_record_bytes"`
}

// CJSONDatasetStreamValidation aggregates a complete generated-dataset
// namespace-by-namespace canonical NDJSON round trip. EvidenceSHA256 binds the
// ordered sequence of per-namespace actual-byte evidence without retaining it.
type CJSONDatasetStreamValidation struct {
	Complete               bool     `json:"complete"`
	Valid                  bool     `json:"valid"`
	ReferenceContentValid  bool     `json:"reference_content_valid"`
	Format                 string   `json:"format"`
	ExpectedNamespaces     int64    `json:"expected_namespaces"`
	ObservedNamespaces     int64    `json:"observed_namespaces"`
	ExpectedValues         int64    `json:"expected_values"`
	ObservedValues         int64    `json:"observed_values"`
	PresentValues          int64    `json:"present_values"`
	NonEmptyValues         int64    `json:"non_empty_values"`
	MissingValues          int64    `json:"missing_values"`
	EmptyValues            int64    `json:"empty_values"`
	InitialRevisionValues  int64    `json:"initial_revision_values"`
	InvalidRevisionValues  int64    `json:"invalid_revision_values"`
	MaxNamespaceKeys       int      `json:"max_namespace_keys"`
	MaxRecordBytes         int      `json:"max_record_bytes"`
	MaxObservedRecordBytes int      `json:"max_observed_record_bytes"`
	EvidenceSHA256         string   `json:"evidence_sha256"`
	EvidenceHashAlgorithm  string   `json:"evidence_hash_algorithm"`
	Errors                 []string `json:"errors,omitempty"`
}

const datasetStreamEvidenceAlgorithm = "sha256-length-framed-cjson-namespace-evidence-v1"

// ValidateCJSONNamespaceNDJSONStream validates actual streamed bytes against
// the generator and requires an exact match with supplied structured evidence.
// Memory is bounded by the header, sorted key descriptors, and one record.
func ValidateCJSONNamespaceNDJSONStream(ctx context.Context, generator *dataset.Generator, application, environment, namespace int, reader io.Reader, options CJSONStreamOptions, supplied CJSONViewEvidence) (CJSONStreamValidation, error) {
	return validateCJSONNamespaceNDJSONStream(ctx, generator, application, environment, namespace, reader, options, supplied, true)
}

func validateCJSONNamespaceNDJSONStream(ctx context.Context, generator *dataset.Generator, application, environment, namespace int, reader io.Reader, options CJSONStreamOptions, supplied CJSONViewEvidence, requireSupplied bool) (CJSONStreamValidation, error) {
	result := CJSONStreamValidation{}
	if ctx == nil || reader == nil {
		return result, errors.New("datasetadapter: nil stream context or reader")
	}
	expected, err := newNamespaceNDJSONStream(ctx, generator, application, environment, namespace, options)
	if err != nil {
		return result, err
	}
	result.ExpectedValues = expected.view.Count()
	nextKey := 0
	headerSeen := false
	var actualHeader canonical.Snapshot
	validationErr := error(nil)
	hashes, readErr := canonical.ReadNDJSON(ctx, reader, expected.maxRecordBytes, func(_ context.Context, record uint64, raw []byte, _ canonical.Object) error {
		if len(raw) > result.MaxObservedRecordBytes {
			result.MaxObservedRecordBytes = len(raw)
		}
		if record == 1 {
			if !bytes.Equal(raw, expected.headerLine[:len(expected.headerLine)-1]) {
				return errors.New("canonical NDJSON header differs from expected product bytes")
			}
			headerCopy := append(append([]byte(nil), raw...), '\n')
			parsed, _, err := canonical.ParseSnapshotNDJSON(headerCopy)
			if err != nil {
				return err
			}
			actualHeader = parsed
			headerSeen = true
			return nil
		}
		if !headerSeen {
			return errors.New("canonical NDJSON key record precedes header")
		}
		if nextKey >= len(expected.keys) {
			return errors.New("canonical NDJSON contains an unexpected extra key record")
		}
		expectedLine, values, err := expected.keyRecordLine(ctx, expected.keys[nextKey])
		if err != nil {
			return err
		}
		if !bytes.Equal(raw, expectedLine[:len(expectedLine)-1]) {
			return fmt.Errorf("canonical NDJSON key record %d differs from expected product bytes", record)
		}
		nextKey++
		for _, value := range values {
			result.ObservedValues++
			if value.Present {
				result.PresentValues++
				if value.Value != "" {
					result.NonEmptyValues++
				}
			}
			if value.Revision == dataset.InitialValueRevision {
				result.InitialRevisionValues++
			} else {
				result.InvalidRevisionValues++
			}
		}
		return nil
	})
	if readErr != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		validationErr = readErr
		result.Errors = append(result.Errors, readErr.Error())
	}
	expectedRecords := uint64(1 + len(expected.keys))
	if headerSeen && hashes.RecordCount != expectedRecords {
		validationErr = errors.New("canonical NDJSON record count differs from header plus keys")
		result.Errors = append(result.Errors, validationErr.Error())
	}
	if nextKey != len(expected.keys) && readErr == nil {
		validationErr = errors.New("canonical NDJSON is missing expected key records")
		result.Errors = append(result.Errors, validationErr.Error())
	}
	actualValid := validationErr == nil && readErr == nil && headerSeen && nextKey == len(expected.keys) && hashes.RecordCount == expectedRecords
	result.RecordCount = hashes.RecordCount
	result.ByteCount = hashes.ByteCount
	result.Evidence = CJSONViewEvidence{
		SchemaSnapshot: CJSONViewSchema, SchemaSHA256: CJSONViewSchemaSHA256,
		CodecConformance: CJSONViewCodec, CodecVersion: CJSONViewCodecVersion,
		ReadViewConfirmed: actualValid, MediaType: canonical.NDJSONMediaType, ContentEncoding: CJSONViewEncoding,
		PayloadSHA256: hashes.PayloadSHA256, RepresentationSHA256: hashes.RepresentationSHA256,
		Target: actualHeader.Target, Namespace: cloneStreamString(actualHeader.Namespace), RevisionVector: actualHeader.RevisionVector,
	}
	result.ContentValid = actualValid && result.ObservedValues == result.ExpectedValues &&
		result.PresentValues == result.ExpectedValues && result.NonEmptyValues == result.ExpectedValues &&
		result.InitialRevisionValues == result.ExpectedValues && result.InvalidRevisionValues == 0
	result.Valid = actualValid
	if requireSupplied && (!supplied.ReadViewConfirmed || !reflect.DeepEqual(supplied, result.Evidence)) {
		result.Errors = append(result.Errors, "structured stream evidence does not match actual canonical bytes")
		result.Valid = false
	}
	return result, nil
}

// ValidateCJSONDatasetNDJSONStream round-trips every generated namespace through
// the product NDJSON writer and the bounded actual-byte reader. It retains no
// dataset-sized values or bodies. This is generated-codec evidence, not a real
// backend response or performance measurement.
func ValidateCJSONDatasetNDJSONStream(ctx context.Context, generator *dataset.Generator, options CJSONStreamOptions) (CJSONDatasetStreamValidation, error) {
	result := CJSONDatasetStreamValidation{Format: CJSONFormatNDJSON, EvidenceHashAlgorithm: datasetStreamEvidenceAlgorithm}
	if generator == nil {
		return result, errors.New("datasetadapter: nil generator")
	}
	if ctx == nil {
		return result, errors.New("datasetadapter: nil context")
	}
	maxKeys, maxRecordBytes := streamLimits(options)
	result.MaxNamespaceKeys = maxKeys
	result.MaxRecordBytes = maxRecordBytes
	shape := generator.Shape()
	result.ExpectedNamespaces = shape.NamespaceFetches()
	result.ExpectedValues = shape.TotalValues()
	evidenceHash := sha256.New()
	writeStreamHashString(evidenceHash, datasetStreamEvidenceAlgorithm)
	for application := 0; application < shape.Applications; application++ {
		for environment := 0; environment < shape.Environments; environment++ {
			for namespace := 0; namespace < shape.Namespaces; namespace++ {
				if err := ctx.Err(); err != nil {
					return result, err
				}
				writerExpected, err := newNamespaceNDJSONStream(ctx, generator, application, environment, namespace, options)
				if err != nil {
					return result, err
				}
				reader, writer := io.Pipe()
				writeResult := make(chan error, 1)
				go func() {
					err := writerExpected.writeTo(ctx, writer)
					if closeErr := writer.CloseWithError(err); err == nil {
						err = closeErr
					}
					writeResult <- err
				}()
				validation, validationOperationalErr := validateCJSONNamespaceNDJSONStream(ctx, generator, application, environment, namespace, reader, options, CJSONViewEvidence{}, false)
				if validationOperationalErr != nil || !validation.Valid {
					_ = reader.CloseWithError(errors.New("datasetadapter: stream validation stopped"))
				} else {
					_ = reader.Close()
				}
				writeErr := <-writeResult
				if validationOperationalErr != nil {
					return result, validationOperationalErr
				}
				result.ObservedNamespaces++
				result.ObservedValues += validation.ObservedValues
				result.PresentValues += validation.PresentValues
				result.NonEmptyValues += validation.NonEmptyValues
				result.InitialRevisionValues += validation.InitialRevisionValues
				result.InvalidRevisionValues += validation.InvalidRevisionValues
				if validation.MaxObservedRecordBytes > result.MaxObservedRecordBytes {
					result.MaxObservedRecordBytes = validation.MaxObservedRecordBytes
				}
				if !validation.Valid {
					result.Errors = append(result.Errors, fmt.Sprintf("namespace %d/%d/%d: %v", application, environment, namespace, validation.Errors))
					return result, nil
				}
				if writeErr != nil {
					return result, writeErr
				}
				encodedEvidence, err := json.Marshal(validation.Evidence)
				if err != nil {
					return result, err
				}
				writeStreamHashBytes(evidenceHash, encodedEvidence)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.Complete = true
	result.MissingValues = result.ObservedValues - result.PresentValues
	result.EmptyValues = result.PresentValues - result.NonEmptyValues
	result.Valid = result.ObservedNamespaces == result.ExpectedNamespaces && result.ObservedValues == result.ExpectedValues
	result.ReferenceContentValid = result.Valid && result.PresentValues == result.ExpectedValues &&
		result.NonEmptyValues == result.ExpectedValues && result.MissingValues == 0 && result.EmptyValues == 0 &&
		result.InitialRevisionValues == result.ExpectedValues && result.InvalidRevisionValues == 0
	result.EvidenceSHA256 = "sha256:" + hex.EncodeToString(evidenceHash.Sum(nil))
	return result, nil
}

type namespaceStreamKey struct {
	index int
	text  string
}

type namespaceNDJSONStream struct {
	generator      *dataset.Generator
	application    int
	environment    int
	namespace      int
	view           dataset.NamespaceView
	snapshot       canonical.Snapshot
	headerLine     []byte
	keys           []namespaceStreamKey
	locales        []string
	maxRecordBytes int
}

func newNamespaceNDJSONStream(ctx context.Context, generator *dataset.Generator, application, environment, namespace int, options CJSONStreamOptions) (*namespaceNDJSONStream, error) {
	if generator == nil {
		return nil, errors.New("datasetadapter: nil generator")
	}
	view, err := generator.Namespace(application, environment, namespace)
	if err != nil {
		return nil, err
	}
	maxKeys, maxRecordBytes := streamLimits(options)
	if view.KeyCount() > int64(maxKeys) {
		return nil, fmt.Errorf("datasetadapter: namespace key count %d exceeds streaming bound %d", view.KeyCount(), maxKeys)
	}
	locales := generator.Shape().LocaleSlugs()
	namespaceSlug := view.Namespace()
	contentRevision := options.SnapshotOptions.ContentRevision
	if contentRevision == "" {
		contentRevision = dataset.InitialValueRevision
	}
	structureRevision := options.SnapshotOptions.StructureRevision
	if structureRevision == "" {
		structureRevision = dataset.InitialValueRevision
	}
	exportHash, err := canonical.ExportStructureHash(locales, []string{namespaceSlug})
	if err != nil {
		return nil, err
	}
	if options.SnapshotOptions.ExportStructureHash != "" && options.SnapshotOptions.ExportStructureHash != exportHash {
		return nil, fmt.Errorf("datasetadapter: export structure hash %q does not match computed %q", options.SnapshotOptions.ExportStructureHash, exportHash)
	}
	namespaceCopy := namespaceSlug
	snapshot := canonical.Snapshot{
		Target: canonical.Target{Application: view.Application(), Environment: view.Environment()}, Namespace: &namespaceCopy,
		RevisionVector: canonical.RevisionVector{ContentRevision: contentRevision, StructureRevision: structureRevision, ExportStructureHash: exportHash},
		Locales:        locales, Namespaces: []canonical.Namespace{{Slug: namespaceSlug}},
	}
	if err := canonical.ValidateSnapshot(snapshot); err != nil {
		return nil, err
	}
	var header bytes.Buffer
	if err := canonical.WriteSnapshotNDJSON(ctx, &header, snapshot); err != nil {
		return nil, err
	}
	headerLine := append([]byte(nil), header.Bytes()...)
	if len(headerLine)-1 > maxRecordBytes {
		return nil, fmt.Errorf("datasetadapter: NDJSON header exceeds record bound %d", maxRecordBytes)
	}
	keys := make([]namespaceStreamKey, int(view.KeyCount()))
	for index := range keys {
		key, err := generator.KeyAt(application, namespace, index)
		if err != nil {
			return nil, err
		}
		keys[index] = namespaceStreamKey{index: index, text: key}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].text == keys[j].text {
			return keys[i].index < keys[j].index
		}
		return keys[i].text < keys[j].text
	})
	return &namespaceNDJSONStream{
		generator: generator, application: application, environment: environment, namespace: namespace,
		view: view, snapshot: snapshot, headerLine: headerLine, keys: keys, locales: locales, maxRecordBytes: maxRecordBytes,
	}, nil
}

func (s *namespaceNDJSONStream) keyRecordLine(ctx context.Context, expected namespaceStreamKey) ([]byte, []dataset.Value, error) {
	key := canonical.Key{Key: expected.text, Values: make(map[string]canonical.Value, len(s.locales)), Revisions: make(map[string]string, len(s.locales))}
	values := make([]dataset.Value, len(s.locales))
	for localeIndex, locale := range s.locales {
		value, err := s.generator.ValueAt(s.application, s.environment, s.namespace, expected.index, localeIndex)
		if err != nil {
			return nil, nil, err
		}
		if value.Key != expected.text || value.Locale != locale || value.Application != s.view.Application() ||
			value.Environment != s.view.Environment() || value.Namespace != s.view.Namespace() {
			return nil, nil, errors.New("datasetadapter: generator value coordinate changed during streaming")
		}
		values[localeIndex] = value
		key.Values[locale] = canonical.Value{Text: value.Value, Present: value.Present}
		key.Revisions[locale] = value.Revision
	}
	snapshot := s.snapshot
	snapshot.Namespaces = []canonical.Namespace{{Slug: s.view.Namespace(), Keys: []canonical.Key{key}}}
	var encoded bytes.Buffer
	if err := canonical.WriteSnapshotNDJSON(ctx, &encoded, snapshot); err != nil {
		return nil, nil, err
	}
	encodedLine := encoded.Bytes()
	if !bytes.HasPrefix(encodedLine, s.headerLine) || len(encodedLine) <= len(s.headerLine) {
		return nil, nil, errors.New("datasetadapter: product NDJSON key framing differs from header")
	}
	recordLine := append([]byte(nil), encodedLine[len(s.headerLine):]...)
	if recordLine[len(recordLine)-1] != '\n' || len(recordLine)-1 > s.maxRecordBytes {
		return nil, nil, fmt.Errorf("datasetadapter: NDJSON key record exceeds bound %d or lacks final LF", s.maxRecordBytes)
	}
	return recordLine, values, nil
}

func (s *namespaceNDJSONStream) writeTo(ctx context.Context, writer io.Writer) error {
	if err := writeCJSONStreamBytes(ctx, writer, s.headerLine); err != nil {
		return err
	}
	for _, key := range s.keys {
		line, _, err := s.keyRecordLine(ctx, key)
		if err != nil {
			return err
		}
		if err := writeCJSONStreamBytes(ctx, writer, line); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func streamLimits(options CJSONStreamOptions) (int, int) {
	maxKeys := options.MaxNamespaceKeys
	if maxKeys == 0 {
		maxKeys = dataset.ReferenceKeysPerNamespace
	}
	maxRecordBytes := options.MaxRecordBytes
	if maxRecordBytes == 0 {
		maxRecordBytes = canonical.DefaultMaxRecordBytes
	}
	return maxKeys, maxRecordBytes
}

func writeCJSONStreamBytes(ctx context.Context, writer io.Writer, contents []byte) error {
	for len(contents) != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		written, err := writer.Write(contents)
		if err != nil {
			return err
		}
		if written <= 0 || written > len(contents) {
			return io.ErrShortWrite
		}
		contents = contents[written:]
	}
	return nil
}

func writeStreamHashString(destination io.Writer, value string) {
	writeStreamHashBytes(destination, []byte(value))
}

func writeStreamHashBytes(destination io.Writer, value []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = destination.Write(length[:])
	_, _ = destination.Write(value)
}

func cloneStreamString(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}
