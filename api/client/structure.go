package client

import (
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/url"
)

// Structure administration client methods (P7-007, requirements DOM-003,
// DOM-004, DOM-005, DOM-006, DOM-011, AUTH-010, CLT-003, API-008). These map
// onto the canonical REST structure endpoints mounted by
// internal/api/applicationapi (application creation) and
// internal/api/structureapi (application, environment, language, and
// namespace administration):
//
//   POST   /v1/applications                                        (create)
//   GET    /v1/applications                                        (list)
//   GET    /v1/applications/{app}                                  (get)
//   PATCH  /v1/applications/{app}                                  (update)
//   GET    /v1/applications/{app}/environments                     (list)
//   POST   /v1/applications/{app}/environments                     (create)
//   GET    /v1/applications/{app}/environments/{env}               (get)
//   PATCH  /v1/applications/{app}/environments/{env}               (update)
//   PUT    /v1/applications/{app}/environment-order                (reorder)
//   GET    /v1/applications/{app}/languages                        (list)
//   POST   /v1/applications/{app}/languages                        (add)
//   PUT    /v1/applications/{app}/language-order                   (reorder)
//   PUT    /v1/applications/{app}/source-locale                    (set source)
//   GET    /v1/applications/{app}/namespaces                       (list)
//   POST   /v1/applications/{app}/namespaces                       (create)
//   GET    /v1/applications/{app}/namespaces/{ns}                  (get)
//   PATCH  /v1/applications/{app}/namespaces/{ns}                  (update)
//
// Every mutation uses the shared API-008 ULID idempotency primitive:
// replays return the recorded non-secret outcome (replayed=true), a
// payload-mismatch returns 409, and an expired key returns 410 — all
// surfaced through ClassifyMutationResponse like the translation mutations.

// ApplicationResource is one application read model.
type ApplicationResource struct {
	ApplicationSlug   string `json:"applicationSlug"`
	DisplayName       string `json:"displayName"`
	SourceLocale      string `json:"sourceLocale"`
	StructureRevision string `json:"structureRevision"`
	CreatedAt         string `json:"createdAt"`
	UpdatedAt         string `json:"updatedAt"`
}

// NamespaceResource is one namespace read model.
type NamespaceResource struct {
	NamespaceSlug     string `json:"namespaceSlug"`
	DisplayName       string `json:"displayName"`
	StructureRevision string `json:"structureRevision"`
}

// LanguageResource is one application language read model.
type LanguageResource struct {
	Locale                   string `json:"locale"`
	DisplayName              string `json:"displayName"`
	GoogleTranslateCode      string `json:"googleTranslateCode"`
	Custom                   bool   `json:"custom"`
	AutoTranslationSupported bool   `json:"autoTranslationSupported"`
	CatalogVersion           string `json:"catalogVersion"`
	Warning                  string `json:"warning"`
	Position                 int64  `json:"position"`
	StructureRevision        string `json:"structureRevision"`
}

// CreateLanguageInput is one initial language of an application creation.
type CreateLanguageInput struct {
	Locale string `json:"locale"`
	Custom bool   `json:"custom"`
}

// CreateNamespaceInput is one explicitly requested initial namespace.
type CreateNamespaceInput struct {
	NamespaceSlug string `json:"namespaceSlug"`
	DisplayName   string `json:"displayName"`
}

// CreateEnvironmentInput is one explicitly requested initial environment.
type CreateEnvironmentInput struct {
	EnvironmentSlug string `json:"environmentSlug"`
	DisplayName     string `json:"displayName"`
}

// CreateApplicationRequest is the wire request for application creation
// (the closed ApplicationCreate schema). Languages is required; namespaces,
// environments, and initialOwnerUserId are optional and create no implicit
// resources (DOM-003).
type CreateApplicationRequest struct {
	ApplicationSlug    string                   `json:"applicationSlug"`
	DisplayName        string                   `json:"displayName"`
	SourceLocale       string                   `json:"sourceLocale"`
	Languages          []CreateLanguageInput    `json:"languages"`
	InitialOwnerUserID string                   `json:"initialOwnerUserId,omitempty"`
	Namespaces         []CreateNamespaceInput   `json:"namespaces,omitempty"`
	Environments       []CreateEnvironmentInput `json:"environments,omitempty"`
}

