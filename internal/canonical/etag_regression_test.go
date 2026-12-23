package canonical

import (
	"bytes"
	"errors"
	"testing"
)

func correctnessETagInput(snapshot Snapshot, body []byte) ETagInput {
	return ETagInput{
		ExportSchemaVersion: 1,
		Target: ETagTarget{
			Application: snapshot.Target.Application,
			Environment: snapshot.Target.Environment,
			Namespace:   snapshot.Namespace,
		},
		Format:               "canonical-json",
		ContentRevision:      snapshot.RevisionVector.ContentRevision,
		ExportStructureHash:  snapshot.RevisionVector.ExportStructureHash,
		RepresentationSHA256: SHA256(body),
	}
}

func TestComputeETagExportSchemaVersionBoundary(t *testing.T) {
	snapshot := referenceSnapshot(t)
	body, err := MarshalSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	input := correctnessETagInput(snapshot, body)
	base, err := ComputeETag(input)
	if err != nil {
		t.Fatal(err)
	}
	again, err := ComputeETag(input)
	if err != nil || again != base {
		t.Fatalf("v1 digest changed between identical calls: %+v, %+v, %v", base, again, err)
	}

	futureInput := input
	futureInput.ExportSchemaVersion = 2
	future, err := ComputeETag(futureInput)
	if err != nil {
		t.Fatalf("algorithm v1 rejected a future export schema: %v", err)
	}
	if future == base || len(future.Base) < 4 || future.Base[:3] != "v1-" {
		t.Fatalf("export schema version was not bound into algorithm v1: base %+v future %+v", base, future)
	}
	for _, version := range []int{0, -1} {
		invalid := input
		invalid.ExportSchemaVersion = version
		if _, err := ComputeETag(invalid); !errors.Is(err, ErrSchema) {
			t.Errorf("export schema %d error = %v, want ErrSchema", version, err)
		}
	}

	// The export-schema boundary does not open the snapshot codec itself.
	futureBody := bytes.Replace(body, []byte(`"schemaVersion":1`), []byte(`"schemaVersion":2`), 1)
	if _, err := ParseSnapshot(futureBody); !errors.Is(err, ErrSchema) {
		t.Fatalf("snapshot codec accepted schema v2: %v", err)
	}
}

func TestConditionalStatusValidatorFormsGetAndHead(t *testing.T) {
	strong := ETag{Strong: `"v1-a,b"`, Weak: `W/"v1-a,b"`}
	weakOnly := ETag{Weak: strong.Weak}
	tests := []struct {
		name    string
		header  string
		current ETag
		want    int
	}{
		{name: "strong", header: strong.Strong, current: strong, want: 304},
		{name: "weak", header: strong.Weak, current: strong, want: 304},
		{name: "weak only", header: weakOnly.Weak, current: weakOnly, want: 304},
		{name: "quoted comma list", header: `"v1-other", W/"v1-a,b"`, current: strong, want: 304},
		{name: "wildcard", header: "*", current: weakOnly, want: 304},
		{name: "malformed", header: `W/"v1-a,b`, current: strong, want: 200},
		{name: "malformed list", header: `"v1-a,b",`, current: strong, want: 200},
		{name: "wildcard mixed list", header: `*, "v1-a,b"`, current: strong, want: 200},
		{name: "mismatch", header: `"v1-other"`, current: strong, want: 200},
		{name: "no validator", header: "*", current: ETag{}, want: 200},
		{name: "malformed current", header: `"v1-a,b`, current: ETag{Strong: `"v1-a,b`}, want: 200},
	}
	for _, method := range []string{"GET", "HEAD"} {
		for _, test := range tests {
			t.Run(method+"/"+test.name, func(t *testing.T) {
				if got := ConditionalStatus(test.header, test.current); got != test.want {
					t.Fatalf("ConditionalStatus(%q, %+v) = %d, want %d", test.header, test.current, got, test.want)
				}
			})
		}
	}
	if !WeakETagMatch(`"other", W/"v1-a,b"`, `"v1-a,b"`) {
		t.Fatal("weak comparison did not parse a quoted comma")
	}
	if WeakETagMatch(`"v1-a,b"`, `"v1-a,c"`) {
		t.Fatal("weak comparison weakened exact opaque-tag comparison")
	}
}

func TestExactByteETagEnvironmentReorder(t *testing.T) {
	base := referenceSnapshot(t)
	baseBody, err := MarshalSnapshot(base)
	if err != nil {
		t.Fatal(err)
	}
	baseETag, err := ComputeETag(correctnessETagInput(base, baseBody))
	if err != nil {
		t.Fatal(err)
	}

	reordered := base
	reordered.RevisionVector.StructureRevision = "8"
	reorderedBody, err := MarshalSnapshot(reordered)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(baseBody, reorderedBody) || SHA256(baseBody) == SHA256(reorderedBody) {
		t.Fatal("reorder did not change exact body/representation bytes")
	}
	if reordered.RevisionVector.ExportStructureHash != base.RevisionVector.ExportStructureHash {
		t.Fatal("environment-only reorder changed exportStructureHash")
	}
	reorderedETag, err := ComputeETag(correctnessETagInput(reordered, reorderedBody))
	if err != nil {
		t.Fatal(err)
	}
	if reorderedETag == baseETag {
		t.Fatal("reorder retained the stale exact-byte ETag")
	}

	status := ConditionalStatus(baseETag.Strong, reorderedETag)
	body := baseBody
	structureRevision := base.RevisionVector.StructureRevision
	if status == 200 {
		// A caller emits the newly generated coherent body and revision on 200.
		body = reorderedBody
		structureRevision = reordered.RevisionVector.StructureRevision
	}
	if status != 200 || !bytes.Equal(body, reorderedBody) || structureRevision != "8" || !bytes.Contains(body, []byte(`"structureRevision":"8"`)) {
		t.Fatalf("old validator did not select the new coherent body/revision: status %d revision %q", status, structureRevision)
	}
	if ConditionalStatus(reorderedETag.Strong, reorderedETag) != 304 || ConditionalStatus(reorderedETag.Weak, reorderedETag) != 304 {
		t.Fatal("current strong or weak validator did not return 304")
	}
	if !WeakETagMatch(baseETag.Weak, baseETag.Strong) {
		t.Fatal("strong and corresponding weak validators do not weakly match")
	}
}
