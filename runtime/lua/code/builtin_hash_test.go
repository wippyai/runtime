// SPDX-License-Identifier: MPL-2.0

package code

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/go-lua/types/io"
	"github.com/wippyai/go-lua/types/typ"
	"github.com/wippyai/runtime/api/registry"
	api "github.com/wippyai/runtime/api/runtime/lua"
	"go.uber.org/zap"
)

func largeModuleDef(name string) *api.ModuleDef {
	manifest := io.NewManifest(name)
	record := typ.NewRecord()
	for i := range 50 {
		field := fmt.Sprintf("field%d", i)
		manifest.DefineType(fmt.Sprintf("Type%d", i), typ.NewRecord().Field(field, typ.String).Build())
		record = record.Field(field, typ.Number)
	}
	manifest.SetExport(record.Build())
	return &api.ModuleDef{Name: name, Types: func() *io.Manifest { return manifest }}
}

func addBuiltinModule(t *testing.T, cm *Manager, mod *api.ModuleDef) {
	t.Helper()
	node := Node{ID: registry.NewID("", mod.Name), Kind: api.ModuleKind, Module: mod, Manifest: mod.Types()}
	require.NoError(t, cm.AddNode(context.Background(), node, nil))
	cm.AddBuiltinType(mod)
}

func TestManager_AddBuiltinTypeEncodesOnlyNewManifests(t *testing.T) {
	cm, err := NewCodeManager(zap.NewNop(), &testEventBus{}, Config{})
	require.NoError(t, err)
	for i := range 40 {
		addBuiltinModule(t, cm, largeModuleDef(fmt.Sprintf("mod%d", i)))
	}
	last := largeModuleDef("last")
	addBuiltinModule(t, cm, last)

	encodeOne := testing.AllocsPerRun(5, func() { ManifestHash(last.Types()) })
	refresh := testing.AllocsPerRun(5, cm.refreshBuiltinHash)
	require.Less(t, refresh, 2*encodeOne,
		"a refresh with no new module must not encode the %d known manifests again", 41)

	manifests := make(map[string]*io.Manifest)
	for id, manifest := range cm.GetModuleManifests() {
		manifests[id.Name] = manifest
	}
	require.Equal(t, BuiltinManifestHash(manifests), cm.BuiltinManifestHash(),
		"the builtin hash must equal a hash of the current manifests")
}
