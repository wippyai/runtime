// SPDX-License-Identifier: MPL-2.0

package loader

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/wippyai/runtime/api/attrs"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
)

// ValidationError represents a validation error with context
type ValidationError struct {
	Field   string
	Message string
	Index   int // For array validation errors
}

func (e ValidationError) Error() string {
	if e.Index >= 0 {
		return fmt.Sprintf("entry[%d].%s: %s", e.Index, e.Field, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

// SkipFileError indicates file should be skipped silently
type SkipFileError struct {
	Reason string
}

func (e SkipFileError) Error() string {
	return fmt.Sprintf("skip file: %s", e.Reason)
}

// ProcessingError represents an error during entry processing
type ProcessingError struct {
	Err       error
	Operation string
	EntryID   string
}

func (e ProcessingError) Error() string {
	return fmt.Sprintf("processing error in %s for entry %s: %v", e.Operation, e.EntryID, e.Err)
}

func (e ProcessingError) Unwrap() error {
	return e.Err
}

// Export represents a capability that a module/system makes available to dependent modules
type Export struct {
	Targets map[string]string `json:"targets,omitempty" yaml:"targets,omitempty"`
	Name    string            `json:"name" yaml:"name"`
}

// FileContent represents the structure of a registry configuration file.
// It supports both single entry and batch entries formats, with common
// metadata that can be applied to all entries in a file.
type FileContent struct {
	Meta       attrs.Bag        `json:"meta,omitempty" yaml:"meta,omitempty"`
	Data       map[string]any   `json:",inline"`
	Version    string           `json:"version,omitempty" yaml:"version,omitempty"`
	Namespace  string           `json:"namespace"`
	Name       string           `json:"name,omitempty" yaml:"name,omitempty"`
	Kind       string           `json:"kind,omitempty" yaml:"kind,omitempty"`
	RawEntries []map[string]any `json:"entries,omitempty" yaml:"entries,omitempty"`
}

// EntryProcessor handles the processing of registry entries
type EntryProcessor struct {
	transcoder payload.Transcoder
	validator  *EntryValidator
}

// NewEntryProcessor creates a new entry processor with the given transcoder
func NewEntryProcessor(transcoder payload.Transcoder) *EntryProcessor {
	return &EntryProcessor{
		transcoder: transcoder,
		validator:  NewEntryValidator(),
	}
}

// ExtractDependenciesToEntries extracts and processes dependencies to registry entries
func (ep *EntryProcessor) ExtractDependenciesToEntries(ctx context.Context, p payload.Payload) ([]registry.Entry, error) {
	return ep.extractEntries(ctx, p, nil)
}

func (ep *EntryProcessor) extractEntries(ctx context.Context, p payload.Payload, file *FilePayload) ([]registry.Entry, error) {
	raw, candidateErr := ep.entryFileCandidate(p)
	if candidateErr == nil && raw == nil {
		return []registry.Entry{}, nil
	}

	var content FileContent
	if candidateErr != nil {
		// Preserve support for codecs that can only unmarshal a typed manifest.
		if err := ep.transcoder.Unmarshal(p, &content); err != nil {
			return nil, NewUnmarshalContentError(err)
		}
		raw = map[string]any{"data": ep.extractCustomFields(content.Data)}
	} else {
		var err error
		if file != nil && file.Format() == payload.YAML {
			content, err = ep.yamlDocumentHeaders(raw)
		} else {
			content, err = ep.unmarshalHeaders(p)
		}
		if err != nil {
			return nil, NewUnmarshalContentError(err)
		}
	}

	if err := ep.validator.ValidateFileContent(&content); err != nil {
		// Skip files silently if they don't have required headers
		var skipErr SkipFileError
		if errors.As(err, &skipErr) {
			return []registry.Entry{}, nil
		}
		return nil, NewValidationFailedError(err)
	}

	entries := make([]registry.Entry, 0)

	// Process batch entries
	batchEntries, err := ep.processBatchEntries(ctx, &content)
	if err != nil {
		return nil, err
	}
	entries = append(entries, batchEntries...)

	// Process single entry if applicable
	if (content.Name == "" || content.Kind == "") && (content.RawEntries != nil || file == nil || !isStrictManifestSource(file.Source())) {
		return entries, nil
	}
	singleEntry, err := ep.processSingleEntry(ctx, &content, raw)
	if err != nil {
		return nil, err
	}
	if singleEntry != nil {
		entries = append(entries, *singleEntry)
	}

	return entries, nil
}

// entryFileCandidate cheaply separates Wippy entry manifests from arbitrary
// JSON/YAML files that may live in packaged assets. Only manifest-shaped objects
// should reach the strict FileContent unmarshal; arrays/scalars and ordinary
// objects without a namespace are not registry entry files.
func (ep *EntryProcessor) entryFileCandidate(p payload.Payload) (map[string]any, error) {
	var value any
	decoded, err := ep.transcoder.Transcode(p, payload.Golang)
	if err == nil {
		value = decoded.Data()
	} else if err := ep.transcoder.Unmarshal(p, &value); err != nil {
		return nil, err
	}

	obj, ok := value.(map[string]any)
	if !ok {
		return nil, nil
	}

	if _, ok := obj["namespace"]; !ok {
		return nil, nil
	}
	return obj, nil
}

// Decode the structural fields independently of the application-defined payload.
// Single entries accept the same scalar, list and object payloads as batch entries.
func (ep *EntryProcessor) unmarshalHeaders(p payload.Payload) (FileContent, error) {
	var header struct {
		Meta       attrs.Bag        `json:"meta" yaml:"meta"`
		Data       map[string]any   `json:"-" yaml:"-"`
		Version    string           `json:"version" yaml:"version"`
		Namespace  string           `json:"namespace" yaml:"namespace"`
		Name       string           `json:"name" yaml:"name"`
		Kind       string           `json:"kind" yaml:"kind"`
		RawEntries []map[string]any `json:"entries" yaml:"entries"`
	}
	if err := ep.transcoder.Unmarshal(p, &header); err != nil {
		return FileContent{}, err
	}
	return FileContent(header), nil
}

// processBatchEntries processes the entries array from the file content
func (ep *EntryProcessor) processBatchEntries(ctx context.Context, content *FileContent) ([]registry.Entry, error) {
	entries := make([]registry.Entry, 0, len(content.RawEntries))

	for i, rawEntry := range content.RawEntries {
		entry, err := ep.processRawEntry(ctx, content, rawEntry, i)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}

	return entries, nil
}

// processRawEntry processes a single raw entry from the batch
func (ep *EntryProcessor) processRawEntry(_ context.Context, content *FileContent, rawEntry map[string]any, index int) (registry.Entry, error) {
	// Validate required fields
	if err := ep.validator.ValidateRawEntry(rawEntry, index); err != nil {
		if name := rawEntryName(rawEntry); name != "" {
			return registry.Entry{}, ProcessingError{Operation: "validate", EntryID: name, Err: err}
		}
		return registry.Entry{}, err
	}

	name := rawEntry["name"].(string)
	kind := rawEntry["kind"].(string)

	// Extract and merge metadata
	entryMeta := ep.extractMetadata(rawEntry)
	mergedMeta := ep.mergeMetadata(content.Meta, entryMeta)

	var dataContent any
	if d, ok := rawEntry["data"]; ok {
		dataContent = d
	} else {
		dataContent = ep.extractDataFields(rawEntry)
	}
	entryData := payload.New(dataContent)

	entry := registry.Entry{
		ID:   registry.NewID(content.Namespace, name),
		Kind: kind,
		Meta: mergedMeta,
		Data: entryData,
	}

	return entry, nil
}

func rawEntryName(rawEntry map[string]any) string {
	if rawEntry == nil {
		return ""
	}
	name, ok := rawEntry["name"].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(name)
}

// processSingleEntry processes a single entry format if applicable.
// Returns nil, nil when the content is not a single entry format.
func (ep *EntryProcessor) processSingleEntry(_ context.Context, content *FileContent, raw map[string]any) (*registry.Entry, error) {
	// Only process if no batch entries and single entry fields are present
	if len(content.RawEntries) > 0 || (content.Name == "" && content.Kind == "") {
		return nil, nil //nolint:nilnil // intentional: nil means not applicable
	}

	// Validate single entry
	if err := ep.validator.ValidateSingleEntry(content); err != nil {
		return nil, err
	}

	// Merge metadata
	mergedMeta := ep.mergeMetadata(content.Meta, nil)

	// Preserve the complete explicit payload, including keys that would be
	// structural at document level. Otherwise collect the flattened fields
	// from the original object, since struct decoding discards unknown fields.
	dataContent, explicit := raw["data"]
	if !explicit {
		dataContent = ep.extractCustomFields(raw)
	}

	entry := registry.Entry{
		ID:   registry.NewID(content.Namespace, content.Name),
		Kind: content.Kind,
		Meta: mergedMeta,
		Data: payload.New(dataContent),
	}

	return &entry, nil
}

// extractMetadata extracts metadata from a raw entry
func (ep *EntryProcessor) extractMetadata(rawEntry map[string]any) attrs.Bag {
	if metaRaw, ok := rawEntry["meta"]; ok && metaRaw != nil {
		if metaMap, ok := metaRaw.(map[string]any); ok {
			return metaMap
		}
	}
	return nil
}

// extractDataFields extracts data fields from raw entry, excluding structural fields
func (ep *EntryProcessor) extractDataFields(rawEntry map[string]any) map[string]any {
	excluded := map[string]bool{
		"name": true,
		"kind": true,
		"meta": true,
		"data": true,
	}

	result := make(map[string]any)
	for k, v := range rawEntry {
		if !excluded[k] {
			result[k] = v
		}
	}
	return result
}

// extractCustomFields extracts custom fields from FileContent.Data, excluding structural fields
func (ep *EntryProcessor) extractCustomFields(data map[string]any) map[string]any {
	excluded := map[string]bool{
		"namespace":    true,
		"name":         true,
		"kind":         true,
		"meta":         true,
		"version":      true,
		"requirements": true,
		"entries":      true,
	}

	result := make(map[string]any)
	for k, v := range data {
		if !excluded[k] {
			result[k] = v
		}
	}
	return result
}

// mergeMetadata merges base and override metadata with proper handling of different types
func (ep *EntryProcessor) mergeMetadata(baseMeta, overrideMeta attrs.Bag) attrs.Bag {
	if baseMeta == nil {
		return overrideMeta
	}
	if overrideMeta == nil {
		return baseMeta
	}

	merged := make(attrs.Bag)

	// Copy base metadata
	for k, v := range baseMeta {
		merged[k] = v
	}

	// Override with override metadata
	for k, v := range overrideMeta {
		merged[k] = v
	}

	return merged
}

// EntryValidator handles validation of registry entries
type EntryValidator struct{}

// NewEntryValidator creates a new entry validator
func NewEntryValidator() *EntryValidator {
	return &EntryValidator{}
}

// ValidateFileContent validates the overall file content structure
func (ev *EntryValidator) ValidateFileContent(content *FileContent) error {
	if content == nil {
		return &ValidationError{Field: "content", Message: "content cannot be nil"}
	}

	// If no namespace, skip file silently (not a wippy entry file)
	if strings.TrimSpace(content.Namespace) == "" {
		return SkipFileError{Reason: "no namespace header"}
	}

	// Validate that we have either batch entries or single entry format
	// Empty entries array is valid (returns empty result)
	// Only fail if we have no entries array AND no single entry fields
	// Note: An empty entries array (RawEntries = []) is considered valid
	if content.RawEntries == nil && content.Name == "" && content.Kind == "" {
		return &ValidationError{Field: "entries", Message: "either entries array or single entry (name/kind) must be provided"}
	}

	return nil
}

// ValidateRawEntry validates a single raw entry
func (ev *EntryValidator) ValidateRawEntry(rawEntry map[string]any, index int) error {
	if rawEntry == nil {
		return &ValidationError{Field: "entry", Message: "entry cannot be nil", Index: index}
	}

	name, ok := rawEntry["name"].(string)
	if !ok || strings.TrimSpace(name) == "" {
		return &ValidationError{Field: "name", Message: "name is required and must be a non-empty string", Index: index}
	}

	kind, ok := rawEntry["kind"].(string)
	if !ok || strings.TrimSpace(kind) == "" {
		return &ValidationError{Field: "kind", Message: "kind is required and must be a non-empty string", Index: index}
	}

	return nil
}

// ValidateSingleEntry validates a single entry format
func (ev *EntryValidator) ValidateSingleEntry(content *FileContent) error {
	if strings.TrimSpace(content.Name) == "" {
		return &ValidationError{Field: "name", Message: "name is required for single entry format"}
	}

	if strings.TrimSpace(content.Kind) == "" {
		return &ValidationError{Field: "kind", Message: "kind is required for single entry format"}
	}

	return nil
}

// ExtractDependenciesToEntries is a legacy function for backward compatibility
func ExtractDependenciesToEntries(p payload.Payload, dtt payload.Transcoder) ([]registry.Entry, error) {
	processor := NewEntryProcessor(dtt)
	return processor.ExtractDependenciesToEntries(ctxapi.NewRootContext(), p)
}
