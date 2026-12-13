-- SPDX-License-Identifier: MPL-2.0

-- Test: Future methods (is_complete, result, error)
local assert = require("assert2")
local gate = require("gate")

local function main()
	local futures, release = gate.start(1)
	local future = futures[1]
	if not future then error("missing pending future") end

	-- Initially not complete
	local complete = future:is_complete()
	assert.eq(complete, false, "future not complete initially")

	-- result() returns (nil, nil) when not complete
	local val, rerr = future:result()
	assert.is_nil(val, "result() returns nil value when not complete")
	assert.is_nil(rerr, "result() returns nil error when not complete")

	-- error() returns (nil, false) when not complete
	local err, ok2 = future:error()
	assert.eq(ok2, false, "error() returns false when not complete")
	assert.is_nil(err, "error() returns nil when not complete")

	release()
	-- Wait for completion
	local payload = future:response():receive()
	assert.not_nil(payload, "receive returns payload")
	assert.eq(payload:data(), 1, "result is from the gated worker")

	-- After completion, is_complete returns true
	complete = future:is_complete()
	assert.eq(complete, true, "future complete after await")

	-- result() returns (value, nil) after successful completion
	val, rerr = future:result()
	assert.is_nil(rerr, "result() returns nil error after completion")
	assert.not_nil(val, "result() returns value after completion")

	-- error() still returns nil, false (no error)
	err, ok2 = future:error()
	assert.eq(ok2, false, "error() returns false when no error")

	return true
end

return { main = main }
