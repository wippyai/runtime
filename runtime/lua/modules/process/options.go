// SPDX-License-Identifier: MPL-2.0

package process

import (
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/attrs"
	netapi "github.com/wippyai/runtime/api/net"
	ttyapi "github.com/wippyai/runtime/api/tty"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
	"github.com/wippyai/runtime/runtime/security"
)

func parseSpawnerOptions(l *lua.LState, idx int) attrs.Bag {
	optionsTable := l.CheckTable(idx)
	options := attrs.NewBag()

	optionsTable.ForEach(func(k, v lua.LValue) {
		key, ok := k.(lua.LString)
		if !ok {
			l.ArgError(idx, "options keys must be strings")
			return
		}
		switch string(key) {
		case netapi.OptionKeyNetwork, ttyapi.OptionTerminal:
			if v.Type() != lua.LTString {
				l.ArgError(idx, string(key)+" must be a string")
				return
			}
		}
		options.Set(string(key), value.ToGoAny(v))
	})

	if net := options.GetString(netapi.OptionKeyNetwork, ""); net != "" {
		if !security.IsAllowed(l.Context(), "network.select", net, nil) {
			l.RaiseError("not allowed: network %s", net)
			return nil
		}
	}

	return options
}
