-- SPDX-License-Identifier: MPL-2.0

-- Test: Process listens on multiple topics simultaneously
local assert = require("assert2")
local time = require("time")

local function main()
	local ready = process.listen("ready")
	local events_ch = process.events()

	-- Spawn worker that listens on multiple topics
	local worker_pid, err = process.spawn_monitored("app.test.process:multi_topic_worker", "app:processes", process.pid())
	assert.is_nil(err, "spawn worker no error")
	assert.not_nil(worker_pid, "got worker pid")

	local started = channel.select { ready:case_receive(), time.after("5s"):case_receive() }
	assert.eq(started.channel, ready, "worker subscribed")
	assert.eq(started.value, worker_pid, "ready from worker")

	-- Send to topic A
	local _, send_err = process.send(worker_pid, "topic_a", "msg_a")
	assert.is_nil(send_err, "send topic_a no error")

	-- Send to topic B
	_, send_err = process.send(worker_pid, "topic_b", "msg_b")
	assert.is_nil(send_err, "send topic_b no error")

	-- Wait for worker to exit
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
	assert.eq(received.topic_a, "msg_a", "payload from topic A")
	assert.eq(received.topic_b, "msg_b", "payload from topic B")
	return true
end

return { main = main }
