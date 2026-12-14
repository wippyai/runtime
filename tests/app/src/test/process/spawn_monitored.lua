-- SPDX-License-Identifier: MPL-2.0

-- Test: Spawn with monitoring and wait for exit
local assert = require("assert2")
local time = require("time")

local function main()
	local events = process.events()
	local child, err = process.spawn_monitored("app.test.process:short_worker", "app:processes")
	assert.is_nil(err, "spawn_monitored no error")
	assert.not_nil(child, "spawn_monitored returns pid")

	local selected = channel.select { events:case_receive(), time.after("3s"):case_receive() }
	assert.eq(selected.channel, events, "child exit received before timeout")
	local event = selected.value
	assert.eq(event.kind, process.event.EXIT, "child exited")
	assert.eq(event.from, child, "expected child exited")
	assert.is_nil(event.result.error, "child exited successfully")
	assert.eq(event.result.value, true, "child result")

	return true
end

return { main = main }
