-- SPDX-License-Identifier: MPL-2.0

local http = require("http_client")
local json = require("json")

local function main()
	local echo = "http://localhost:18085/test/echo?test=method"
	local responses, errors = http.request_batch({{"", echo}, {"GET", ""}, {"POST", echo}})

	assert(responses and errors, "expected a partial batch failure")
	assert(json.decode(responses[1].body).method == "GET", "empty method should send GET")
	assert(responses[2] == nil, "empty URL should have no response")
	-- The strict manifest currently types the second result as a single error.
	local failures = errors :: any
	assert(failures[2] and not failures[1] and not failures[3], "expected only slot 2 to fail")
	assert(json.decode(responses[3].body).method == "POST", "lost the response after the failure")
	return true
end

return { main = main }
