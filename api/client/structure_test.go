package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// structureTestULID is a valid ULID for idempotency-key assertions.
const structureTestULID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

// mutationResultBody renders a first-execution mutation-result envelope.
func mutationResultBody(operation string) string {
	return `{"schemaVersion":1,"kind":"mutation-result","operation":"` + operation + `","result":{"resourceType":"application","state":"created"},"idempotency":{"idempotencyKey":"` + structureTestULID + `","payloadHash":"sha256:abc","replayed":false,"completedAt":"2026-01-01T00:00:00.000Z","expiresAt":"2027-01-01T00:00:00.000Z"},"resultExpired":false}` + "\n"
}

// TestCreateApplicationWire proves the application-creation request shape:
// POST /v1/applications, the closed body schema, and the Idempotency-Key
// header, with the mutation outcome classified.
func TestCreateApplicationWire(t *testing.T) {
	var gotMethod, gotPath, gotKey string
	var gotBody map[string]any
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotKey = r.Header.Get("Idempotency-Key")
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Errorf("body is not JSON: %v", err)
		}
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json")
		_, _ = w.Write([]byte(mutationResultBody("createApplication")))
	}), "i18n_k_good")

	result, replayed, err := c.CreateApplication(context.Background(), CreateApplicationRequest{
		ApplicationSlug: "shop",
		DisplayName:     "Shop",
		SourceLocale:    "en",
		Languages: []CreateLanguageInput{
			{Locale: "en", Custom: false},
			{Locale: "x-custom", Custom: true},
		},
		InitialOwnerUserID: "user-1",
		Namespaces:         []CreateNamespaceInput{{NamespaceSlug: "ui", DisplayName: "UI"}},
		Environments:       []CreateEnvironmentInput{{EnvironmentSlug: "prod", DisplayName: "Production"}},
	}, MutationOptions{IdempotencyKey: structureTestULID})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if replayed {
		t.Error("replayed = true, want false")
	}
	if result == nil {
		t.Error("result = nil, want the classified mutation outcome")
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/applications" {
		t.Errorf("request = %s %s, want POST /v1/applications", gotMethod, gotPath)
	}
	if gotKey != structureTestULID {
		t.Errorf("Idempotency-Key = %q, want %q", gotKey, structureTestULID)
	}
	if gotBody["applicationSlug"] != "shop" || gotBody["displayName"] != "Shop" || gotBody["sourceLocale"] != "en" {
		t.Errorf("body = %v, want slug/name/sourceLocale", gotBody)
	}
	if gotBody["initialOwnerUserId"] != "user-1" {
		t.Errorf("initialOwnerUserId = %v, want user-1", gotBody["initialOwnerUserId"])
	}
	languages, ok := gotBody["languages"].([]any)
	if !ok || len(languages) != 2 {
		t.Fatalf("languages = %v, want 2 entries", gotBody["languages"])
	}
	first := languages[0].(map[string]any)
	if first["locale"] != "en" || first["custom"] != false {
		t.Errorf("first language = %v, want {locale:en, custom:false}", first)
	}
	second := languages[1].(map[string]any)
	if second["locale"] != "x-custom" || second["custom"] != true {
		t.Errorf("second language = %v, want {locale:x-custom, custom:true}", second)
	}
}

// TestStructureListWire proves the canonical list GETs: path, contract media
// type verification, and item decoding.
func TestStructureListWire(t *testing.T) {
	var gotPath string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json")
		_, _ = w.Write([]byte(`{"items":[{"applicationSlug":"shop","displayName":"Shop","sourceLocale":"en","structureRevision":"7","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}],"nextCursor":null}`))
	}), "i18n_k_good")

	applications, err := c.ListApplications(context.Background())
	if err != nil {
		t.Fatalf("ListApplications: %v", err)
	}
	if gotPath != "/v1/applications" {
		t.Errorf("path = %q, want /v1/applications", gotPath)
	}
	if len(applications) != 1 || applications[0].ApplicationSlug != "shop" || applications[0].StructureRevision != "7" {
		t.Errorf("applications = %+v, want one shop at revision 7", applications)
	}
}

