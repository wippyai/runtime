-- SPDX-License-Identifier: MPL-2.0

local time = require("time")

local function main()
	local events = process.events()
	local builder = process.with_context({}):with_message("work", "ready")
	local deadline = time.after("5s")
	for i = 1, 2 do
		local pid, err = builder:spawn_monitored("app.test.process:startup_message_worker", "app:processes")
		assert(pid and not err, tostring(err))
		local selected = channel.select {
			events:case_receive(),
			deadline:case_receive(),
		}
		if selected.channel ~= events then
			process.cancel(pid)
			error("missing startup delivery on launch " .. i)
		end
		local event = selected.value
		assert(event.kind == process.event.EXIT and event.from == pid)
		assert(not event.result.error and event.result.value == "ready")
	end
	return true
end

return { main = main }
