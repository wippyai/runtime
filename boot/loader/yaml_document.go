// SPDX-License-Identifier: MPL-2.0

package loader

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/wippyai/runtime/api/payload"
)

// yamlDocumentHeaders consumes the private document produced by interpolation.
// Keep application values in the YAML decoder's representation. Passing the
// entries back through JSON would turn every integer into a float64.
func (ep *EntryProcessor) yamlDocumentHeaders(doc map[string]any) (FileContent, error) {
	if _, err := normalizeYAMLValue(doc); err != nil {
		return FileContent{}, err
	}
	headers := make(map[string]any, 5)
	var entries []map[string]any
	var fileMeta map[string]any
	// The previous JSON bridge processed case aliases in sorted key order.
	for _, key := range slices.Sorted(maps.Keys(doc)) {
		value := doc[key]
		switch strings.ToLower(key) {
		case "entries":
			list, ok := value.([]any)
			if !ok {
				if value == nil {
					entries = nil
					continue
				}
				return FileContent{}, fmt.Errorf("entries must be an array")
			}
			entries = make([]map[string]any, len(list))
			for i, item := range list {
				entry, ok := item.(map[string]any)
				if !ok && item != nil {
					return FileContent{}, fmt.Errorf("entry[%d] must be an object", i)
				}
				entries[i] = entry
			}
		case "meta":
			meta, ok := value.(map[string]any)
			if !ok && value != nil {
				return FileContent{}, fmt.Errorf("meta must be an object")
			}
			if fileMeta == nil || meta == nil {
				fileMeta = meta
			} else {
				maps.Copy(fileMeta, meta)
			}
		case "name", "namespace", "kind", "version":
			headers[key] = value
		}
	}

	var content FileContent
	if err := ep.transcoder.Unmarshal(payload.New(headers), &content); err != nil {
		return FileContent{}, err
	}
	content.RawEntries = entries
	content.Meta = fileMeta
	return content, nil
}

// Preserve the file loader's existing timestamp strings and JSON-compatible
// value restrictions. Interpolation owns these maps and slices.
func normalizeYAMLValue(value any) (any, error) {
	switch v := value.(type) {
	case time.Time:
		text, err := v.MarshalText()
		return string(text), err
	case float64:
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return nil, fmt.Errorf("unsupported YAML number %v", v)
		}
	case map[any]any:
		return nil, fmt.Errorf("YAML object keys must be strings")
	case map[string]any:
		for k, item := range v {
			normalized, err := normalizeYAMLValue(item)
			if err != nil {
				return nil, err
			}
			v[k] = normalized
		}
	case []any:
		for i, item := range v {
			normalized, err := normalizeYAMLValue(item)
			if err != nil {
				return nil, err
			}
			v[i] = normalized
		}
	}
	return value, nil
}