// TestStructureListRejectsWrongMediaType proves the fail-closed media type
// rule on the new list methods.
func TestStructureListRejectsWrongMediaType(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html>spa catch-all</html>`))
	}), "i18n_k_good")
	if _, err := c.ListApplications(context.Background()); err == nil {
		t.Fatal("ListApplications with an HTML catch-all: expected error, got nil")
	}
	if _, err := c.ListNamespaces(context.Background(), "shop"); err == nil {
		t.Fatal("ListNamespaces with an HTML catch-all: expected error, got nil")
	}
	if _, err := c.ListLanguages(context.Background(), "shop"); err == nil {
		t.Fatal("ListLanguages with an HTML catch-all: expected error, got nil")
	}
}

// TestStructureMutationPaths proves every structure mutation targets its
// canonical route with the closed body schema.
func TestStructureMutationPaths(t *testing.T) {
	type expectation struct {
		method string
		path   string
		body   map[string]any
	}
	var got expectation
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path = r.Method, r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got.body)
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json")
		_, _ = w.Write([]byte(mutationResultBody("op")))
	}), "i18n_k_good")
	ctx := context.Background()
	opts := MutationOptions{IdempotencyKey: structureTestULID}

	cases := []struct {
		name string
		run  func() error
		want expectation
	}{
		{
			name: "update application",
			run: func() error {
				_, _, err := c.UpdateApplication(ctx, "shop", "New Name", opts)
				return err
			},
			want: expectation{http.MethodPatch, "/v1/applications/shop", map[string]any{"displayName": "New Name"}},
		},
		{
			name: "create environment",
			run: func() error {
				_, _, err := c.CreateEnvironment(ctx, "shop", "prod", "Production", opts)
				return err
			},
			want: expectation{http.MethodPost, "/v1/applications/shop/environments", map[string]any{"environmentSlug": "prod", "displayName": "Production"}},
		},
		{
			name: "update environment",
			run: func() error {
				_, _, err := c.UpdateEnvironment(ctx, "shop", "prod", "Prod EU", opts)
				return err
			},
			want: expectation{http.MethodPatch, "/v1/applications/shop/environments/prod", map[string]any{"displayName": "Prod EU"}},
		},
		{
			name: "reorder environments",
			run: func() error {
				_, _, err := c.ReorderEnvironments(ctx, "shop", []string{"staging", "prod"}, opts)
				return err
			},
			want: expectation{http.MethodPut, "/v1/applications/shop/environment-order", map[string]any{"environmentSlugs": []any{"staging", "prod"}}},
		},
		{
			name: "add language",
			run: func() error {
				_, _, err := c.AddLanguage(ctx, "shop", "de", false, opts)
				return err
			},
			want: expectation{http.MethodPost, "/v1/applications/shop/languages", map[string]any{"locale": "de", "custom": false}},
		},
		{
			name: "add custom language",
			run: func() error {
				_, _, err := c.AddLanguage(ctx, "shop", "x-custom", true, opts)
				return err
			},
			want: expectation{http.MethodPost, "/v1/applications/shop/languages", map[string]any{"locale": "x-custom", "custom": true}},
		},
		{
			name: "reorder languages",
			run: func() error {
				_, _, err := c.ReorderLanguages(ctx, "shop", []string{"de", "en"}, opts)
				return err
			},
			want: expectation{http.MethodPut, "/v1/applications/shop/language-order", map[string]any{"locales": []any{"de", "en"}}},
		},
		{
			name: "set source locale",
			run: func() error {
				_, _, err := c.SetSourceLocale(ctx, "shop", "de", opts)
				return err
			},
			want: expectation{http.MethodPut, "/v1/applications/shop/source-locale", map[string]any{"locale": "de"}},
		},
		{
			name: "create namespace",
			run: func() error {
				_, _, err := c.CreateNamespace(ctx, "shop", "ui", "UI", opts)
				return err
			},
			want: expectation{http.MethodPost, "/v1/applications/shop/namespaces", map[string]any{"namespaceSlug": "ui", "displayName": "UI"}},
		},
		{
			name: "update namespace",
			run: func() error {
				_, _, err := c.UpdateNamespace(ctx, "shop", "ui", "Interface", opts)
				return err
			},
			want: expectation{http.MethodPatch, "/v1/applications/shop/namespaces/ui", map[string]any{"displayName": "Interface"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got = expectation{}
			if err := tc.run(); err != nil {
				t.Fatalf("mutation: %v", err)
			}
			if got.method != tc.want.method || got.path != tc.want.path {
				t.Errorf("request = %s %s, want %s %s", got.method, got.path, tc.want.method, tc.want.path)
			}
			for key, wantValue := range tc.want.body {
				gotValue := got.body[key]
				wantJSON, _ := json.Marshal(wantValue)
				gotJSON, _ := json.Marshal(gotValue)
				if string(wantJSON) != string(gotJSON) {
					t.Errorf("body[%q] = %s, want %s", key, gotJSON, wantJSON)
				}
			}
		})
	}
}

// TestStructureObjectGetters proves the object GET paths and decoding.
func TestStructureObjectGetters(t *testing.T) {
	var gotPath string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/namespaces/ui"):
			_, _ = w.Write([]byte(`{"namespaceSlug":"ui","displayName":"UI","structureRevision":"3"}`))
		case strings.HasSuffix(r.URL.Path, "/environments/prod"):
			_, _ = w.Write([]byte(`{"environmentSlug":"prod","displayName":"Production","position":1,"contentRevision":"7","structureRevision":"3"}`))
		default:
			_, _ = w.Write([]byte(`{"applicationSlug":"shop","displayName":"Shop","sourceLocale":"en","structureRevision":"3","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
		}
	}), "i18n_k_good")
	ctx := context.Background()

	app, err := c.GetApplication(ctx, "shop")
	if err != nil || app.ApplicationSlug != "shop" {
		t.Fatalf("GetApplication = %+v, %v", app, err)
	}
	if gotPath != "/v1/applications/shop" {
		t.Errorf("GetApplication path = %q", gotPath)
	}

	ns, err := c.GetNamespace(ctx, "shop", "ui")
	if err != nil || ns.NamespaceSlug != "ui" || ns.StructureRevision != "3" {
		t.Fatalf("GetNamespace = %+v, %v", ns, err)
	}
	if gotPath != "/v1/applications/shop/namespaces/ui" {
		t.Errorf("GetNamespace path = %q", gotPath)
	}

	env, err := c.GetEnvironment(ctx, "shop", "prod")
	if err != nil || env.EnvironmentSlug != "prod" || env.ContentRevision != "7" {
		t.Fatalf("GetEnvironment = %+v, %v", env, err)
	}
	if gotPath != "/v1/applications/shop/environments/prod" {
		t.Errorf("GetEnvironment path = %q", gotPath)
	}
}

