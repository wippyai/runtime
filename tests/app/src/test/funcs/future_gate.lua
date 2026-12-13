-- SPDX-License-Identifier: MPL-2.0

local events = require("events")
local funcs = require("funcs")
local time = require("time")
local uuid = require("uuid")

local function receive(ch, deadline)
	local selected = channel.select{ch:case_receive(), deadline:case_receive()}
	assert(selected.channel == ch and selected.ok, "timed out waiting for a future test event")
end

local function worker(topic, index)
	local release = assert(events.subscribe(topic, "release"))
	local ch = release:channel()
	assert(events.send(topic, "ready", "/"))
	receive(ch, time.after("10s"))
	release:close()
	return index
end

-- Every returned future has entered its worker and is waiting for release.
local function start(count)
	local topic = "test.funcs." .. assert(uuid.v4())
	local ready = assert(events.subscribe(topic, "ready"))
	local ch = ready:channel()
	local futures = {}
	for index = 1, count do
		futures[index] = assert(funcs.async("app.test.funcs:gated_worker", topic, index))
	end
	local deadline = time.after("10s")
	for _ = 1, count do receive(ch, deadline) end
	ready:close()
	return futures, function() assert(events.send(topic, "release", "/")) end
end

return {start = start, worker = worker}
