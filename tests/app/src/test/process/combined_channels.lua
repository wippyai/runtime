-- SPDX-License-Identifier: MPL-2.0

-- Test: Combine inbox, events, and listen in single select
local assert = require("assert2")
local time = require("time")

local function main()
	local ready = process.listen("ready")
	local events_ch = process.events()

	-- Spawn worker that uses all three channel types
	local worker_pid, err = process.spawn_monitored("app.test.process:combined_channels_worker", "app:processes", process.pid())
	assert.is_nil(err, "spawn worker no error")
	assert.not_nil(worker_pid, "got worker pid")

	local started = channel.select { ready:case_receive(), time.after("5s"):case_receive() }
	assert.eq(started.channel, ready, "worker subscribed")
	assert.eq(started.value, worker_pid, "ready from worker")

	-- Send to custom topic first
	local _, send_err = process.send(worker_pid, "custom", "custom_msg")
	assert.is_nil(send_err, "send custom no error")

	-- Send to inbox
	_, send_err = process.send(worker_pid, "inbox", "inbox_msg")
	assert.is_nil(send_err, "send inbox no error")

	-- Cancellation arrives through the events channel.
	_, err = process.cancel(worker_pid)
	assert.is_nil(err, "cancel no error")

	-- Wait for EXIT
	local timeout = time.after("5s")
	local result = channel.select {
		events_ch:case_receive(),
		timeout:case_receive(),
	}

	if result.channel ~= events_ch then
		return false, "timeout waiting for worker EXIT"
	end

	local event = result.value
	assert.eq(event.kind, process.event.EXIT, "got EXIT event")

	assert.eq(event.from, worker_pid, "exit from worker")
	if event.result.error then
		return false, "worker failed: " .. tostring(event.result.error)
	end

	local received = event.result.value
	assert.eq(received.inbox, "inbox_msg", "inbox payload")
	assert.eq(received.custom, "custom_msg", "subscribed payload")
	assert.eq(received.cancel, true, "cancel event")
	return true
end

return { main = main }