// TestStructureMutationReplayAndErrors proves the API-008 classification on
// the structure mutations: replayed outcomes, payload-mismatch 409, and
// expiry 410 surface through the shared classifier.
func TestStructureMutationReplayAndErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("replay", func(t *testing.T) {
		c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json")
			w.Header().Set("Idempotency-Replayed", "true")
			_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"idempotent-replay","operation":"createEnvironment","result":{"resourceType":"environment","state":"created"},"idempotency":{"idempotencyKey":"` + structureTestULID + `","payloadHash":"sha256:abc","replayed":true,"completedAt":"2026-01-01T00:00:00.000Z","expiresAt":"2027-01-01T00:00:00.000Z"},"resultExpired":false}` + "\n"))
		}), "i18n_k_good")
		_, replayed, err := c.CreateEnvironment(ctx, "shop", "prod", "Production", MutationOptions{IdempotencyKey: structureTestULID})
		if err != nil {
			t.Fatalf("CreateEnvironment replay: %v", err)
		}
		if !replayed {
			t.Error("replayed = false, want true")
		}
	})

	t.Run("payload mismatch 409", func(t *testing.T) {
		c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ErrorMediaType)
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":409,"code":"idempotency_payload_mismatch","message":"payload mismatch","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`))
		}), "i18n_k_good")
		_, _, err := c.CreateNamespace(ctx, "shop", "ui", "UI", MutationOptions{IdempotencyKey: structureTestULID})
		if err == nil {
			t.Fatal("expected 409 error, got nil")
		}
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != 409 {
			t.Errorf("error = %v, want a 409 *Error", err)
		}
	})

	t.Run("expiry 410", func(t *testing.T) {
		c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ErrorMediaType)
			w.WriteHeader(410)
			_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":410,"code":"idempotency_expired","message":"idempotency key expired","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`))
		}), "i18n_k_good")
		_, _, err := c.SetSourceLocale(ctx, "shop", "de", MutationOptions{IdempotencyKey: structureTestULID})
		if err == nil {
			t.Fatal("expected 410 error, got nil")
		}
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != 410 {
			t.Errorf("error = %v, want a 410 *Error", err)
		}
	})
}
