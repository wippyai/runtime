-- SPDX-License-Identifier: MPL-2.0

-- All five workers must reach the gate before any of them can return.
local assert = require("assert2")
local gate = require("gate")

local function main()
	local futures, release = gate.start(5)
	release()
	for index = 1, 5 do
		local future = futures[index]
		if not future then error("missing future " .. index) end
		local payload = future:response():receive()
		assert.not_nil(payload, "worker returned a result")
		assert.eq(payload:data(), index, "result belongs to this future")
	end
	return true
end

return { main = main }
