-- SPDX-License-Identifier: MPL-2.0

-- Test: process.unlisten stops receiving messages on topic
local assert = require("assert2")
local time = require("time")

local function main()
	local events_ch = process.events()
	local ready = process.listen("ready")

	-- Spawn worker that unlistens and verifies no more messages
	local worker_pid, err = process.spawn_monitored("app.test.process:unlisten_worker", "app:processes", process.pid())
	assert.is_nil(err, "spawn worker no error")
	assert.not_nil(worker_pid, "got worker pid")

	local function await_phase(expected)
		local result = channel.select { ready:case_receive(), time.after("5s"):case_receive() }
		assert.eq(result.channel, ready, "worker reached " .. expected)
		assert.eq(result.value, expected, "worker phase")
	end
	await_phase("subscribed")

	-- Send first message - should be received
	local _, send_err = process.send(worker_pid, "test_topic", "msg1")
	assert.is_nil(send_err, "send msg1 no error")

	await_phase("unsubscribed")

	-- With the listener retired, the second message goes to the inbox.
	_, send_err = process.send(worker_pid, "test_topic", "msg2")
	assert.is_nil(send_err, "send msg2 no error")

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

	assert.eq(event.result.value, "msg2", "second message reached the inbox")
	return true
end

return { main = main }
