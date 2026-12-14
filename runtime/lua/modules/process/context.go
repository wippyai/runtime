// SPDX-License-Identifier: MPL-2.0

package process

import (
	"fmt"
	"strings"

	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/attrs"
	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/process"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/relay"
	"github.com/wippyai/runtime/api/runtime"
	secapi "github.com/wippyai/runtime/api/security"
	luaconv "github.com/wippyai/runtime/runtime/lua/engine/payload"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
	clock "github.com/wippyai/runtime/runtime/lua/modules/time"
	"github.com/wippyai/runtime/runtime/security"
)

const spawnerTypeName = "process.Spawner"

// Spawner represents a process spawner with context values
type Spawner struct {
	actor    secapi.Actor
	scope    secapi.Scope
	values   ctxapi.Values
	options  attrs.Bag
	messages *startupMessage
	name     string
	hasActor bool
	hasScope bool
	hasOpts  bool
	// Explicit overrides require authorization; inherited security does not.
	customActor bool
	customScope bool
}

func init() {
	value.RegisterTypeMethods(nil, spawnerTypeName, nil, map[string]lua.LGoFunc{
		"with_context":           spawnerWithContext,
		"with_options":           spawnerWithOptions,
		"with_actor":             spawnerWithActor,
		"with_scope":             spawnerWithScope,
		"with_name":              spawnerWithName,
		"with_message":           spawnerWithMessage,
		"spawn":                  spawnerSpawn,
		"spawn_monitored":        spawnerSpawnMonitored,
		"spawn_linked":           spawnerSpawnLinked,
		"spawn_linked_monitored": spawnerSpawnLinkedMonitored,
		"exec":                   spawnerExec,
	})
}

func cloneSpawner(spawner *Spawner) *Spawner {
	if spawner == nil {
		return &Spawner{}
	}

	return &Spawner{
		values:      spawner.values,
		options:     spawner.options,
		actor:       spawner.actor,
		hasActor:    spawner.hasActor,
		scope:       spawner.scope,
		hasScope:    spawner.hasScope,
		hasOpts:     spawner.hasOpts,
		customActor: spawner.customActor,
		customScope: spawner.customScope,
		name:        spawner.name,
		messages:    spawner.messages,
	}
}

// spawnerNew creates a new process spawner (process.with_context)
func spawnerNew(l *lua.LState) int {
	ctx := l.Context()

	self, ok := runtime.GetFramePID(ctx)
	if !ok {
		l.RaiseError("no PID found in frame context")
		return 0
	}

	secAttrs := map[string]any{"pid": self.String()}

	if !security.IsAllowed(ctx, "process.context", "context", secAttrs) {
		l.RaiseError("not allowed to spawn processes with custom context")
		return 0
	}

	values := ctxapi.GetValues(ctx)
	if values != nil {
		values = values.Clone().(ctxapi.Values)
	} else {
		values = ctxapi.NewValues()
	}

	ctxTable := l.CheckTable(1)
	ctxTable.ForEach(func(k, v lua.LValue) {
		key, ok := k.(lua.LString)
		if !ok {
			l.ArgError(1, "context keys must be strings")
			return
		}
		values.Set(string(key), value.ToGoAny(v))
	})

	var actor secapi.Actor
	var scope secapi.Scope
	hasActor := false
	hasScope := false

	if a, ok := secapi.GetActor(ctx); ok {
		actor = a
		hasActor = true
	}
	if s, ok := secapi.GetScope(ctx); ok {
		scope = s
		hasScope = true
	}

	spawner := &Spawner{
		values:   values,
		actor:    actor,
		hasActor: hasActor,
		scope:    scope,
		hasScope: hasScope,
	}

	value.PushTypedUserData(l, spawner, spawnerTypeName)
	return 1
}

// spawnerNewWithOptions creates a new process spawner (process.with_options)
func spawnerNewWithOptions(l *lua.LState) int {
	ctx := l.Context()

	self, ok := runtime.GetFramePID(ctx)
	if !ok {
		l.RaiseError("no PID found in frame context")
		return 0
	}

	secAttrs := map[string]any{"pid": self.String()}

	if !security.IsAllowed(ctx, "process.context", "context", secAttrs) {
		l.RaiseError("not allowed to spawn processes with custom options")
		return 0
	}

	values := ctxapi.GetValues(ctx)
	if values != nil {
		values = values.Clone().(ctxapi.Values)
	} else {
		values = ctxapi.NewValues()
	}

	var actor secapi.Actor
	var scope secapi.Scope
	hasActor := false
	hasScope := false

	if a, ok := secapi.GetActor(ctx); ok {
		actor = a
		hasActor = true
	}
	if s, ok := secapi.GetScope(ctx); ok {
		scope = s
		hasScope = true
	}

	spawner := &Spawner{
		values:   values,
		options:  parseSpawnerOptions(l, 1),
		actor:    actor,
		hasActor: hasActor,
		scope:    scope,
		hasScope: hasScope,
		hasOpts:  true,
	}

	value.PushTypedUserData(l, spawner, spawnerTypeName)
	return 1
}

