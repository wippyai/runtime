// SPDX-License-Identifier: MPL-2.0

package env

import (
	"context"
	"errors"
	"fmt"
	"sync"

	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/runtime"
	"go.uber.org/zap"
)

// Registry holds environment storages and variable definitions. Definitions
// change only through its direct methods, which the env entry managers call
// while applying entries; the managers also announce each change on the bus
// as a notification for other subscribers.
type Registry struct {
	log             *zap.Logger
	applier         env.Applier
	storages        sync.Map
	variablesByID   sync.Map
	variablesByName sync.Map
	variablesMu     sync.RWMutex // Keeps variable definitions and shortcuts consistent during lookups and mutations.
}

// Option configures a Registry.
type Option func(*Registry)

// WithApplier makes Set apply each value together with the registry entries
// that resolve the variable it writes.
func WithApplier(applier env.Applier) Option {
	return func(r *Registry) {
		r.applier = applier
	}
}

// NewRegistry creates an empty registry.
func NewRegistry(log *zap.Logger, opts ...Option) *Registry {
	if log == nil {
		log = zap.NewNop()
	}
	r := &Registry{log: log}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

func (r *Registry) getEnvName(variable *env.Variable) string {
	if variable.Name != "" {
		return variable.Name
	}
	return variable.ID.String()
}

func (r *Registry) storeNameShortcut(envName string, id registry.ID, newClaim bool) {
	if existing, ok := r.loadNameShortcut(envName); ok && !existing.Equal(id) {
		if newClaim {
			r.log.Error("duplicate env variable names are invalid. "+
				"Removing the owner will break plain-name lookups for the other declaration. "+
				"This duplicate will be rejected once strict registration exists.",
				zap.String("base_name", envName),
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

// RegisterStorage registers or replaces the storage backend under id.
func (r *Registry) RegisterStorage(id registry.ID, storage env.Storage) {
	r.storages.Store(id, storage)
	r.log.Debug("storage registered", zap.String("id", id.String()))
}

// UnregisterStorage removes the storage backend registered under id.
func (r *Registry) UnregisterStorage(id registry.ID) {
	r.storages.Delete(id)
	r.log.Debug("storage unregistered", zap.String("id", id.String()))
}

// storeVariable validates the variable and stores it by ID, maintaining the
// name shortcut index. On a rename the old name shortcut owned by the same ID
// is released. The name shortcut is only claimed when the name is free or already
// owned by this ID; a name already owned by a different ID keeps its owner and
// the variable is reachable by ID only.
func (r *Registry) storeVariable(variable env.Variable) error {
	if err := variable.Validate(); err != nil {
		return NewInvalidVariableError(err)
	}

	if _, exists := r.storages.Load(variable.StorageID); !exists {
		return NewReferencedStorageNotFoundError(variable.StorageID.String())
	}

	envName := r.getEnvName(&variable)

	r.variablesMu.Lock()
	defer r.variablesMu.Unlock()

	// An update with the same name repeats the existing claim.
	newClaim := true
	if oldVariable, ok := r.loadVariable(variable.ID); ok {
		oldBaseName := r.getEnvName(oldVariable)
		newClaim = oldBaseName != envName
		if newClaim {
			r.deleteNameShortcut(oldBaseName, variable.ID)
		}
	}

	r.variablesByID.Store(variable.ID, variable)
	r.storeNameShortcut(envName, variable.ID, newClaim)
	return nil
}

// unregisterVariable removes a variable by ID and releases its name shortcut.
func (r *Registry) unregisterVariable(id registry.ID) {
	r.variablesMu.Lock()
	defer r.variablesMu.Unlock()

	if variable, ok := r.loadVariable(id); ok {
		r.deleteNameShortcut(r.getEnvName(variable), id)
	}
	r.variablesByID.Delete(id)
}

// RegisterVariable registers or updates a variable definition.
func (r *Registry) RegisterVariable(variable env.Variable) error {
	if err := r.storeVariable(variable); err != nil {
		return err
	}
	r.log.Debug("variable registered", zap.String("id", variable.ID.String()), zap.String("name", variable.Name))
	return nil
}

// UnregisterVariable removes a variable definition.
func (r *Registry) UnregisterVariable(id registry.ID) {
	r.unregisterVariable(id)
	r.log.Debug("variable unregistered", zap.String("id", id.String()))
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
	if r.applier == nil {
		_, _, err := r.write(ctx, name, value)
		return err
	}
	return r.applier.ApplyEnvironment(ctx, func(ctx context.Context) ([]registry.ID, func(context.Context) error, error) {
		return r.write(ctx, name, value)
	})
}

// write stores value for the variable name in the storage its storage writes
// to. It returns the variables that read that key from that storage and an
// undo restoring what the storage held, or nothing when the storage already
// holds the value.
func (r *Registry) write(ctx context.Context, name, value string) ([]registry.ID, func(context.Context) error, error) {
	variable, err := r.findVariable(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	if variable.ReadOnly {
		return nil, nil, env.ErrVariableReadOnly
	}
	storage, err := r.GetStorage(ctx, variable.StorageID)
	if err != nil {
		return nil, nil, err
	}
	target := writeTarget(storage)
	key := r.getEnvName(variable)

	previous, err := target.Get(ctx, key)
	held := err == nil
	if err != nil && !errors.Is(err, env.ErrVariableNotFound) {
		return nil, nil, err
	}
	if held && previous == value {
		return nil, nil, nil
	}
	if err := target.Set(ctx, key, value); err != nil {
		return nil, nil, err
	}
	undo := func(ctx context.Context) error {
		if held {
			return target.Set(ctx, key, previous)
		}
		return target.Delete(ctx, key)
	}
	return r.variablesReading(target, key), undo, nil
}

// writeTarget follows a storage chain to the storage that takes its writes.
func writeTarget(storage env.Storage) env.Storage {
	for {
		chain, ok := storage.(env.StorageChain)
		if !ok {
			return storage
		}
		storages := chain.Storages()
		if len(storages) == 0 {
			return storage
		}
		storage = storages[0]
	}
}

// readsFrom reports whether storage reads from target, itself or through a
// storage chain.
func readsFrom(storage, target env.Storage) bool {
	if storage == target {
		return true
	}
	chain, ok := storage.(env.StorageChain)
	if !ok {
		return false
	}
	for _, child := range chain.Storages() {
		if readsFrom(child, target) {
			return true
		}
	}
	return false
}

// variablesReading returns the variables that read key from target.
func (r *Registry) variablesReading(target env.Storage, key string) []registry.ID {
	r.variablesMu.RLock()
	defer r.variablesMu.RUnlock()
	var ids []registry.ID
	r.variablesByID.Range(func(stored, _ any) bool {
		id, _ := stored.(registry.ID)
		variable, ok := r.loadVariable(id)
		if !ok || r.getEnvName(variable) != key {
			return true
		}
		if storage, found := r.storages.Load(variable.StorageID); found {
			if s, ok := storage.(env.Storage); ok && readsFrom(s, target) {
				ids = append(ids, variable.ID)
			}
		}
		return true
	})
	return ids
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

// Compile-time interface check
var _ env.Registry = (*Registry)(nil)
