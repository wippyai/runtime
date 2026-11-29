// SPDX-License-Identifier: MPL-2.0

package cmd

import (
	"encoding/json"
	"fmt"
	"mime"
	"strings"

	"github.com/go-json-experiment/json/jsontext"
	"github.com/wippyai/go-lua/types/diag"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	apidi "github.com/wippyai/runtime/api/service/di"
)

const contractSchemaCode = "C0001"

func lintContractSchemas(result *LintResult, decoder payload.Transcoder, entries []registry.Entry, namespaces []string, minSeverity severity) {
	before := len(result.Diagnostics)
	for _, entry := range entries {
		if entry.Kind != apidi.Definition || (len(namespaces) > 0 && !matchesNSFilter(entry.ID.NS, namespaces)) {
			continue
		}
		result.TotalEntries++
		if minSeverity > severityWarning || entry.Data == nil {
			continue
		}
		id := entry.ID.String()
		var cfg apidi.DefinitionConfig
		if err := decoder.Unmarshal(entry.Data, &cfg); err != nil {
			result.addContractWarning(id, fmt.Sprintf("cannot read contract definition: %v", err))
			continue
		}
		for _, method := range cfg.Methods {
			result.checkMethodSchemas(id, method.Name, "input_schemas", method.InputSchemas)
			result.checkMethodSchemas(id, method.Name, "output_schemas", method.OutputSchemas)
		}
	}
	if len(result.Diagnostics) > before {
		sortLintResults(result)
	}
}

func (result *LintResult) checkMethodSchemas(id, method, direction string, schemas []apidi.SchemaConfig) {
	for i, schema := range schemas {
		if err := contractSchemaJSONError(schema); err != nil {
			result.addContractWarning(id, fmt.Sprintf("method %q %s[%d]: invalid JSON schema document: %v", method, direction, i, err))
		}
	}
}

func (result *LintResult) addContractWarning(id, message string) {
	result.WarningCount++
	result.Diagnostics = append(result.Diagnostics, Diagnostic{
		EntryID: id, Code: contractSchemaCode, Severity: "warning", Message: message,
	})
	result.RichDiagnostics = append(result.RichDiagnostics, RichDiagnostic{
		EntryID: id, displayCode: contractSchemaCode,
		Diag: diag.Diagnostic{Severity: diag.SeverityWarning, Position: diag.Position{File: id}, Message: message},
	})
}

// File-backed definitions arrive as strings containing the document.
func contractSchemaJSONError(schema apidi.SchemaConfig) error {
	media, _, err := mime.ParseMediaType(schema.Format)
	if err != nil || (media != "application/json" && !strings.HasSuffix(media, "+json")) || len(schema.Definition) == 0 {
		return nil
	}
	raw := []byte(schema.Definition)
	if jsontext.Value(raw).Kind() == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
		raw = []byte(text)
	}
	doc := jsontext.Value(raw)
	if doc.IsValid() {
		return nil
	}
	invalid := doc.Clone()
	return invalid.Format()
}