// spawnerWithName sets the process name for spawn-or-signal
func spawnerWithName(l *lua.LState) int {
	ud := l.CheckUserData(1)
	spawner, ok := ud.Value.(*Spawner)
	if !ok {
		l.ArgError(1, "Spawner expected")
		return 0
	}

	name := l.CheckString(2)
	if name == "" {
		l.ArgError(2, "name cannot be empty")
		return 0
	}

	newSpawner := cloneSpawner(spawner)
	newSpawner.name = name

	value.PushTypedUserData(l, newSpawner, spawnerTypeName)
	return 1
}

// The host transfers relay messages to the scheduler, which clears them on release.
// Keep only templates on the reusable builder and export a fresh copy per launch.
type startupMessage struct {
	previous *startupMessage
	topic    string
	values   []lua.LValue
	index    int
}

func spawnerArguments(l *lua.LState) (payload.Payloads, error) {
	args := make([]lua.LValue, l.GetTop()-3)
	for i := range args {
		args[i] = l.Get(4 + i)
	}
	return luaconv.ExportPayloads(args, clock.CopyValue)
}

func (s *Spawner) launchMessages() ([]*relay.Message, error) {
	if s.messages == nil {
		return nil, nil
	}
	out := make([]*relay.Message, s.messages.index+1)
	for template := s.messages; template != nil; template = template.previous {
		i := template.index
		values, err := luaconv.ExportPayloads(template.values, clock.CopyValue)
		if err != nil {
			// Templates link newest to oldest. Only the suffix owns relay messages.
			for _, msg := range out[i+1:] {
				relay.ReleaseMessage(msg)
			}
			return nil, fmt.Errorf("startup message %d (%q): %w", i+1, template.topic, err)
		}
		msg := relay.AcquireMessage()
		msg.Topic = template.topic
		msg.Payloads = values
		out[i] = msg
	}
	return out, nil
}

// spawnerWithMessage adds a message to be sent after spawn (or to existing process if name taken)
func spawnerWithMessage(l *lua.LState) int {
	ud := l.CheckUserData(1)
	spawner, ok := ud.Value.(*Spawner)
	if !ok {
		l.ArgError(1, "Spawner expected")
		return 0
	}

	topic := l.CheckString(2)
	if strings.HasPrefix(topic, "@") {
		l.ArgError(2, "cannot send to @ topics")
		return 0
	}

	msg := &startupMessage{topic: topic, previous: spawner.messages}
	if msg.previous != nil {
		msg.index = msg.previous.index + 1
	}
	if n := l.GetTop() - 2; n > 0 {
		msg.values = make([]lua.LValue, n)
		for i := range msg.values {
			msg.values[i] = l.Get(i + 3)
		}
	}

	newSpawner := cloneSpawner(spawner)
	newSpawner.messages = msg

	value.PushTypedUserData(l, newSpawner, spawnerTypeName)
	return 1
}

// spawnerWithContext adds context values to the spawner
func spawnerWithContext(l *lua.LState) int {
	ud := l.CheckUserData(1)
	spawner, ok := ud.Value.(*Spawner)
	if !ok {
		l.ArgError(1, "Spawner expected")
		return 0
	}

	ctx := l.Context()

	self, ok := runtime.GetFramePID(ctx)
	if !ok {
		l.RaiseError("no PID found in frame context")
		return 0
	}

	secAttrs := map[string]any{"pid": self.String()}

	if !security.IsAllowed(ctx, "process.context", "context", secAttrs) {
		l.RaiseError("not allowed to spawn processes with custom context")
		return 0
	}

	ctxTable := l.CheckTable(2)

	if (spawner.customScope || spawner.customActor) && !security.IsAllowed(ctx, "process.security", "security", secAttrs) {
		l.RaiseError("not allowed to spawn processes with custom security context")
		return 0
	}

	newValues := ctxapi.NewValues()
	if spawner.values != nil {
		spawner.values.Iterate(func(key string, val any) {
			newValues.Set(key, val)
		})
	}

	ctxTable.ForEach(func(k, v lua.LValue) {
		key, ok := k.(lua.LString)
		if !ok {
			l.ArgError(2, "context keys must be strings")
			return
		}
		newValues.Set(string(key), value.ToGoAny(v))
	})

	newSpawner := cloneSpawner(spawner)
	newSpawner.values = newValues

	value.PushTypedUserData(l, newSpawner, spawnerTypeName)
	return 1
}

