// SPDX-License-Identifier: MPL-2.0

package contract

import (
	"context"
	"encoding/json"
	"mime"
	"net/url"
	"reflect"
	"strconv"
	"strings"

	"github.com/google/uuid"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/attrs"
	contextapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/contract"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	secapi "github.com/wippyai/runtime/api/security"
	"github.com/wippyai/runtime/runtime/lua/engine"
	luaconv "github.com/wippyai/runtime/runtime/lua/engine/payload"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
	"github.com/wippyai/runtime/runtime/lua/internal/jsondecode"
	"github.com/wippyai/runtime/runtime/lua/modules/future"
	"github.com/wippyai/runtime/runtime/security"
)

const (
	contractTypeName = "contract.Contract"
	instanceTypeName = "contract.Instance"
)

var (
	moduleTable *lua.LTable
	yieldTypes  []luaapi.YieldType
)

func init() {
	// Register contract type methods
	value.RegisterTypeMethods(nil, contractTypeName, nil, map[string]lua.LGoFunc{
		"id":              contractID,
		"methods":         contractMethods,
		"method":          contractMethod,
		"implementations": contractImplementations,
		"open":            contractOpen,
		"with_context":    contractWithContext,
		"with_actor":      contractWithActor,
		"with_scope":      contractWithScope,
		"with_options":    contractWithOptions,
	})

	// Register instance type with dynamic method access via __index
	value.RegisterTypeMethods(nil, instanceTypeName,
		map[string]lua.LGoFunc{
			"__index": instanceIndex,
		},
		nil,
	)

	// Keep cancellation available to Go callers using future.New.
	// Futures created by this module bind their own handler in newFuture.
	future.CancelFunc = futureCancelImpl

	moduleTable = lua.CreateTable(0, 4)
	moduleTable.RawSetString("get", lua.LGoFunc(getContract))
	moduleTable.RawSetString("open", lua.LGoFunc(openBinding))
	moduleTable.RawSetString("find_implementations", lua.LGoFunc(findImplementations))
	moduleTable.RawSetString("is", lua.LGoFunc(isContract))
	moduleTable.Immutable = true

	yieldTypes = []luaapi.YieldType{
		{Sample: &OpenYield{}, CmdID: contract.Open},
		{Sample: &CallYield{}, CmdID: contract.Call},
		{Sample: &AsyncCallYield{}, CmdID: contract.AsyncCall},
		{Sample: &AsyncCancelYield{}, CmdID: contract.AsyncCancel},
	}
}

// Module is the contract module definition.
var Module = &luaapi.ModuleDef{
	Name:        "contract",
	Description: "Contract-based interface invocation",
	Class:       []string{luaapi.ClassWorkflow, luaapi.ClassNondeterministic},
	Build: func() (*lua.LTable, []luaapi.YieldType) {
		return moduleTable, yieldTypes
	},
	Types: ModuleTypes,
}

// Wrapper holds a contract definition with optional context for introspection.
type Wrapper struct {
	definition contract.Contract
	registry   contract.Registry
	scope      secapi.Scope
	values     contextapi.Values
	options    attrs.Bag
	actor      secapi.Actor
	hasActor   bool
	hasScope   bool
	hasOptions bool
}

// InstanceWrapper holds an opened contract instance with optional call options.
type InstanceWrapper struct {
	instance   contract.Instance
	options    attrs.Bag
	hasOptions bool
}

