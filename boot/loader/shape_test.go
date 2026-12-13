// SPDX-License-Identifier: MPL-2.0

package loader

import (
	"encoding/json"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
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

func TestLoadYAMLNumericKinds(t *testing.T) {
	suite := NewTestSuite()
	ldr := NewLoader(suite.transcoder, nil, interpolate.NewEntryInterpolator(suite.transcoder))
	const fields = "small: 1, fractional: 1.0, large: 9007199254740993, nested: [9007199254740993]"
	for _, doc := range []string{
		"namespace: app\nname: test\nkind: registry.entry\ndata: {" + fields + "}",
		"namespace: app\nentries: [{name: test, kind: registry.entry, data: {" + fields + "}}]",
	} {
		files := fstest.MapFS{"_index.yaml": {Data: []byte(doc)}}
		entries, err := ldr.LoadFS(ctxapi.NewRootContext(), files)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		data := entries[0].Data.Data().(map[string]any)
		require.Equal(t, 1, data["small"])
		require.Equal(t, 1.0, data["fractional"])
		requireYAMLInteger(t, int64(9007199254740993), data["large"])
		require.Equal(t, data["large"], data["nested"].([]any)[0])
	}
}

func requireYAMLInteger(t *testing.T, want int64, got any) {
	t.Helper()
	switch n := got.(type) {
	case int:
		require.Equal(t, want, int64(n))
	case int64:
		require.Equal(t, want, n)
	default:
		t.Fatalf("expected YAML integer %d, got %T (%v)", want, got, got)
	}
}

func TestYAMLBatchTimestampAndInvalidValues(t *testing.T) {
	suite := NewTestSuite()
	ldr := NewLoader(suite.transcoder, nil, interpolate.NewEntryInterpolator(suite.transcoder))
	load := func(input string) ([]registry.Entry, error) {
		doc := "namespace: app\nentries: [{name: record, kind: registry.entry, data: " + input + "}]"
		return ldr.LoadFS(ctxapi.NewRootContext(), fstest.MapFS{"_index.yaml": {Data: []byte(doc)}})
	}
	entries, err := load("{day: 2026-12-12}")
	require.NoError(t, err)
	require.Equal(t, map[string]any{"day": "2026-12-12T00:00:00Z"}, entries[0].Data.Data())
	for _, value := range []string{".inf", ".nan", "{true: text}"} {
		_, err := load(value)
		require.Error(t, err, value)
	}
}

func TestYAMLFileKeepsNonNumericPayloadRepresentations(t *testing.T) {
	suite := NewTestSuite()
	ldr := NewLoader(suite.transcoder, nil, interpolate.NewEntryInterpolator(suite.transcoder))
	const fields = "{stamp: 2001-02-03, binary: !!binary //8=, id: 9007199254740993}"
	const headers = "namespace: app\nmeta: {detail: " + fields + "}\n"
	for _, tc := range []struct {
		name   string
		body   string
		single bool
	}{
		{"single explicit", "name: record\nkind: registry.entry\ndata: {detail: " + fields + "}", true},
		{"single flat", "name: record\nkind: registry.entry\ndetail: " + fields, true},
		{"batch explicit", "entries: [{name: record, kind: registry.entry, data: {detail: " + fields + "}}]", false},
		{"batch flat", "entries: [{name: record, kind: registry.entry, detail: " + fields + "}]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := fstest.MapFS{"_index.yaml": {Data: []byte(headers + tc.body)}}
			entries, err := ldr.LoadFS(ctxapi.NewRootContext(), files)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			data := entries[0].Data.Data().(map[string]any)["detail"].(map[string]any)
			meta := entries[0].Meta["detail"].(map[string]any)
			require.Equal(t, "2001-02-03T00:00:00Z", meta["stamp"])
			require.Equal(t, "\uFFFD\uFFFD", meta["binary"])
			requireYAMLInteger(t, int64(9007199254740993), meta["id"])
			require.Equal(t, meta["id"], data["id"])
			if tc.single {
				require.Equal(t, time.Date(2001, 2, 3, 0, 0, 0, 0, time.UTC), data["stamp"])
				require.Equal(t, "\xff\xff", data["binary"])
			} else {
				require.Equal(t, meta, data)
			}
		})
	}
}

func TestYAMLBatchUsesJSONKeyRules(t *testing.T) {
	suite := NewTestSuite()
	ldr := NewLoader(suite.transcoder, nil, interpolate.NewEntryInterpolator(suite.transcoder))
	for _, tc := range []struct {
		keys    any
		name    string
		mapping string
	}{
		{map[any]any{1: 1}, "integer", "{1: 9007199254740993}"},
		{map[any]any{true: 1}, "boolean", "{true: 9007199254740993}"},
		{map[any]any{"\xff": 1}, "binary", "{!!binary /w==: 9007199254740993}"},
		{map[string]any{"\xff": 1}, "merged binary", "{<<: {!!binary /w==: 9007199254740993}}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The Go JSON encoder determines which key kinds a build supports.
			encoded, codecErr := json.Marshal(tc.keys)
			doc := "namespace: app\nentries: [{name: record, kind: registry.entry, data: " + tc.mapping + "}]"
			entries, err := ldr.LoadFS(ctxapi.NewRootContext(), fstest.MapFS{"_index.yaml": {Data: []byte(doc)}})
			if codecErr != nil {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			var expected map[string]int
			require.NoError(t, json.Unmarshal(encoded, &expected))
			data := entries[0].Data.Data().(map[string]any)
			require.Len(t, data, len(expected))
			for key := range expected {
				requireYAMLInteger(t, int64(9007199254740993), data[key])
			}
		})
	}
}