// spawnerWithOptions adds spawn options to the spawner
func spawnerWithOptions(l *lua.LState) int {
	ud := l.CheckUserData(1)
	spawner, ok := ud.Value.(*Spawner)
	if !ok {
		l.ArgError(1, "Spawner expected")
		return 0
	}

	ctx := l.Context()

	self, ok := runtime.GetFramePID(ctx)
	if !ok {
		l.RaiseError("no PID found in frame context")
		return 0
	}

	secAttrs := map[string]any{"pid": self.String()}

	if !security.IsAllowed(ctx, "process.context", "context", secAttrs) {
		l.RaiseError("not allowed to spawn processes with custom options")
		return 0
	}

	newOptions := parseSpawnerOptions(l, 2)

	existing := spawner.options
	if existing == nil {
		existing = attrs.NewBag()
	}

	newSpawner := cloneSpawner(spawner)
	newSpawner.options = existing.Merge(newOptions)
	newSpawner.hasOpts = true

	value.PushTypedUserData(l, newSpawner, spawnerTypeName)
	return 1
}

// spawnerWithActor sets the actor on the spawner
func spawnerWithActor(l *lua.LState) int {
	ud := l.CheckUserData(1)
	spawner, ok := ud.Value.(*Spawner)
	if !ok {
		l.ArgError(1, "Spawner expected")
		return 0
	}

	ctx := l.Context()

	self, ok := runtime.GetFramePID(ctx)
	if !ok {
		l.RaiseError("no PID found in frame context")
		return 0
	}

	secAttrs := map[string]any{"pid": self.String()}

	if !security.IsAllowed(ctx, "process.security", "security", secAttrs) {
		l.RaiseError("not allowed to spawn processes with custom security context")
		return 0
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

	newSpawner := cloneSpawner(spawner)
	newSpawner.actor = actor
	newSpawner.hasActor = true
	newSpawner.customActor = true

	value.PushTypedUserData(l, newSpawner, spawnerTypeName)
	return 1
}

// spawnerWithScope sets the scope on the spawner
func spawnerWithScope(l *lua.LState) int {
	ud := l.CheckUserData(1)
	spawner, ok := ud.Value.(*Spawner)
	if !ok {
		l.ArgError(1, "Spawner expected")
		return 0
	}

	ctx := l.Context()

	self, ok := runtime.GetFramePID(ctx)
	if !ok {
		l.RaiseError("no PID found in frame context")
		return 0
	}

	secAttrs := map[string]any{"pid": self.String()}

	if !security.IsAllowed(ctx, "process.security", "security", secAttrs) {
		l.RaiseError("not allowed to spawn processes with custom security context")
		return 0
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

	newSpawner := cloneSpawner(spawner)
	newSpawner.scope = scope
	newSpawner.hasScope = true
	newSpawner.customScope = true

	value.PushTypedUserData(l, newSpawner, spawnerTypeName)
	return 1
}

// buildSpawnerContext builds context.Pair slice from Spawner
func buildSpawnerContext(spawner *Spawner) []ctxapi.Pair {
	if spawner == nil {
		return nil
	}

	var pairs []ctxapi.Pair

	if spawner.hasActor {
		pairs = append(pairs, secapi.ActorPair(spawner.actor))
	}

	if spawner.hasScope {
		pairs = append(pairs, secapi.ScopePair(spawner.scope))
	}

	if spawner.values != nil && spawner.values.Len() > 0 {
		pairs = append(pairs, ctxapi.ValuesPair(spawner.values))
	}

	return pairs
}

// doSpawnerSpawn is the common implementation for all spawner spawn variants
func doSpawnerSpawn(l *lua.LState, monitored, linked bool) int {
	ud := l.CheckUserData(1)
	spawner, ok := ud.Value.(*Spawner)
	if !ok {
		l.ArgError(1, "Spawner expected")
		return 0
	}

	if l.GetTop() < 3 {
		l.RaiseError("spawn requires at least id and host arguments")
		return 0
	}

	id := l.CheckString(2)
	hostID := l.CheckString(3)

	ctx := l.Context()

	self, ok := runtime.GetFramePID(ctx)
	if !ok {
		l.RaiseError("no PID found in frame context")
		return 0
	}

	secAttrs := map[string]any{"pid": self.String()}

	if !security.IsAllowed(ctx, "process.spawn", id, secAttrs) {
		l.RaiseError("not allowed to spawn process: %s", id)
		return 0
	}

	if monitored && !security.IsAllowed(ctx, "process.spawn.monitored", id, secAttrs) {
		l.RaiseError("not allowed to spawn monitored process: %s", id)
		return 0
	}

	if linked && !security.IsAllowed(ctx, "process.spawn.linked", id, secAttrs) {
		l.RaiseError("not allowed to spawn linked process: %s", id)
		return 0
	}

	if !security.IsAllowed(ctx, "process.host", hostID, secAttrs) {
		l.RaiseError("not allowed to spawn on host: %s", hostID)
		return 0
	}

	payloads, err := spawnerArguments(l)
	if err != nil {
		l.RaiseError("%s", err)
		return 0
	}

	options := attrs.NewBag()
	if spawner.hasOpts && spawner.options != nil {
		options = spawner.options.Clone().(attrs.Bag)
	}
	options.Set(process.ProcessParentKey, self)
	if spawner.name != "" {
		options.Set(process.ProcessNameKey, spawner.name)
	}
	if monitored {
		options.Set(process.ProcessMonitorKey, true)
	}
	if linked {
		options.Set(process.ProcessLinkKey, true)
	}

	messages, err := spawner.launchMessages()
	if err != nil {
		l.RaiseError("%s", err)
		return 0
	}
	yield := AcquireSpawnYield()
	yield.Start = &process.Start{
		HostID:   hostID,
		Source:   registry.ParseID(id),
		Input:    payloads,
		Context:  buildSpawnerContext(spawner),
		Options:  options,
		Messages: messages,
	}

	l.Push(yield)
	return -1
}

func spawnerSpawn(l *lua.LState) int                { return doSpawnerSpawn(l, false, false) }
func spawnerSpawnMonitored(l *lua.LState) int       { return doSpawnerSpawn(l, true, false) }
func spawnerSpawnLinked(l *lua.LState) int          { return doSpawnerSpawn(l, false, true) }
func spawnerSpawnLinkedMonitored(l *lua.LState) int { return doSpawnerSpawn(l, true, true) }

// spawnerExec runs a process synchronously and returns its result, like
// process.exec, but bounded to the spawner's actor/scope/values context — so a
// deferred worker can exec under a reconstructed owner identity.
func spawnerExec(l *lua.LState) int {
	ud := l.CheckUserData(1)
	spawner, ok := ud.Value.(*Spawner)
	if !ok {
		l.ArgError(1, "Spawner expected")
		return 0
	}

	if l.GetTop() < 3 {
		l.RaiseError("exec requires at least id and host arguments")
		return 0
	}

	id := l.CheckString(2)
	hostID := l.CheckString(3)

	regID := registry.ParseID(id)
	if regID.NS == "" || regID.Name == "" {
		l.RaiseError("invalid process ID format (namespace:name required)")
		return 0
	}

	if hostID == "" {
		l.RaiseError("host ID required")
		return 0
	}
	// ExecCmd carries positional input and context only. Reject launch settings
	// that would otherwise disappear when switching from spawn to exec.
	switch {
	case spawner.name != "":
		l.RaiseError("exec does not support with_name")
		return 0
	case spawner.messages != nil:
		l.RaiseError("exec does not support with_message")
		return 0
	case len(spawner.options) > 0:
		l.RaiseError("exec does not support nonempty with_options")
		return 0
	}

	ctx := l.Context()
	self, ok := runtime.GetFramePID(ctx)
	if !ok {
		l.RaiseError("no PID found in frame context")
		return 0
	}

	secAttrs := map[string]any{"pid": self.String()}
	if !security.IsAllowed(ctx, "process.exec", id, secAttrs) {
		l.RaiseError("not allowed to exec process: %s", id)
		return 0
	}
	if !security.IsAllowed(ctx, "process.host", hostID, secAttrs) {
		l.RaiseError("not allowed to exec on host: %s", hostID)
		return 0
	}

	payloads, err := spawnerArguments(l)
	if err != nil {
		l.RaiseError("%s", err)
		return 0
	}

	yield := AcquireExecYield()
	yield.Source = regID
	yield.HostID = hostID
	yield.Input = payloads
	yield.Context = buildSpawnerContext(spawner)

	l.Push(yield)
	return -1
}
