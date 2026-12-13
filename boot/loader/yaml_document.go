// SPDX-License-Identifier: MPL-2.0

package loader

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wippyai/runtime/api/payload"
)

// yamlDocumentHeaders consumes the private document produced by interpolation.
// Keep application values in the YAML decoder's representation. Passing the
// entries back through JSON would turn every integer into a float64.
func (ep *EntryProcessor) yamlDocumentHeaders(doc map[string]any) (FileContent, error) {
	normalized, err := yamlHeaderMap(doc)
	if err != nil {
		return FileContent{}, err
	}
	if normalized != nil {
		doc = normalized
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
				fileMeta = maps.Clone(fileMeta)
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

// Return a replacement only when the historical JSON header decode would
// change a value. Single-entry data uses the original interpolated document.
func yamlHeaderReplacement(value any) (any, error) {
	switch v := value.(type) {
	case time.Time:
		text, err := v.MarshalText()
		return string(text), err
	case string:
		if !utf8.ValidString(v) {
			return string([]rune(v)), nil
		}
	case float64:
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return nil, fmt.Errorf("unsupported YAML number %v", v)
		}
	case map[any]any:
		return yamlJSONKeys(v)
	case map[string]any:
		normalized, err := yamlHeaderMap(v)
		if err != nil || normalized != nil {
			return normalized, err
		}
	case []any:
		var normalized []any
		for i, item := range v {
			replacement, err := yamlHeaderReplacement(item)
			if err != nil {
				return nil, err
			}
			if replacement != nil {
				if normalized == nil {
					normalized = slices.Clone(v)
				}
				normalized[i] = replacement
			}
		}
		if normalized != nil {
			return normalized, nil
		}
	}
	return nil, nil
}

func yamlHeaderMap(fields map[string]any) (map[string]any, error) {
	var normalized map[string]any
	for k, item := range fields {
		if !utf8.ValidString(k) {
			return yamlJSONKeys(fields)
		}
		replacement, err := yamlHeaderReplacement(item)
		if err != nil {
			return nil, err
		}
		if replacement != nil {
			if normalized == nil {
				normalized = maps.Clone(fields)
			}
			normalized[k] = replacement
		}
	}
	return normalized, nil
}

// Let the JSON codec apply its own object-key rules for non-string or binary
// YAML keys. Decoding positions lets us recover each original typed value
// even when conversion replaces a key or multiple keys encode to the same name.
func yamlJSONKeys[K comparable](fields map[K]any) (map[string]any, error) {
	positions := make(map[K]int, len(fields))
	values := make([]any, 0, len(fields))
	for key, item := range fields {
		replacement, err := yamlHeaderReplacement(item)
		if err != nil {
			return nil, err
		}
		if replacement != nil {
			item = replacement
		}
		positions[key] = len(values)
		values = append(values, item)
	}
	encoded, err := json.Marshal(positions)
	if err != nil {
		return nil, err
	}
	var names map[string]int
	if err := json.Unmarshal(encoded, &names); err != nil {
		return nil, err
	}
	result := make(map[string]any, len(names))
	for name, index := range names {
		result[name] = values[index]
	}
	return result, nil
}
