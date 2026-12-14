-- SPDX-License-Identifier: MPL-2.0

local function main()
	local message = process.inbox():receive()
	assert(message and message:topic() == "work")
	return message:data()
end

return { main = main }
