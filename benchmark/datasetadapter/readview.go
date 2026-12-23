package datasetadapter

import (
	"bytes"
	"context"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/internal/canonical"
)

// ValidateNamespaceCJSONReadView validates the actual product canonical JSON
// namespace view through the dataset reference-acceptance path. The returned
// CJSONView is the exact body and recomputed evidence used for that result; it
// is generated product-codec evidence, not a real backend or HTTP response.
func ValidateNamespaceCJSONReadView(ctx context.Context, generator *dataset.Generator, application, environment, namespace int, options CJSONSnapshotOptions) (dataset.NamespaceReadViewValidation, CJSONView, error) {
	validator := &cjsonProductReadViewValidator{options: options}
	validation, err := dataset.ValidateNamespaceReadViewWithOptions(ctx, generator, application, environment, namespace, dataset.NamespaceReadViewValidationOptions{
		Mode:                    dataset.ReadViewReferenceAcceptance,
		ProductCJSONv1Validator: validator,
	})
	return validation, validator.view, err
}

type cjsonProductReadViewValidator struct {
	options CJSONSnapshotOptions
	view    CJSONView
}

func (v *cjsonProductReadViewValidator) ValidateProductCJSONv1ReadView(ctx context.Context, namespaceView dataset.NamespaceView) (dataset.ProductCJSONv1ReadViewResult, error) {
	snapshot, err := NamespaceCJSONSnapshot(ctx, namespaceView, v.options)
	if err != nil {
		return dataset.ProductCJSONv1ReadViewResult{}, err
	}
	encoded, _, err := NewCJSONView(ctx, snapshot, CJSONFormatJSON)
	if err != nil {
		return dataset.ProductCJSONv1ReadViewResult{}, err
	}
	v.view = encoded
	validated, err := ValidateCJSONView(encoded, snapshot, encoded.Evidence)
	if err != nil {
		return dataset.ProductCJSONv1ReadViewResult{}, err
	}
	v.view.Evidence = validated.Evidence
	result := dataset.ProductCJSONv1ReadViewResult{
		Body:            append([]byte(nil), encoded.Body...),
		SchemaVersion:   CJSONViewSchema,
		Format:          CJSONFormatJSON,
		Compliance:      CJSONViewCodec,
		MediaType:       encoded.MediaType,
		ContentEncoding: encoded.ContentEncoding,
		Evidence:        productReadViewEvidence(validated.Evidence),
		Errors:          append([]string(nil), validated.Errors...),
	}
	parsed, err := canonical.ParseSnapshot(encoded.Body)
	if err != nil {
		result.Errors = append(result.Errors, err.Error())
		return result, nil
	}
	second, err := EncodeCJSONView(ctx, snapshot, CJSONFormatJSON)
	result.Deterministic = err == nil && bytes.Equal(second.Body, encoded.Body)
	if err != nil {
		result.Errors = append(result.Errors, err.Error())
		return result, nil
	}
	result.ObservedLocales = int64(len(parsed.Locales))
	for _, namespace := range parsed.Namespaces {
		for _, key := range namespace.Keys {
			result.ObservedKeys++
			for locale, value := range key.Values {
				result.ObservedValues++
				if value.Present {
					result.PresentValues++
					if value.Text != "" {
						result.NonEmptyValues++
					}
				}
				if key.Revisions[locale] == dataset.InitialValueRevision {
					result.InitialRevisionValues++
				} else {
					result.InvalidRevisionValues++
				}
			}
		}
	}
	return result, nil
}

func productReadViewEvidence(evidence CJSONViewEvidence) dataset.ProductCJSONv1ReadViewEvidence {
	var namespace *string
	if evidence.Namespace != nil {
		copy := *evidence.Namespace
		namespace = &copy
	}
	return dataset.ProductCJSONv1ReadViewEvidence{
		SchemaSnapshot:       evidence.SchemaSnapshot,
		SchemaSHA256:         evidence.SchemaSHA256,
		CodecConformance:     evidence.CodecConformance,
		CodecVersion:         evidence.CodecVersion,
		ReadViewConfirmed:    evidence.ReadViewConfirmed,
		MediaType:            evidence.MediaType,
		ContentEncoding:      evidence.ContentEncoding,
		PayloadSHA256:        evidence.PayloadSHA256,
		RepresentationSHA256: evidence.RepresentationSHA256,
		Application:          evidence.Target.Application,
		Environment:          evidence.Target.Environment,
		Namespace:            namespace,
		ContentRevision:      evidence.RevisionVector.ContentRevision,
		StructureRevision:    evidence.RevisionVector.StructureRevision,
		ExportStructureHash:  evidence.RevisionVector.ExportStructureHash,
	}
}
