// SPDX-License-Identifier: MPL-2.0

package env

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"

	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/runtime"
	"github.com/wippyai/runtime/system/eventbus"
	"go.uber.org/zap"
)

type Registry struct {
	ctx             context.Context
	bus             event.Bus
	settler         registry.EntrySettler
	log             *zap.Logger
	subscriber      *eventbus.Subscriber
	records         map[env.Consumer]consumerRecord
	definitionDirty map[registry.ID]dirtyVar
	valueDirty      map[registry.ID]dirtyVar
	storages        sync.Map
	variablesByID   sync.Map
	variablesByName sync.Map
	variablesMu     sync.RWMutex // Keeps variable definitions and shortcuts consistent during lookups and mutations.
	dirtyAllSeq     uint64
	mutationSeq     uint64
	subMu           sync.Mutex
	consumersMu     sync.Mutex
}

const envEventPattern = "(storage|variable).*"

// Option configures Registry behavior at construction time.
type Option func(*Registry)

// WithEntrySettler sets the registry settler used by standalone Set calls to
// re-apply stale entries synchronously when no transition is running.
func WithEntrySettler(settler registry.EntrySettler) Option {
	return func(r *Registry) {
		r.settler = settler
	}
}

func NewRegistry(bus event.Bus, log *zap.Logger, opts ...Option) *Registry {
	if log == nil {
		log = zap.NewNop()
	}
	r := &Registry{
		log:             log,
		bus:             bus,
		records:         make(map[env.Consumer]consumerRecord),
		definitionDirty: make(map[registry.ID]dirtyVar),
		valueDirty:      make(map[registry.ID]dirtyVar),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

func (r *Registry) Start(ctx context.Context) error {
	r.subMu.Lock()
	r.ctx = ctx
	r.subMu.Unlock()

	subscriber, err := eventbus.NewSubscriber(ctx, r.bus, env.System, envEventPattern, r.handleEvent)
	if err != nil {
		return NewSubscriberError(err)
	}

	r.subMu.Lock()
	r.subscriber = subscriber
	r.subMu.Unlock()
	return nil
}

func (r *Registry) Stop() error {
	r.subMu.Lock()
	sub := r.subscriber
	r.subscriber = nil
	r.subMu.Unlock()

	if sub != nil {
		sub.Close()
	}
	return nil
}

func (r *Registry) getEnvName(variable *env.Variable) string {
	if variable.Name != "" {
		return variable.Name
	}
	return variable.ID.String()
}

func (r *Registry) storeNameShortcut(envName string, id registry.ID, path event.Path, newClaim bool) {
	if existing, ok := r.loadNameShortcut(envName); ok && !existing.Equal(id) {
		if newClaim {
			r.log.Error("duplicate env variable names are invalid. "+
				"Removing the owner will break plain-name lookups for the other declaration. "+
				"This duplicate will be rejected once strict registration exists.",
				zap.String("path", path), zap.String("base_name", envName),
				zap.String("owner_id", existing.String()), zap.String("offending_id", id.String()))
		}
		return
	}

	r.variablesByName.Store(envName, id)
}

func (r *Registry) deleteNameShortcut(envName string, id registry.ID) {
	if existing, ok := r.loadNameShortcut(envName); ok && existing.Equal(id) {
		r.variablesByName.Delete(envName)
	}
}

func (r *Registry) loadNameShortcut(envName string) (registry.ID, bool) {
	if storedID, exists := r.variablesByName.Load(envName); exists {
		if id, ok := storedID.(registry.ID); ok {
			return id, true
		}
	}
	return registry.ID{}, false
}

func (r *Registry) nsFromCtx(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	fc := ctxapi.FrameFromContext(ctx)
	if fc == nil {
		return ""
	}
	idValue, ok := fc.Get(runtime.FrameIDKey)
	if !ok {
		return ""
	}
	if id, ok := idValue.(registry.ID); ok {
		return id.NS
	}
	return ""
}

func (r *Registry) handleEvent(e event.Event) {
	switch e.Kind {
	case env.StorageRegister:
		r.registerStorage(e)
	case env.StorageDelete:
		r.deleteStorage(e)
	case env.VariableRegister, env.VariableUpdate:
		r.applyVariableEvent(e)
	case env.VariableDelete:
		r.deleteVariable(e)
	default:
		r.log.Warn("unknown event kind", zap.String("kind", e.Kind), zap.String("path", e.Path))
	}
}

func (r *Registry) storeStorage(id registry.ID, storage env.Storage) {
	prev, existed := r.storages.Swap(id, storage)
	if existed {
		if prevStorage, ok := prev.(env.Storage); ok && sameStorageInstance(prevStorage, storage) {
			return
		}
	}
	r.markAllDirty()
}

func sameStorageInstance(a, b env.Storage) bool {
	if a == nil || b == nil {
		return a == b
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

func (r *Registry) registerStorage(e event.Event) {
	storage, ok := e.Data.(env.Storage)
	if !ok || storage == nil {
		r.log.Error("invalid storage payload", zap.String("path", e.Path))
		r.sendReject(e.Path, "invalid storage data type")
		return
	}

	storageID := registry.ParseID(e.Path)
	r.storeStorage(storageID, storage)
	r.sendAccept(e.Path)

	r.log.Debug("storage registered", zap.String("id", storageID.String()))
}

// RegisterStorage registers a storage backend directly (synchronous).
func (r *Registry) RegisterStorage(id registry.ID, storage env.Storage) {
	r.storeStorage(id, storage)
	r.log.Debug("storage registered directly", zap.String("id", id.String()))
}

func (r *Registry) deleteStorage(e event.Event) {
	storageID := registry.ParseID(e.Path)
	if _, existed := r.storages.LoadAndDelete(storageID); existed {
		r.markAllDirty()
	}
	r.sendAccept(e.Path)
	r.log.Debug("storage deleted", zap.String("id", storageID.String()))
}

func sameVariableEffect(a, b env.Variable) bool {
	return a.ID.Equal(b.ID) &&
		a.StorageID.Equal(b.StorageID) &&
		a.Name == b.Name &&
		a.DefaultValue == b.DefaultValue &&
		a.ReadOnly == b.ReadOnly
}

// storeVariable validates the variable and stores it by ID, maintaining the
// name shortcut index. On a rename the old name shortcut owned by the same ID
// is released. The name shortcut is only claimed when the name is free or already
// owned by this ID; a name already owned by a different ID keeps its owner and
// the variable is reachable by ID only. Shared by the bus-driven and synchronous
// registration paths.
func (r *Registry) storeVariable(variable env.Variable, path event.Path) error {
	if err := variable.Validate(); err != nil {
		return NewInvalidVariableError(err)
	}

	if _, exists := r.storages.Load(variable.StorageID); !exists {
		return NewReferencedStorageNotFoundError(variable.StorageID.String())
	}

	envName := r.getEnvName(&variable)

	r.variablesMu.Lock()

	// A bus replay or an update with the same name repeats the existing claim.
	newClaim := true
	sameDefinition := false
	oldBaseName := ""
	if oldVariable, ok := r.loadVariable(variable.ID); ok {
		sameDefinition = sameVariableEffect(*oldVariable, variable)
		oldBaseName = r.getEnvName(oldVariable)
		newClaim = oldBaseName != envName
		if newClaim {
			r.deleteNameShortcut(oldBaseName, variable.ID)
		}
	}
	ownerBefore, ownedBefore := r.loadNameShortcut(envName)

	r.variablesByID.Store(variable.ID, variable)
	r.storeNameShortcut(envName, variable.ID, path, newClaim)
	ownerAfter, ownedAfter := r.loadNameShortcut(envName)
	r.variablesMu.Unlock()

	// A repeated registration changes what a name resolves to only when it
	// takes a name shortcut that was free.
	sameShortcut := ownedBefore == ownedAfter && ownerBefore.Equal(ownerAfter)
	if sameDefinition && sameShortcut {
		return nil
	}
	r.markDefinitionDirty(variable.ID, envName, oldBaseName)
	return nil
}

// unregisterVariable removes a variable by ID and releases its name shortcut.
func (r *Registry) unregisterVariable(id registry.ID) {
	r.variablesMu.Lock()
	variable, existed := r.loadVariable(id)
	var envName string
	if existed {
		envName = r.getEnvName(variable)
		r.deleteNameShortcut(envName, id)
		r.variablesByID.Delete(id)
	}
	r.variablesMu.Unlock()

	if existed {
		r.markDefinitionDirty(id, envName)
	}
}

func (r *Registry) applyVariableEvent(e event.Event) {
	variable, ok := e.Data.(env.Variable)
	if !ok {
		r.log.Error("invalid variable payload", zap.String("path", e.Path))
		r.sendReject(e.Path, "invalid variable data type")
		return
	}

	if err := r.storeVariable(variable, e.Path); err != nil {
		r.log.Error("invalid variable", zap.String("path", e.Path), zap.Error(err))
		r.sendReject(e.Path, err.Error())
		return
	}

	r.sendAccept(e.Path)
	r.log.Debug("variable registered", zap.String("id", variable.ID.String()), zap.String("name", variable.Name), zap.String("base_name", r.getEnvName(&variable)))
}

// RegisterVariable registers or updates a variable definition directly (synchronous).
func (r *Registry) RegisterVariable(variable env.Variable) error {
	if err := r.storeVariable(variable, variable.ID.String()); err != nil {
		return err
	}
	r.log.Debug("variable registered directly", zap.String("id", variable.ID.String()), zap.String("name", variable.Name))
	return nil
}

// UnregisterVariable removes a variable definition directly (synchronous).
func (r *Registry) UnregisterVariable(id registry.ID) {
	r.unregisterVariable(id)
	r.log.Debug("variable unregistered directly", zap.String("id", id.String()))
}

func (r *Registry) deleteVariable(e event.Event) {
	varID := registry.ParseID(e.Path)
	r.unregisterVariable(varID)
	r.sendAccept(e.Path)
	r.log.Debug("variable deleted", zap.String("id", varID.String()))
}

func (r *Registry) findVariableByID(id registry.ID) (*env.Variable, error) {
	if variable, ok := r.loadVariable(id); ok {
		return variable, nil
	}
	return nil, env.ErrVariableNotFound
}

func (r *Registry) findVariable(ctx context.Context, name string) (*env.Variable, error) {
	r.variablesMu.RLock()
	defer r.variablesMu.RUnlock()

	// First try to find by exact name
	if varID, ok := r.loadNameShortcut(name); ok {
		return r.findVariableByID(varID)
	}

	// Parse the name as an ID
	nameID := registry.ParseID(name)

	// If no namespace provided, try to add current namespace from context
	if nameID.NS == "" {
		currentNS := r.nsFromCtx(ctx)
		if currentNS != "" {
			// Try with current namespace
			fullNameID := nameID.WithDefaultNS(currentNS)
			r.log.Debug("trying with current namespace", zap.String("original_name", name), zap.String("full_name", fullNameID.String()))

			// Try to find directly by ID in variablesByID
			if variable, err := r.findVariableByID(fullNameID); err == nil {
				r.log.Debug("found variable with current namespace", zap.String("search_name", name), zap.String("found_id", fullNameID.String()))
				return variable, nil
			}
		}
	}

	return r.findVariableByID(nameID)
}

// GetStorage retrieves storage by ID from the registry's in-memory map.
// Context is accepted for interface consistency but not used since storage
// lookup is a local map operation.
func (r *Registry) GetStorage(_ context.Context, id registry.ID) (env.Storage, error) {
	stored, exists := r.storages.Load(id)
	if !exists {
		return nil, env.ErrStorageNotFound
	}
	storage, ok := stored.(env.Storage)
	if !ok {
		return nil, NewInvalidStorageTypeError(id.String())
	}
	return storage, nil
}

func (r *Registry) Get(ctx context.Context, name string) (string, error) {
	variable, err := r.findVariable(ctx, name)
	if err != nil {
		return "", err
	}
	return r.getValue(ctx, variable)
}

func (r *Registry) Lookup(ctx context.Context, name string) (string, bool, error) {
	variable, err := r.findVariable(ctx, name)
	if err != nil {
		return "", false, err
	}
	return r.lookupValue(ctx, variable)
}

func (r *Registry) Set(ctx context.Context, name string, value string) error {
	variable, err := r.findVariable(ctx, name)
	if err != nil {
		return err
	}
	if err := r.setValue(ctx, variable, value); err != nil {
		return err
	}
	r.markValueDirty(variable.ID, r.getEnvName(variable))

	if r.settler != nil {
		if failedEntries, err := r.settler.SettleIfIdle(r.settleContext(ctx)); err != nil {
			return NewEntryRefreshError(name, failedEntries, err)
		}
	}
	return nil
}

func (r *Registry) settleContext(ctx context.Context) context.Context {
	if ctx != nil && event.GetAwaitService(ctx) != nil {
		return ctx
	}
	r.subMu.Lock()
	baseCtx := r.ctx
	r.subMu.Unlock()
	if baseCtx != nil && event.GetAwaitService(baseCtx) != nil {
		return baseCtx
	}
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

func (r *Registry) getValue(ctx context.Context, variable *env.Variable) (string, error) {
	value, found, err := r.lookupValue(ctx, variable)
	if err != nil {
		return "", err
	}
	if !found {
		// Return default if set, otherwise return not found error
		if variable.DefaultValue != "" {
			return variable.DefaultValue, nil
		}
		return "", env.ErrVariableNotFound
	}
	return value, nil
}

func (r *Registry) lookupValue(ctx context.Context, variable *env.Variable) (string, bool, error) {
	storage, err := r.GetStorage(ctx, variable.StorageID)
	if err != nil {
		return "", false, err
	}

	envName := r.getEnvName(variable)
	value, err := storage.Get(ctx, envName)
	if err != nil {
		if errors.Is(err, env.ErrVariableNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	// Empty string is treated as not set
	if value == "" {
		return "", false, nil
	}
	return value, true, nil
}

func (r *Registry) setValue(ctx context.Context, variable *env.Variable, value string) error {
	if variable.ReadOnly {
		return env.ErrVariableReadOnly
	}

	storage, err := r.GetStorage(ctx, variable.StorageID)
	if err != nil {
		return err
	}

	envName := r.getEnvName(variable)
	return storage.Set(ctx, envName, value)
}

func (r *Registry) All(ctx context.Context) (map[string]string, error) {
	result := make(map[string]string)

	r.storages.Range(func(key, value any) bool {
		storage, ok := value.(env.Storage)
		if !ok {
			return true
		}

		variables, err := storage.List(ctx)
		if err != nil {
			r.log.Error("failed to list variables from storage", zap.String("storage_id", fmt.Sprintf("%v", key)), zap.Error(err))
			return true
		}

		for name, val := range variables {
			result[name] = val
		}
		return true
	})

	return result, nil
}

func (r *Registry) loadVariable(id registry.ID) (*env.Variable, bool) {
	if stored, exists := r.variablesByID.Load(id); exists {
		if variable, ok := stored.(env.Variable); ok {
			return &variable, true
		}
	}
	return nil, false
}

func (r *Registry) sendResponse(path event.Path, kind event.Kind, data any) {
	r.subMu.Lock()
	ctx := r.ctx
	r.subMu.Unlock()
	r.bus.Send(ctx, event.Event{
		System: env.System,
		Kind:   kind,
		Path:   path,
		Data:   data,
	})
}

func (r *Registry) sendAccept(path event.Path) {
	r.sendResponse(path, env.EnvAccept, nil)
}

func (r *Registry) sendReject(path event.Path, reason string) {
	r.sendResponse(path, env.EnvReject, reason)
}

// Compile-time interface check
var _ env.Registry = (*Registry)(nil)