// applicationPath builds /v1/applications/{slug}.
func applicationPath(slug string) string {
	return fmt.Sprintf("/v1/applications/%s", url.PathEscape(slug))
}

// applicationsPath is the collection route.
const applicationsPath = "/v1/applications"

// structureListPage is the canonical list envelope shared by the structure
// collection endpoints.
type structureListPage[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"nextCursor"`
}

// getStructureList performs one canonical structure list GET and verifies
// the contract media type before trusting the envelope (the same
// fail-closed rule ListEnvironments applies).
func getStructureList[T any](c *Client, ctx context.Context, path string) ([]T, error) {
	resp, body, err := c.doReview(ctx, http.MethodGet, path, nil, nil, "", "", "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeErrorEnvelope(resp.StatusCode, body)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/vnd.i18n.canonical+json" {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the server returned a non-contract structure list response", nil)
	}
	var page structureListPage[T]
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the server returned an unparseable structure list", err)
	}
	if page.NextCursor != nil && *page.NextCursor != "" {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the structure list returned a pagination cursor this client does not follow", nil)
	}
	return page.Items, nil
}

// getStructureObject performs one canonical structure object GET.
func getStructureObject[T any](c *Client, ctx context.Context, path string) (*T, error) {
	resp, body, err := c.doReview(ctx, http.MethodGet, path, nil, nil, "", "", "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeErrorEnvelope(resp.StatusCode, body)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/vnd.i18n.canonical+json" {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the server returned a non-contract structure object response", nil)
	}
	var object T
	if err := json.Unmarshal(body, &object); err != nil {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the server returned an unparseable structure object", err)
	}
	return &object, nil
}

// mutateStructure performs one idempotent structure mutation with a JSON
// body and classifies the outcome (first success, replay, recorded failure,
// 409 payload mismatch, 410 expiry).
func mutateStructure(c *Client, ctx context.Context, method, path string, body any, options MutationOptions) (result any, replayed bool, err error) {
	idempotencyKey, err := c.nextIdempotencyKey(options.IdempotencyKey)
	if err != nil {
		return nil, false, err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, false, NewLocalError(CodeLocalInvalidArgument, "could not encode the structure mutation body", err)
	}
	resp, respBody, err := c.do(ctx, method, path, nil, raw, idempotencyKey)
	if err != nil {
		return nil, false, err
	}
	return ClassifyMutationResponse(resp, respBody)
}

// CreateApplication creates an application with its explicit initial
// aggregate (P7-007, DOM-003): instance-administrator only, the initial
// Owner defaults to the creator, and no implicit resources are created.
func (c *Client) CreateApplication(ctx context.Context, req CreateApplicationRequest, options MutationOptions) (result any, replayed bool, err error) {
	return mutateStructure(c, ctx, http.MethodPost, applicationsPath, req, options)
}

// ListApplications lists the applications the caller holds any
// authorization relationship with (no existence oracle).
func (c *Client) ListApplications(ctx context.Context) ([]ApplicationResource, error) {
	return getStructureList[ApplicationResource](c, ctx, applicationsPath)
}

// GetApplication reads one application read model.
func (c *Client) GetApplication(ctx context.Context, application string) (*ApplicationResource, error) {
	return getStructureObject[ApplicationResource](c, ctx, applicationPath(application))
}

// UpdateApplication changes an application's display name
// (application.manage).
func (c *Client) UpdateApplication(ctx context.Context, application, displayName string, options MutationOptions) (result any, replayed bool, err error) {
	return mutateStructure(c, ctx, http.MethodPatch, applicationPath(application), map[string]any{"displayName": displayName}, options)
}

// CreateEnvironment appends one environment to the application
// (application.manage; creation appends in request order, DOM-006).
func (c *Client) CreateEnvironment(ctx context.Context, application, environmentSlug, displayName string, options MutationOptions) (result any, replayed bool, err error) {
	path := fmt.Sprintf("%s/environments", applicationPath(application))
	body := map[string]any{"environmentSlug": environmentSlug, "displayName": displayName}
	return mutateStructure(c, ctx, http.MethodPost, path, body, options)
}

// GetEnvironment reads one environment read model.
func (c *Client) GetEnvironment(ctx context.Context, application, environment string) (*EnvironmentResource, error) {
	path := fmt.Sprintf("%s/environments/%s", applicationPath(application), url.PathEscape(environment))
	return getStructureObject[EnvironmentResource](c, ctx, path)
}

// UpdateEnvironment changes one environment's display name
// (application.manage).
func (c *Client) UpdateEnvironment(ctx context.Context, application, environment, displayName string, options MutationOptions) (result any, replayed bool, err error) {
	path := fmt.Sprintf("%s/environments/%s", applicationPath(application), url.PathEscape(environment))
	return mutateStructure(c, ctx, http.MethodPatch, path, map[string]any{"displayName": displayName}, options)
}

// ReorderEnvironments sets the environment linear order (application.manage,
// DOM-006). The slugs must be exactly the application's environments.
func (c *Client) ReorderEnvironments(ctx context.Context, application string, environmentSlugs []string, options MutationOptions) (result any, replayed bool, err error) {
	path := fmt.Sprintf("%s/environment-order", applicationPath(application))
	return mutateStructure(c, ctx, http.MethodPut, path, map[string]any{"environmentSlugs": environmentSlugs}, options)
}

// ListLanguages lists the application's ordered languages.
func (c *Client) ListLanguages(ctx context.Context, application string) ([]LanguageResource, error) {
	path := fmt.Sprintf("%s/languages", applicationPath(application))
	return getStructureList[LanguageResource](c, ctx, path)
}

// AddLanguage adds one language to the application (application.manage).
// Display names resolve from the catalog for predefined locales; custom
// locales carry no catalog entry (DOM-004).
func (c *Client) AddLanguage(ctx context.Context, application, locale string, custom bool, options MutationOptions) (result any, replayed bool, err error) {
	path := fmt.Sprintf("%s/languages", applicationPath(application))
	body := map[string]any{"locale": locale, "custom": custom}
	return mutateStructure(c, ctx, http.MethodPost, path, body, options)
}

// ReorderLanguages sets the language order (application.manage, DOM-004).
// The locales must be exactly the application's languages.
func (c *Client) ReorderLanguages(ctx context.Context, application string, locales []string, options MutationOptions) (result any, replayed bool, err error) {
	path := fmt.Sprintf("%s/language-order", applicationPath(application))
	return mutateStructure(c, ctx, http.MethodPut, path, map[string]any{"locales": locales}, options)
}

// SetSourceLocale changes the application's default source locale
// (application.manage, DOM-004). Structure-revision effects follow the
// ADR-0030 rules: a source change that alters the declared locale list
// changes export hashes; a default-source-only change does not.
func (c *Client) SetSourceLocale(ctx context.Context, application, locale string, options MutationOptions) (result any, replayed bool, err error) {
	path := fmt.Sprintf("%s/source-locale", applicationPath(application))
	return mutateStructure(c, ctx, http.MethodPut, path, map[string]any{"locale": locale}, options)
}

// ListNamespaces lists the application's namespaces.
func (c *Client) ListNamespaces(ctx context.Context, application string) ([]NamespaceResource, error) {
	path := fmt.Sprintf("%s/namespaces", applicationPath(application))
	return getStructureList[NamespaceResource](c, ctx, path)
}

// GetNamespace reads one namespace read model.
func (c *Client) GetNamespace(ctx context.Context, application, namespace string) (*NamespaceResource, error) {
	path := fmt.Sprintf("%s/namespaces/%s", applicationPath(application), url.PathEscape(namespace))
	return getStructureObject[NamespaceResource](c, ctx, path)
}

// CreateNamespace creates one namespace (application.manage, DOM-005).
func (c *Client) CreateNamespace(ctx context.Context, application, namespaceSlug, displayName string, options MutationOptions) (result any, replayed bool, err error) {
	path := fmt.Sprintf("%s/namespaces", applicationPath(application))
	body := map[string]any{"namespaceSlug": namespaceSlug, "displayName": displayName}
	return mutateStructure(c, ctx, http.MethodPost, path, body, options)
}

// UpdateNamespace changes one namespace's display name
// (application.manage).
func (c *Client) UpdateNamespace(ctx context.Context, application, namespace, displayName string, options MutationOptions) (result any, replayed bool, err error) {
	path := fmt.Sprintf("%s/namespaces/%s", applicationPath(application), url.PathEscape(namespace))
	return mutateStructure(c, ctx, http.MethodPatch, path, map[string]any{"displayName": displayName}, options)
}
