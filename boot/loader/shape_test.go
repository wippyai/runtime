// SPDX-License-Identifier: MPL-2.0

package loader

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/boot/loader/interpolate"
	syspayload "github.com/wippyai/runtime/system/payload"
	jsoncodec "github.com/wippyai/runtime/system/payload/json"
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
	ldr := NewLoader(suite.transcoder, nil, interpolate.NewEntryInterpolator(suite.transcoder))
	for _, field := range []string{"name: hello", "kind: function.lua"} {
		doc := []byte("namespace: app\n" + field)
		files := fstest.MapFS{
			"_index.yaml": {Data: doc},
			"asset.yaml":  {Data: doc},
		}
		_, err := ldr.LoadFile(ctxapi.NewRootContext(), files, "_index.yaml")
		require.Error(t, err)
		entries, err := ldr.LoadFile(ctxapi.NewRootContext(), files, "asset.yaml")
		require.NoError(t, err)
		require.Empty(t, entries)
	}
}

func TestEmptyBatchWithName(t *testing.T) {
	suite := NewTestSuite()
	ldr := NewLoader(suite.transcoder, nil, interpolate.NewEntryInterpolator(suite.transcoder))
	files := fstest.MapFS{"_index.yaml": {Data: []byte("namespace: app\nname: bundle\nentries: []")}}
	entries, err := ldr.LoadFS(ctxapi.NewRootContext(), files)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestExplicitSingleEntryPayloadShapes(t *testing.T) {
	suite := NewTestSuite()
	for _, format := range []payload.Format{payload.JSON, payload.YAML} {
		for _, data := range []string{`"hello"`, `["alpha","beta"]`, `17`, `true`, `null`, `{}`, `{"name":"nested"}`} {
			single := `{"namespace":"demo","name":"record","kind":"registry.entry","data":` + data + `}`
			batch := `{"namespace":"demo","entries":[{"name":"record","kind":"registry.entry","data":` + data + `}]}`
			extract := func(t *testing.T, document string) any {
				t.Helper()
				entries, err := ExtractDependenciesToEntries(payload.NewPayload([]byte(document), format), suite.transcoder)
				require.NoError(t, err, "%s", document)
				require.Len(t, entries, 1)
				if entries[0].Data == nil {
					return nil
				}
				return entries[0].Data.Data()
			}
			t.Run(format+"/"+data, func(t *testing.T) {
				require.Equal(t, extract(t, batch), extract(t, single))
			})
		}
	}
}

func TestSingleEntryWithOnlyUnmarshaler(t *testing.T) {
	transcoder := syspayload.NewTranscoder()
	transcoder.RegisterUnmarshaler(payload.JSON, &jsoncodec.ToGolang{})
	doc := `{"namespace":"app","kind":"registry.entry","name":"hello","data":"world"}`
	entries, err := ExtractDependenciesToEntries(payload.NewPayload(doc, payload.JSON), transcoder)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "world", entries[0].Data.Data())
}
