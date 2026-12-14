// SPDX-License-Identifier: MPL-2.0

package registry

import (
	"errors"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	regapi "github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/internal/version"
	historymem "github.com/wippyai/runtime/system/registry/history/memory"
)

type failedVersionLookup struct{ regapi.History }

func (failedVersionLookup) GetVersion(uint) (regapi.Version, error) {
	return nil, errors.New("history unavailable")
}

func TestLuaVersionLookup(t *testing.T) {
	storage := historymem.New()
	require.NoError(t, storage.Save(version.FromParent(version.New(0), 1), nil, true))
	reg := &resolutionTestRegistry{mockRegistry: planTestMock(), hist: storage}
	runRegistryLua(setupContextWithTranscoder(), t, reg, `
		local h = assert(registry.history())
		for _, id in ipairs({-1, 0.5, 1.5, 0/0, 1/0, 9007199254740992.0, 1e30}) do
			local v, err = h:get_version(id)
			assert(v == nil and err:kind() == errors.INVALID)
			local s, snap_err = registry.snapshot_at(id)
			assert(s == nil and snap_err:kind() == errors.INVALID)
		end

		assert(h:get_version(0):id() == 0)
		local root, root_err = registry.snapshot_at(0)
		assert(root == nil and root_err:kind() == errors.INVALID)
		assert(h:get_version(1.0):id() == 1)
		assert(registry.snapshot_at(1):version():id() == 1)

		local v, err = h:get_version(2)
		assert(v == nil and err:kind() == errors.NOT_FOUND)
		local s, snap_err = registry.snapshot_at(2)
		assert(s == nil and snap_err:kind() == errors.NOT_FOUND)
	`)

	reg.hist = failedVersionLookup{storage}
	runRegistryLua(setupContextWithTranscoder(), t, reg, `
		local h = assert(registry.history())
		local v, err = h:get_version(1)
		assert(v == nil and err:kind() == errors.INTERNAL)
		local s, snap_err = registry.snapshot_at(1)
		assert(s == nil and snap_err:kind() == errors.INTERNAL)
	`)
}

func TestLuaExactVersionID(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("requires 64-bit registry IDs")
	}
	storage := historymem.New()
	id := uint64(1<<53 + 1)
	require.NoError(t, storage.Save(version.FromParent(version.New(0), uint(id)), nil, true))
	reg := &resolutionTestRegistry{mockRegistry: planTestMock(), hist: storage}
	runRegistryLua(setupContextWithTranscoder(), t, reg, `
		local h = assert(registry.history())
		local v = assert(h:get_version(9007199254740993))
		assert(v:id() == 9007199254740993)
		assert(h:get_version(v:id()):id() == 9007199254740993)
		assert(registry.snapshot_at(v:id()):version():id() == 9007199254740993)
	`)
}
