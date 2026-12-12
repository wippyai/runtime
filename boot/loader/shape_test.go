// SPDX-License-Identifier: MPL-2.0

package loader

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/boot/loader/interpolate"
)

func TestSingleAndBatchPayloadParity(t *testing.T) {
	suite := NewTestSuite()
	for _, doc := range []string{
		"namespace: app\nname: greet\nkind: function.lua\nmethod: run\nsource: return",
		"namespace: app\nname: greet\nkind: function.lua\ndata: {method: run, source: return}",
		"namespace: app\nentries: [{name: greet, kind: function.lua, source: return, method: run}]",
		"namespace: app\nentries: [{name: greet, kind: function.lua, data: {method: run, source: return}}]",
	} {
		t.Run(doc, func(t *testing.T) {
			entries, err := ExtractDependenciesToEntries(payload.NewPayload([]byte(doc), payload.YAML), suite.transcoder)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Equal(t, "app:greet", entries[0].ID.String())
			require.Equal(t, map[string]any{"method": "run", "source": "return"}, entries[0].Data.Data())
		})
	}
}

func TestLoadSingleEntryFileSource(t *testing.T) {
	suite := NewTestSuite()
	ldr := NewLoader(suite.transcoder, nil, interpolate.NewEntryInterpolator(suite.transcoder, interpolate.WithInterpolator(interpolate.LoadFile)))
	files := fstest.MapFS{
		"api/_index.yaml": {Data: []byte("namespace: app\nname: greet\nkind: function.lua\nmethod: run\nsource: file://greet.lua\nmeta: {role: public}\n")},
		"api/greet.lua":   {Data: []byte("return { run = function() return 1 end }")},
	}
	entries, err := ldr.LoadFS(ctxapi.NewRootContext(), files)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "public", entries[0].Meta["role"])
	require.Equal(t, map[string]any{"source": string(files["api/greet.lua"].Data), "method": "run"}, entries[0].Data.Data())
}

func TestSingleEntryExplicitDataPreservesNestedFields(t *testing.T) {
	suite := NewTestSuite()
	doc := `{"namespace":"demo","kind":"registry.entry","name":"record","data":{"name":"customer","version":"2"},"ignored":true}`
	entries, err := ExtractDependenciesToEntries(payload.NewPayload([]byte(doc), payload.JSON), suite.transcoder)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, map[string]any{"name": "customer", "version": "2"}, entries[0].Data.Data())
}

func TestIncompleteSingleEntry(t *testing.T) {
	suite := NewTestSuite()
	for _, field := range []string{"name: hello", "kind: function.lua"} {
		_, err := ExtractDependenciesToEntries(payload.NewPayload([]byte("namespace: app\n"+field), payload.YAML), suite.transcoder)
		require.Error(t, err)
	}
}
