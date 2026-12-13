-- SPDX-License-Identifier: MPL-2.0

local time = require("time")

local function main(parent)
	local inbox = process.inbox()
	local topic = process.listen("test_topic")
	assert(process.send(parent, "ready", "subscribed"))

	local first = channel.select { topic:case_receive(), time.after("2s"):case_receive() }
	assert(first.channel == topic and first.value == "msg1", "first message did not reach the topic")
	process.unlisten(topic)
	assert(process.send(parent, "ready", "unsubscribed"))

	local retired = channel.select { topic:case_receive(), default = true }
	assert(retired.channel == topic and retired.ok == false, "retired listener should be closed")
	local second = channel.select { inbox:case_receive(), time.after("2s"):case_receive() }
	assert(second.channel == inbox, "second message did not reach the inbox")
	assert(second.value:topic() == "test_topic", "unexpected inbox topic")
	return second.value:data()
end

return { main = main }
