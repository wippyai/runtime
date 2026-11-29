// SPDX-License-Identifier: MPL-2.0

package cmd

import (
	"context"
	"os"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestLintContractSchemas(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("src", 0o755))
	require.NoError(t, os.WriteFile("wippy.lock", []byte("directories:\n  src: ./src\n  modules: .wippy\n"), 0o600))
	require.NoError(t, os.WriteFile("src/schema.json", []byte(`{"type":"integer"}`), 0o600))
	require.NoError(t, os.WriteFile("src/_index.yaml", []byte(`version: "1.0"
namespace: app
entries:
  - name: sample
    kind: contract.definition
    methods:
      - name: lookup
        input_schemas:
          - {format: application/json, definition: {type: object}}
          - {format: application/json, definition: file://schema.json}
          - {format: text/plain, definition: arbitrary}
          - {format: application/json}
          - {format: "application/schema+json; charset=utf-8", definition: '{"a":1,"a":2}'}
        output_schemas:
          - {format: application/json, definition: '{} {}'}
`), 0o600))
	setTestConfigFiles(t)
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	entries, decoder, err := loadRegistryEntries(cmd, "wippy.lock")
	require.NoError(t, err)
	result := &LintResult{}
	lintContractSchemas(result, decoder, entries, []string{"app"}, severityWarning)
	require.Equal(t, 1, result.TotalEntries)
	require.Equal(t, 2, result.WarningCount)
	require.Len(t, result.Diagnostics, 2)
	require.Len(t, result.RichDiagnostics, 2)
	for _, d := range result.Diagnostics {
		require.Equal(t, "app:sample", d.EntryID)
		require.Equal(t, "C0001", d.Code)
		require.Equal(t, "warning", d.Severity)
	}
	require.Contains(t, result.Diagnostics[0].Message, `method "lookup" input_schemas[4]`)
	require.Contains(t, result.Diagnostics[1].Message, `method "lookup" output_schemas[0]`)
	filtered := &LintResult{}
	lintContractSchemas(filtered, decoder, entries, []string{"elsewhere"}, severityWarning)
	require.Zero(t, filtered.TotalEntries)
	lintContractSchemas(filtered, decoder, entries, nil, severityError)
	require.Equal(t, 1, filtered.TotalEntries)
	require.Empty(t, filtered.Diagnostics)
}