// isNilInstance handles both a nil contract.Instance interface and an interface
// containing a typed nil pointer. The latter can cross a Go interface boundary
// without comparing equal to nil and would otherwise panic on Implements/Call.
func isNilInstance(instance contract.Instance) bool {
	if instance == nil {
		return true
	}

	value := reflect.ValueOf(instance)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func applyOpenSecurityContext(ctx context.Context, yield *OpenYield, actor secapi.Actor, hasActor bool, scope secapi.Scope, hasScope bool) {
	if hasActor {
		yield.Actor = actor
		yield.HasActor = true
	} else if ambientActor, ok := secapi.GetActor(ctx); ok {
		yield.Actor = ambientActor
		yield.HasActor = true
	}

	if hasScope {
		yield.SecurityScope = scope
		yield.HasScope = true
	} else if ambientScope, ok := secapi.GetScope(ctx); ok {
		yield.SecurityScope = ambientScope
		yield.HasScope = true
	}
}

// parseBindingID parses a binding ID with optional query parameters.
// Format: "service:impl?key1=value1&key2=value2" or just "service:impl"
func parseBindingID(bindingID string) (string, map[string]any, error) {
	parts := strings.SplitN(bindingID, "?", 2)
	baseID := parts[0]

	if len(parts) == 1 {
		return baseID, nil, nil
	}

	values, err := url.ParseQuery(parts[1])
	if err != nil {
		return "", nil, err
	}

	args := make(map[string]any)
	for k, v := range values {
		if len(v) == 0 {
			args[k] = ""
			continue
		}
		val := v[0]
		if val == "true" {
			args[k] = true
		} else if val == "false" {
			args[k] = false
		} else if intVal, err := strconv.Atoi(val); err == nil {
			args[k] = intVal
		} else if floatVal, err := strconv.ParseFloat(val, 64); err == nil {
			args[k] = floatVal
		} else {
			args[k] = val
		}
	}

	return baseID, args, nil
}

// getContract retrieves a contract definition by ID.
func getContract(l *lua.LState) int {
	contractID := l.CheckString(1)

	if !security.IsAllowed(l.Context(), "contract.get", contractID, nil) {
		luaErr := lua.NewLuaError(l, "not allowed to access contract: "+contractID).
			WithKind(lua.PermissionDenied).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	reg := contract.GetRegistry(l.Context())
	if reg == nil {
		luaErr := lua.NewLuaError(l, "contract registry not found").
			WithKind(lua.Internal).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	regID := registry.ParseID(contractID)
	def, err := reg.GetContract(l.Context(), regID)
	if err != nil {
		luaErr := lua.WrapErrorWithLua(l, err, "get contract failed")
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	wrapper := &Wrapper{
		definition: def,
		registry:   reg,
	}

	l.Push(value.NewTypedUserData(l, wrapper, contractTypeName))
	l.Push(lua.LNil)
	return 2
}

// openBinding opens a binding directly by ID.
// Supports query parameters: "service:impl?key=value"
func openBinding(l *lua.LState) int {
	bindingIDArg := l.CheckString(1)

	baseID, queryArgs, err := parseBindingID(bindingIDArg)
	if err != nil {
		luaErr := lua.WrapErrorWithLua(l, err, "parse binding ID failed").
			WithKind(lua.Invalid).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	if !security.IsAllowed(l.Context(), "contract.open", baseID, nil) {
		luaErr := lua.NewLuaError(l, "not allowed to open binding: "+baseID).
			WithKind(lua.PermissionDenied).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	// Build scope from query parameters and optional table
	var scope attrs.Bag
	if queryArgs != nil || (l.GetTop() >= 2 && l.Get(2).Type() == lua.LTTable) {
		scope = attrs.NewBag()
		for k, v := range queryArgs {
			scope.Set(k, v)
		}
		if l.GetTop() >= 2 && l.Get(2).Type() == lua.LTTable {
			l.CheckTable(2).ForEach(func(k, v lua.LValue) {
				if key, ok := k.(lua.LString); ok {
					scope.Set(string(key), value.ToGoAny(v))
				}
			})
		}
	}

	// Parse optional options table (third argument)
	var options attrs.Bag
	var hasOptions bool
	if l.GetTop() >= 3 && l.Get(3).Type() == lua.LTTable {
		options = attrs.NewBag()
		l.CheckTable(3).ForEach(func(k, v lua.LValue) {
			if key, ok := k.(lua.LString); ok {
				options.Set(string(key), value.ToGoAny(v))
			}
		})
		hasOptions = true
	}

	yield := AcquireOpenYield()
	yield.BindingID = registry.ParseID(baseID)
	yield.Scope = scope
	yield.options = options
	yield.hasOptions = hasOptions
	applyOpenSecurityContext(l.Context(), yield, secapi.Actor{}, false, nil, false)

	l.Push(yield)
	return -1
}

// isContract checks if an instance implements a specific contract.
func isContract(l *lua.LState) int {
	ud := l.CheckUserData(1)
	contractID := l.CheckString(2)

	wrapper, ok := ud.Value.(*InstanceWrapper)
	if !ok || wrapper == nil || isNilInstance(wrapper.instance) {
		l.Push(lua.LBool(false))
		return 1
	}

	regID := registry.ParseID(contractID)
	for _, c := range wrapper.instance.Implements() {
		cID := c.ID()
		if cID.String() == regID.String() {
			l.Push(lua.LBool(true))
			return 1
		}
	}

	l.Push(lua.LBool(false))
	return 1
}

// findImplementations lists all binding IDs that implement a contract.
func findImplementations(l *lua.LState) int {
	contractID := l.CheckString(1)

	if !security.IsAllowed(l.Context(), "contract.implementations", contractID, nil) {
		luaErr := lua.NewLuaError(l, "not allowed to list implementations: "+contractID).
			WithKind(lua.PermissionDenied).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	reg := contract.GetRegistry(l.Context())
	if reg == nil {
		luaErr := lua.NewLuaError(l, "contract registry not found").
			WithKind(lua.Internal).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	regID := registry.ParseID(contractID)
	bindings, err := reg.GetBindingsForContract(l.Context(), regID)
	if err != nil {
		l.Push(lua.LNil)
		l.Push(lua.WrapErrorWithLua(l, err, "get implementations failed"))
		return 2
	}

	result := l.CreateTable(len(bindings), 0)
	for i, bindingID := range bindings {
		result.RawSetInt(i+1, lua.LString(bindingID.String()))
	}

	l.Push(result)
	l.Push(lua.LNil)
	return 2
}

// Contract wrapper methods

func contractID(l *lua.LState) int {
	wrapper := l.CheckUserData(1).Value.(*Wrapper)
	id := wrapper.definition.ID()
	l.Push(lua.LString(id.String()))
	return 1
}

func contractMethods(l *lua.LState) int {
	wrapper := l.CheckUserData(1).Value.(*Wrapper)
	decodeSchemas := wantsDecodedSchemas(l.Get(2))
	methods := wrapper.definition.Methods()
	result := l.CreateTable(len(methods), 0)

	for i, method := range methods {
		methodTable := l.CreateTable(0, 4)
		methodTable.RawSetString("name", lua.LString(method.Name))
		methodTable.RawSetString("description", lua.LString(method.Description))
		if len(method.InputSchemas) > 0 {
			methodTable.RawSetString("input_schemas", createSchemasTable(l, method.InputSchemas, decodeSchemas))
		}
		if len(method.OutputSchemas) > 0 {
			methodTable.RawSetString("output_schemas", createSchemasTable(l, method.OutputSchemas, decodeSchemas))
		}
		result.RawSetInt(i+1, methodTable)
	}

	l.Push(result)
	return 1
}

func contractMethod(l *lua.LState) int {
	wrapper := l.CheckUserData(1).Value.(*Wrapper)
	methodName := l.CheckString(2)
	decodeSchemas := wantsDecodedSchemas(l.Get(3))

	method, err := wrapper.definition.Method(methodName)
	if err != nil {
		l.Push(lua.LNil)
		l.Push(lua.WrapErrorWithLua(l, err, "get method failed"))
		return 2
	}

	methodTable := l.CreateTable(0, 4)
	methodTable.RawSetString("name", lua.LString(method.Name))
	methodTable.RawSetString("description", lua.LString(method.Description))
	if len(method.InputSchemas) > 0 {
		methodTable.RawSetString("input_schemas", createSchemasTable(l, method.InputSchemas, decodeSchemas))
	}
	if len(method.OutputSchemas) > 0 {
		methodTable.RawSetString("output_schemas", createSchemasTable(l, method.OutputSchemas, decodeSchemas))
	}

	l.Push(methodTable)
	l.Push(lua.LNil)
	return 2
}

func contractImplementations(l *lua.LState) int {
	wrapper := l.CheckUserData(1).Value.(*Wrapper)

	bindings, err := wrapper.registry.GetBindingsForContract(l.Context(), wrapper.definition.ID())
	if err != nil {
		l.Push(lua.LNil)
		l.Push(lua.WrapErrorWithLua(l, err, "get implementations failed"))
		return 2
	}

	result := l.CreateTable(len(bindings), 0)
	for i, bindingID := range bindings {
		result.RawSetInt(i+1, lua.LString(bindingID.String()))
	}

	l.Push(result)
	l.Push(lua.LNil)
	return 2
}

func contractOpen(l *lua.LState) int {
	wrapper := l.CheckUserData(1).Value.(*Wrapper)

	var bindingID string
	var queryArgs map[string]any

	// Check if binding ID is provided
	if l.GetTop() >= 2 && l.Get(2).Type() != lua.LTNil {
		bindingIDArg := l.CheckString(2)
		baseID, args, err := parseBindingID(bindingIDArg)
		if err != nil {
			l.Push(lua.LNil)
			l.Push(lua.WrapErrorWithLua(l, err, "parse binding ID failed"))
			return 2
		}
		bindingID = baseID
		queryArgs = args
	} else {
		// Use default binding
		defaultID, err := wrapper.registry.GetDefaultBinding(l.Context(), wrapper.definition.ID())
		if err != nil {
			l.Push(lua.LNil)
			l.Push(lua.WrapErrorWithLua(l, err, "no default binding"))
			return 2
		}
		bindingID = defaultID.String()
	}

	if !security.IsAllowed(l.Context(), "contract.open", bindingID, nil) {
		luaErr := lua.NewLuaError(l, "not allowed to open binding: "+bindingID).
			WithKind(lua.PermissionDenied).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	// Build scope: query args -> wrapper context -> explicit table (highest priority)
	var scope attrs.Bag
	hasScope := queryArgs != nil || wrapper.values != nil

	// The receiver occupies slot 1 even when slot 2 is a nil binding ID.
	const scopeIndex = 3
	if l.GetTop() >= scopeIndex && l.Get(scopeIndex).Type() == lua.LTTable {
		hasScope = true
	}

	if hasScope {
		scope = attrs.NewBag()
		// Query args first (lowest priority)
		for k, v := range queryArgs {
			scope.Set(k, v)
		}
		// Wrapper context values
		if wrapper.values != nil {
			wrapper.values.Iterate(func(key string, val any) {
				scope.Set(key, val)
			})
		}
		// Explicit table (highest priority)
		if l.GetTop() >= scopeIndex && l.Get(scopeIndex).Type() == lua.LTTable {
			l.CheckTable(scopeIndex).ForEach(func(k, v lua.LValue) {
				if key, ok := k.(lua.LString); ok {
					scope.Set(string(key), value.ToGoAny(v))
				}
			})
		}
	}

	yield := AcquireOpenYield()
	yield.BindingID = registry.ParseID(bindingID)
	yield.Scope = scope
	yield.Values = wrapper.values
	yield.options = wrapper.options
	yield.hasOptions = wrapper.hasOptions
	applyOpenSecurityContext(l.Context(), yield, wrapper.actor, wrapper.hasActor, wrapper.scope, wrapper.hasScope)

	l.Push(yield)
	return -1
}

func contractWithContext(l *lua.LState) int {
	ud := l.CheckUserData(1)
	wrapper, ok := ud.Value.(*Wrapper)
	if !ok {
		l.ArgError(1, "Contract expected")
		return 0
	}

	if !security.IsAllowed(l.Context(), "contract.context", "context", nil) {
		luaErr := lua.NewLuaError(l, "not allowed to use contracts with custom context").
			WithKind(lua.PermissionDenied).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	ctxTable := l.CheckTable(2)

	newValues := contextapi.NewValues()
	if wrapper.values != nil {
		wrapper.values.Iterate(func(key string, val any) {
			newValues.Set(key, val)
		})
	}

	ctxTable.ForEach(func(k, v lua.LValue) {
		if key, ok := k.(lua.LString); ok {
			newValues.Set(string(key), value.ToGoAny(v))
		}
	})

	newWrapper := &Wrapper{
		definition: wrapper.definition,
		registry:   wrapper.registry,
		values:     newValues,
		options:    wrapper.options,
		actor:      wrapper.actor,
		hasActor:   wrapper.hasActor,
		hasScope:   wrapper.hasScope,
		hasOptions: wrapper.hasOptions,
		scope:      wrapper.scope,
	}

	value.PushTypedUserData(l, newWrapper, contractTypeName)
	return 1
}

func contractWithActor(l *lua.LState) int {
	ud := l.CheckUserData(1)
	wrapper, ok := ud.Value.(*Wrapper)
	if !ok {
		l.ArgError(1, "Contract expected")
		return 0
	}

	if !security.IsAllowed(l.Context(), "contract.security", "security", nil) {
		luaErr := lua.NewLuaError(l, "not allowed to use contracts with custom security context").
			WithKind(lua.PermissionDenied).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	if l.Get(2).Type() == lua.LTNil {
		l.ArgError(2, "actor cannot be nil")
		return 0
	}

	actorUD := l.CheckUserData(2)
	actor, ok := actorUD.Value.(secapi.Actor)
	if !ok {
		l.ArgError(2, "Actor expected")
		return 0
	}

	newWrapper := &Wrapper{
		definition: wrapper.definition,
		registry:   wrapper.registry,
		values:     wrapper.values,
		options:    wrapper.options,
		actor:      actor,
		hasActor:   true,
		hasScope:   wrapper.hasScope,
		hasOptions: wrapper.hasOptions,
		scope:      wrapper.scope,
	}

	value.PushTypedUserData(l, newWrapper, contractTypeName)
	return 1
}

func contractWithScope(l *lua.LState) int {
	ud := l.CheckUserData(1)
	wrapper, ok := ud.Value.(*Wrapper)
	if !ok {
		l.ArgError(1, "Contract expected")
		return 0
	}

	if !security.IsAllowed(l.Context(), "contract.security", "security", nil) {
		luaErr := lua.NewLuaError(l, "not allowed to use contracts with custom security context").
			WithKind(lua.PermissionDenied).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	if l.Get(2).Type() == lua.LTNil {
		l.ArgError(2, "scope cannot be nil")
		return 0
	}

	scopeUD := l.CheckUserData(2)
	scope, ok := scopeUD.Value.(secapi.Scope)
	if !ok {
		l.ArgError(2, "Scope expected")
		return 0
	}

	newWrapper := &Wrapper{
		definition: wrapper.definition,
		registry:   wrapper.registry,
		values:     wrapper.values,
		options:    wrapper.options,
		actor:      wrapper.actor,
		hasActor:   wrapper.hasActor,
		hasScope:   true,
		hasOptions: wrapper.hasOptions,
		scope:      scope,
	}

	value.PushTypedUserData(l, newWrapper, contractTypeName)
	return 1
}

func contractWithOptions(l *lua.LState) int {
	ud := l.CheckUserData(1)
	wrapper, ok := ud.Value.(*Wrapper)
	if !ok {
		l.ArgError(1, "Contract expected")
		return 0
	}

	optionsTable := l.CheckTable(2)
	options := attrs.NewBag()
	optionsTable.ForEach(func(k, v lua.LValue) {
		if key, ok := k.(lua.LString); ok {
			options.Set(string(key), value.ToGoAny(v))
		}
	})

	newWrapper := &Wrapper{
		definition: wrapper.definition,
		registry:   wrapper.registry,
		values:     wrapper.values,
		options:    options,
		actor:      wrapper.actor,
		hasActor:   wrapper.hasActor,
		hasScope:   wrapper.hasScope,
		hasOptions: true,
		scope:      wrapper.scope,
	}

	value.PushTypedUserData(l, newWrapper, contractTypeName)
	return 1
}

// instanceIndex provides dynamic method access via __index metamethod.
// Enables syntax: instance:method_name() and instance:method_name_async()
func instanceIndex(l *lua.LState) int {
	wrapper := l.CheckUserData(1).Value.(*InstanceWrapper)
	key := l.CheckString(2)

	// Check for _async suffix
	isAsync := false
	methodName := key
	if len(key) > 6 && key[len(key)-6:] == "_async" {
		isAsync = true
		methodName = key[:len(key)-6]
	}

	// Verify method exists in implemented contracts
	found := false
	for _, c := range wrapper.instance.Implements() {
		if _, err := c.Method(methodName); err == nil {
			found = true
			break
		}
	}

	if !found {
		l.Push(lua.LNil)
		return 1
	}

	// Return closure that calls the method
	l.Push(l.NewClosure(func(l *lua.LState) int {
		return callMethod(l, wrapper, methodName, isAsync)
	}))
	return 1
}

func callMethod(l *lua.LState, wrapper *InstanceWrapper, method string, isAsync bool) int {
	if !security.IsAllowed(l.Context(), "contract.call", method, nil) {
		luaErr := lua.NewLuaError(l, "not allowed to call method: "+method).
			WithKind(lua.PermissionDenied).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	// Collect arguments (skip self at position 1)
	var args payload.Payloads
	for i := 2; i <= l.GetTop(); i++ {
		args = append(args, luaconv.ExportPayload(l.Get(i)))
	}

	if isAsync {
		return callMethodAsync(l, wrapper, method, args)
	}
	return callMethodSync(l, wrapper, method, args)
}

func callMethodSync(l *lua.LState, wrapper *InstanceWrapper, method string, args payload.Payloads) int {
	yield := AcquireCallYield()
	yield.Instance = wrapper.instance
	yield.Method = method
	yield.Args = args
	if wrapper.hasOptions {
		yield.Options = wrapper.options
	}

	l.Push(yield)
	return -1
}

func callMethodAsync(l *lua.LState, wrapper *InstanceWrapper, method string, args payload.Payloads) int {
	proc := engine.GetProcess(l)
	if proc == nil {
		luaErr := lua.NewLuaError(l, "no process context").
			WithKind(lua.Internal).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	topic := "@future:" + uuid.New().String()
	ch, subErr := proc.Subscribe(topic, 1)
	if subErr != nil {
		luaErr := lua.WrapErrorWithLua(l, subErr, "subscribe failed").
			WithKind(lua.Internal).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(luaErr)
		return 2
	}

	f := newFuture(topic, ch)
	proc.SetTopicHandler(topic, f.CreateHandler())

	yield := AcquireAsyncCallYield()
	yield.Instance = wrapper.instance
	yield.Method = method
	yield.Args = args
	yield.Topic = topic
	yield.Future = f
	if wrapper.hasOptions {
		yield.Options = wrapper.options
	}

	l.Push(yield)
	return -1
}

func newFuture(topic string, ch *engine.Channel) *future.Future {
	return future.NewWithCancel(topic, ch, futureCancelImpl)
}

func futureCancelImpl(l *lua.LState) int {
	ud := l.CheckUserData(1)
	f, ok := ud.Value.(*future.Future)
	if !ok {
		l.ArgError(1, "Future expected")
		return 0
	}

	f.MarkCanceled()
	yield := AcquireAsyncCancelYield()
	yield.Topic = f.Topic
	l.Push(yield)
	return -1
}

// Schema helpers

func wantsDecodedSchemas(options lua.LValue) bool {
	table, ok := options.(*lua.LTable)
	return ok && table.RawGetString("decode_schemas") == lua.LTrue
}

func createSchemasTable(l *lua.LState, schemas []contract.SchemaDefinition, decodeSchemas bool) *lua.LTable {
	result := l.CreateTable(len(schemas), 0)
	for i, schema := range schemas {
		schemaTable := l.CreateTable(0, 2)
		schemaTable.RawSetString("format", lua.LString(schema.Format))
		var definition lua.LValue
		var err error
		if decodeSchemas {
			definition, err = schemaDefinitionValue(l, schema)
		} else {
			definition, err = luaconv.GoToLua(schema.Definition)
		}
		if err == nil && definition != lua.LNil {
			schemaTable.RawSetString("definition", definition)
		}
		result.RawSetInt(i+1, schemaTable)
	}
	return result
}

func schemaDefinitionValue(l *lua.LState, schema contract.SchemaDefinition) (lua.LValue, error) {
	mediaType, _, err := mime.ParseMediaType(schema.Format)
	isJSON := err == nil && (mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"))
	switch d := schema.Definition.(type) {
	case json.RawMessage:
		if !isJSON {
			return jsondecode.Decode(l, d, lua.LNil)
		}
		v, err := jsondecode.Decode(l, d, value.JSONNull)
		if err != nil || v == value.JSONNull {
			return lua.LNil, err
		}
		// Registry file references store the document text as a JSON string.
		if text, ok := v.(lua.LString); ok {
			return jsondecode.Decode(l, []byte(text), value.JSONNull)
		}
		return v, nil
	case string:
		if isJSON {
			return jsondecode.Decode(l, []byte(d), value.JSONNull)
		}
	case map[string]any, []any:
		if isJSON {
			data, err := json.Marshal(d)
			if err != nil {
				return lua.LNil, err
			}
			return jsondecode.Decode(l, data, value.JSONNull)
		}
	}
	return luaconv.GoToLua(schema.Definition)
}
