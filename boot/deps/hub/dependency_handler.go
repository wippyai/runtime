// SPDX-License-Identifier: MPL-2.0

package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/payload"
	regapi "github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/boot/build"
	"github.com/wippyai/runtime/boot/build/stages"
	"github.com/wippyai/runtime/boot/deps/artifact"
	"github.com/wippyai/runtime/boot/deps/auth"
	"github.com/wippyai/runtime/boot/deps/lock"
	entrypkg "github.com/wippyai/runtime/system/entry"
	"go.uber.org/zap"
)

const (
	moduleSourceHub               = "hub"
	moduleSourceReplacementTreeV1 = "replacement-tree-v1"
	extractedModuleMeta           = ".wippy-module.yaml"
)

type DependencyHandlerOptions struct {
	Hub                   HubClient
	Resolver              regapi.DependencyResolver
	Artifacts             *artifact.Registry
	Logger                *zap.Logger
	UnpackModules         *bool
	LockPath              string
	VendorDir             string
	ArtifactRoot          string
	WorkspaceReplacements []lock.Replacement
	ResolveTimeout        time.Duration
	DownloadTimeout       time.Duration
}
type DependencyHandler struct {
	hub             HubClient
	resolver        regapi.DependencyResolver
	manifestCache   *ManifestCache
	logger          *zap.Logger
	lock            *lock.Lock
	artifacts       *artifact.Registry
	deployment      *regapi.Deployment
	artifactRoot    string
	replacements    map[string]lock.Replacement
	vendorDir       string
	resolveTimeout  time.Duration
	downloadTimeout time.Duration
}

// HubClient defines the hub operations required for dependency handling.
//
//nolint:revive // keeps explicit package-disambiguated API name.
type HubClient interface {
	ManifestProvider
	GetDownloadURL(ctx context.Context, params *DownloadParams) (*DownloadInfo, error)
	DownloadToFile(ctx context.Context, url, destPath string) error
}

// DependencyDefinition represents the data structure of an ns.dependency entry.
type DependencyDefinition struct {
	Component  string      `json:"component" yaml:"component"`
	Version    string      `json:"version" yaml:"version"`
	Parameters []Parameter `json:"parameters" yaml:"parameters"`
}

// Parameter represents a single parameter in a dependency definition.
// Value carries the supplied value in its source type so typed parameters
// decode without forcing a string.
type Parameter struct {
	Value any    `json:"value" yaml:"value"`
	Name  string `json:"name" yaml:"name"`
}

func NewDependencyHandler(opts DependencyHandlerOptions) (*DependencyHandler, error) {
	logger := opts.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	client := opts.Hub
	if client == nil {
		hubClient, err := NewClientFromAuth("")
		if err != nil {
			return nil, err
		}
		client = hubClient
	}

	lockPath := opts.LockPath
	if lockPath == "" {
		if found, err := lock.Find(".", lock.DefaultFilename); err == nil {
			lockPath = found
		}
	}

	var lockObj *lock.Lock
	if lockPath != "" {
		var err error
		lockObj, err = lock.New(lockPath,
			lock.WithWorkspaceReplacements(opts.WorkspaceReplacements),
			lock.WithUnpackModulesOverride(opts.UnpackModules))
		if err != nil {
			return nil, err
		}
	}

	vendorDir := opts.VendorDir
	if vendorDir == "" && lockObj != nil {
		lockDir := filepath.Dir(lockObj.Path())
		vendorDir = filepath.Join(lockDir, lockObj.GetVendorPath())
	}
	if vendorDir == "" {
		vendorDir = filepath.Join(".wippy", "vendor")
	}
	artifactRoot := opts.ArtifactRoot
	if artifactRoot == "" {
		artifactRoot = filepath.Dir(vendorDir)
	}

	replacements := make(map[string]lock.Replacement)
	if lockObj != nil {
		for _, replacement := range lockObj.GetReplacements() {
			replacements[replacement.From] = replacement
		}
	}

	return &DependencyHandler{
		hub:             client,
		manifestCache:   NewManifestCache(client),
		logger:          logger,
		resolver:        opts.Resolver,
		artifacts:       opts.Artifacts,
		artifactRoot:    artifactRoot,
		vendorDir:       vendorDir,
		resolveTimeout:  opts.ResolveTimeout,
		downloadTimeout: opts.DownloadTimeout,
		lock:            lockObj,
		replacements:    replacements,
	}, nil
}

// Close releases the handler's background cache resources after its operations
// have stopped. It is safe to call more than once or on a nil handler.
func (h *DependencyHandler) Close() {
	if h != nil && h.manifestCache != nil {
		h.manifestCache.Close()
	}
}

// PrepareRestore loads the deployment baseline and prefetches immutable artifacts
// recorded for the current registry version. Historical local replacements are
// validated during reconciliation against the final declarations. Version
// selection remains the stored resolution. The caller's dependency access
// policy determines whether a missing artifact may be downloaded.
func (h *DependencyHandler) PrepareRestore(ctx context.Context, history regapi.History) error {
	if h == nil {
		return ErrDependencyHandlerNotConfigured
	}
	resolutions, ok := history.(regapi.ResolutionHistory)
	if !ok {
		// A history that records no resolutions has no recorded artifacts to
		// materialize, so startup proceeds on the baseline alone.
		if h.logger != nil {
			h.logger.Debug("history records no dependency resolutions, skipping restore")
		}
		return nil
	}
	configured, err := h.deploymentFromLock()
	if err != nil {
		return err
	}
	head, err := history.Head()
	if err != nil {
		var categorized apierror.Error
		if errors.As(err, &categorized) && categorized.Kind() == apierror.NotFound {
			h.deployment = configured
			return nil
		}
		return NewRestoreReadError("read registry head", err)
	}
	resolution, err := resolutions.GetDependencyResolution(head)
	if errors.Is(err, regapi.ErrDependencyResolutionNotFound) {
		h.deployment = configured
		return nil
	}
	if err != nil {
		return NewRestoreReadError("read dependency resolution", err)
	}
	deployment := configured
	if deployment == nil {
		deployment = resolution.Deployment.Canonical()
	}
	effective, err := resolvedModulesFromStored(resolution)
	if err != nil {
		return err
	}
	if deployment == nil {
		// A source checkout has an unrooted lock: its ordinary lock loader has
		// already published the deployment sources. History may add modules, but
		// it must not turn that development shape into a persisted Hub root.
		if h.lock != nil {
			h.deployment = nil
			effective = withoutRepinnedModules(effective, resolution.Modules, lockPins(h.lock))
			return h.prepareRecordedArtifacts(ctx, effective)
		}
		return NewDeploymentBaselineError("persisted deployment baseline is unavailable", "start once with its lock file")
	}
	h.deployment = deployment
	baseline, err := resolvedModulesFromRecords(deployment.Modules)
	if err != nil {
		return err
	}
	if err := h.refreshReplacementModuleIdentities(baseline); err != nil {
		return err
	}
	if err := h.prepareRestoreSources(ctx, baseline); err != nil {
		return err
	}
	if resolution.Deployment != nil {
		effective = withoutRepinnedModules(effective, resolution.Deployment.Modules, deployment.Modules)
	}
	return h.prepareRecordedArtifacts(ctx, effective)
}
func (h *DependencyHandler) deploymentFromLock() (*regapi.Deployment, error) {
	if h == nil || h.lock == nil {
		return nil, nil
	}
	roots := h.lock.GetRootModules()
	if len(roots) != 1 {
		return nil, nil
	}
	if len(h.replacements) != 0 {
		return nil, nil
	}
	deployment := &regapi.Deployment{Root: roots[0], Modules: make([]regapi.ResolvedModule, 0, len(h.lock.GetModules()))}
	for _, module := range h.lock.GetModules() {
		algorithm, digest, err := parseExpectedDigest(module.Hash)
		if err != nil || algorithm != "sha256" || len(digest) != 64 {
			return nil, NewModuleIdentityError("deployment module has invalid artifact digest", module.Name, nil)
		}
		deployment.Modules = append(deployment.Modules, regapi.ResolvedModule{
			Name: module.Name, Version: module.Version, VersionID: module.Version,
			Source: moduleSourceHub, Digest: "sha256:" + strings.ToLower(digest),
		})
	}
	return deployment.Canonical(), nil
}
func (h *DependencyHandler) isDeploymentRoot(module string) bool {
	if h.deployment != nil {
		return module == h.deployment.Root
	}
	return h.lock != nil && h.lock.IsRootModule(module)
}
func (h *DependencyHandler) Expand(ctx context.Context, op regapi.Operation, snapshot regapi.State) (regapi.DirectiveResult, error) {
	return h.expand(ctx, op, snapshot, nil, nil, nil, regapi.ChangeSet{op})
}
func (h *DependencyHandler) expand(
	ctx context.Context,
	op regapi.Operation,
	snapshot regapi.State,
	extraControlled map[string]struct{},
	extraMutable map[string]struct{},
	freshRoots map[string]struct{},
	authoredChanges regapi.ChangeSet,
) (regapi.DirectiveResult, error) {
	if h == nil || h.hub == nil {
		return regapi.DirectiveResult{}, ErrDependencyHandlerNotConfigured
	}
	if err := ctx.Err(); err != nil {
		return regapi.DirectiveResult{}, err
	}

	entry, ok := resolveOperationEntry(op, snapshot)
	if !ok {
		return regapi.DirectiveResult{}, nil
	}
	if entry.Kind != regapi.NamespaceDependency {
		return regapi.DirectiveResult{}, nil
	}
	if !isRootDependency(entry) {
		return regapi.DirectiveResult{}, nil
	}

	transcoder := payload.GetTranscoder(ctx)
	if transcoder == nil {
		return regapi.DirectiveResult{}, ErrDependencyTranscoderMissing
	}
	// Graph-less historical restoration does not prove the new batch policy.
	// Only fresh authored applies (whose replay context is empty) record it.
	if hasDependencyReplayChanges(ctx) {
		authoredChanges = nil
	}

	lockedVersions, err := h.installedModuleVersions(ctx, transcoder, snapshot)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}

	controlledModules, err := h.collectControlledModules(ctx, snapshot, transcoder)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	for module := range extraControlled {
		controlledModules[module] = struct{}{}
	}

	rootDeps, refDeps, err := h.collectDesiredDependencies(ctx, op, snapshot, transcoder, freshRoots)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	desiredDeps := append(append([]desiredDependency(nil), rootDeps...), refDeps...)

	// A reference introduced by this changeset for a component that is not
	// installed yet is a planning error, not a fold: the second install attempt
	// keeps the established "update that dependency instead" answer. Every
	// fresh declaration is gated, not only the driving operation's.
	fresh := make(map[string]struct{}, len(freshRoots)+1)
	if op.Kind == regapi.EntryCreate {
		fresh[idKey(op.Entry.ID)] = struct{}{}
	}
	for key := range freshRoots {
		fresh[key] = struct{}{}
	}
	if len(fresh) > 0 && len(refDeps) > 0 {
		for _, ref := range refDeps {
			if _, isFresh := fresh[idKey(ref.entry.ID)]; !isFresh {
				continue
			}
			if lockedVersions[ref.definition.Component] != "" {
				continue
			}
			controllerID := ref.entry.ID
			for _, root := range rootDeps {
				if root.definition.Component == ref.definition.Component {
					controllerID = root.entry.ID
					break
				}
			}
			return regapi.DirectiveResult{}, NewDependencyRootConflictError(
				ref.definition.Component, controllerID.String(), ref.entry.ID.String(),
			)
		}
	}

	mutableModules, err := h.operationModules(ctx, op, snapshot, transcoder)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	for module := range extraMutable {
		mutableModules[module] = struct{}{}
	}
	authoredIDs := make(map[string]struct{}, len(authoredChanges))
	for _, change := range authoredChanges {
		authoredIDs[idKey(change.Entry.ID)] = struct{}{}
	}
	solverDeps := h.solverDependencies(desiredDeps, mutableModules, authoredIDs)
	desiredRoots := dependencyDefinitions(solverDeps)
	resolved, err := h.resolveEffectiveModules(ctx, desiredRoots, lockedVersions, h.currentResolution(ctx), snapshot)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	for _, ref := range solverDeps {
		selected, ok := selectedModuleVersion(resolved, ref.definition.Component)
		if !ok || !storedVersionSatisfies(selected, ref.definition.Version) {
			return regapi.DirectiveResult{}, NewStoredResolutionError("folded dependency reference is not satisfied by the selection", map[string]any{
				"entry_id":  ref.entry.ID.String(),
				"component": ref.definition.Component,
				"required":  ref.definition.Version,
				"selected":  selected,
			})
		}
	}

	opComponent := ""
	for _, dep := range desiredDeps {
		if idsEqual(dep.entry.ID, op.Entry.ID) {
			opComponent = dep.definition.Component
			break
		}
	}
	_, installedDigests := h.currentModuleIdentities(ctx)
	// Lock versions also seed the solver for packs that are not resident yet.
	// Diff against resident selections so those packs still get materialized.
	installedVersions := make(map[string]string, len(lockedVersions))
	for _, resident := range snapshot {
		if module := entryModule(resident); module != "" {
			installedVersions[module] = lockedVersions[module]
		}
	}
	strictModules := touchedModuleIdentities(
		resolved,
		installedVersions,
		installedDigests,
		opComponent,
	)
	strictSet := stringSet(strictModules)
	resolvedSet := resolvedModuleSet(resolved)
	for module := range extraMutable {
		if _, desired := resolvedSet[module]; desired {
			strictSet[module] = struct{}{}
		}
	}
	strictModules = make([]string, 0, len(strictSet))
	for module := range strictSet {
		strictModules = append(strictModules, module)
	}
	sort.Strings(strictModules)
	touchedModules := stringSet(strictModules)
	for module := range mutableModules {
		touchedModules[module] = struct{}{}
	}
	desiredModules := resolvedModuleSet(resolved)
	addModuleSet(controlledModules, desiredModules)
	// Requirement targets are reloaded from their raw artifacts without making
	// their modules mutable, so unrelated resident entries stay preserved.
	reloadedModules := make(map[string]struct{}, len(touchedModules))
	addModuleSet(reloadedModules, touchedModules)
	requirementTargets := make(map[string]struct{})

	var moduleEntries regapi.State
	var combined []regapi.Entry
	unpackPlan := &unpackPlan{}
	defer func() { _ = unpackPlan.cleanup() }()
	toLoad := touchedModules
	for {
		loaded, loadedPlan, err := h.loadModuleEntries(ctx, filterResolvedModules(resolved, toLoad), snapshot, transcoder)
		if err != nil {
			return regapi.DirectiveResult{}, err
		}
		unpackPlan.staged = append(unpackPlan.staged, loadedPlan.take()...)
		moduleEntries = append(moduleEntries, loaded...)

		combined = make(regapi.State, 0, len(snapshot)+len(moduleEntries))
		for _, e := range snapshot {
			if module := entryModule(e); module != "" {
				if _, controlled := controlledModules[module]; controlled {
					if _, desired := desiredModules[module]; !desired {
						continue
					}
					if _, reloaded := reloadedModules[module]; reloaded {
						continue
					}
				}
			}
			combined = append(combined, e)
		}
		combined = append(combined, moduleEntries...)
		for _, change := range authoredChanges {
			combined = applyOperationToState(combined, change)
		}
		// A changed declaration can reconfigure an unchanged child. Reload its
		// authored entries before linking, including self-targeted defaults.
		desiredState := applyOperationToState(combined, op)
		parameterModules, err := changedDependencyParameterModules(ctx, snapshot, desiredState, transcoder)
		if err != nil {
			return regapi.DirectiveResult{}, err
		}
		targets, err := changedRequirementTargets(ctx, snapshot, desiredState, transcoder)
		if err != nil {
			return regapi.DirectiveResult{}, err
		}
		addModuleSet(requirementTargets, targets.entries)
		toLoad = make(map[string]struct{})
		for module := range parameterModules {
			if _, desired := desiredModules[module]; !desired {
				continue
			}
			if _, touched := touchedModules[module]; touched {
				continue
			}
			touchedModules[module] = struct{}{}
			strictModules = append(strictModules, module)
			if _, reloaded := reloadedModules[module]; !reloaded {
				toLoad[module] = struct{}{}
				reloadedModules[module] = struct{}{}
			}
		}
		for module := range targets.modules {
			if _, desired := desiredModules[module]; !desired {
				continue
			}
			if _, reloaded := reloadedModules[module]; reloaded {
				continue
			}
			toLoad[module] = struct{}{}
			reloadedModules[module] = struct{}{}
		}
		if len(toLoad) == 0 {
			break
		}
	}
	sort.Strings(strictModules)
	bindingArtifacts, bindingPlan, err := h.bindingArtifacts(ctx, resolved, moduleEntries, snapshot, authoredChanges, transcoder)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	defer func() { _ = bindingPlan.cleanup() }()
	authoredEntries, err := authoredDependencyEntries(ctx, bindingArtifacts, authoredChanges, transcoder)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	keptBindings := retainedBindings(h.currentResolution(ctx), snapshot, moduleEntries, authoredChanges)
	boundEntries, err := bindingDependencies(ctx, combined, keptBindings, transcoder)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	// Link against the effective graph, including dependency parameters from
	// unchanged resident modules. Only root dependencies drive the solver.
	linkState := applyOperationToState(combined, op)
	linkDeps := mergeLinkDependencies(authoredEntries, mergeLinkDependencies(boundEntries, linkState))

	pipeline := build.New(
		stages.Override(stages.WithMissingOverrideEntriesIgnored()),
		stages.Disable(),
		stages.Link(stages.WithDependencies(linkDeps), stages.WithStrictRequirementModules(strictModules)),
		stages.Override(stages.WithMissingOverrideEntriesIgnored()),
	)
	if err := pipeline.Execute(ctx, &combined); err != nil {
		return regapi.DirectiveResult{}, NewDependencyPipelineError(err)
	}

	additional, err := (operationPlanner{resolver: h.resolver}).plan(snapshot, combined, operationPlanOptions{
		originalKey:       idKey(op.Entry.ID),
		controlledModules: controlledModules,
		// The resolution diff also makes changed child packs mutable. Their
		// selected artifacts must publish definitions alongside their identities.
		mutableModules:     touchedModules,
		requirementTargets: requirementTargets,
	})
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	refreshKeys := moduleRootRefreshedEntries(ctx, transcoder, unpackPlan.staged, snapshot)
	additional = appendModuleRootRefreshes(additional, combined, refreshKeys)

	scoped := make([]regapi.ScopedOperation, 0, len(additional))
	for _, op := range additional {
		scoped = append(scoped, regapi.ScopedOperation{
			Operation: op,
			Scope:     regapi.ScopeBaseline,
		})
	}

	var effects []regapi.Effect
	artifactEffect, err := h.buildArtifactEffect(ctx, resolved, combined)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	packEffect, err := h.buildEmbedPackEffect(ctx, resolved, controlledModules)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	filesystemEffect, err := h.buildModuleFilesystemEffect(resolved, controlledModules, unpackPlan)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	if artifactEffect != nil {
		effects = append(effects, artifactEffect)
	}
	if filesystemEffect != nil {
		effects = append(effects, filesystemEffect)
	}
	if packEffect != nil {
		effects = append(effects, packEffect)
	}

	// The graph describes the state this operation produces; its baseline
	// binding must be computed over that state, never over the one being left,
	// or a later version transition sees a digest that names the wrong side.
	finalState := applyOperationToState(combined, op)
	finalDeps, err := h.collectSnapshotDependencies(ctx, finalState, transcoder)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	rootDeps, refDeps, err = foldRootDependencyComponents(finalDeps, fresh, true)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	if err := validateMaterializedDependencies(ctx, finalState, resolved, transcoder); err != nil {
		return regapi.DirectiveResult{}, err
	}
	selectedResolution, err := h.resolutionForSnapshot(ctx, finalState, rootDeps, refDeps, resolved, transcoder)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	if err := recordBindings(ctx, selectedResolution, keptBindings, authoredEntries, transcoder); err != nil {
		return regapi.DirectiveResult{}, err
	}
	selectedResolution = selectedResolution.Canonical()
	return regapi.DirectiveResult{
		Applied:    true,
		Resolution: selectedResolution,
		Additional: scoped,
		Effects:    effects,
		Refresh:    moduleRootRefreshIDs(combined, refreshKeys),
	}, nil
}

// ExpandChanges resolves the final declarative root set for one registry
// transaction. Earlier operations are folded into a temporary snapshot and
// the last operation drives the existing expansion path, so agents retain the
// same simple entry-update surface for both single and multi-root updates.
func (h *DependencyHandler) ExpandChanges(ctx context.Context, changes regapi.ChangeSet, snapshot regapi.State) (regapi.DirectiveResult, error) {
	if len(changes) == 0 {
		return regapi.DirectiveResult{}, nil
	}
	if h == nil || h.hub == nil {
		return regapi.DirectiveResult{}, ErrDependencyHandlerNotConfigured
	}
	transcoder := payload.GetTranscoder(ctx)
	if transcoder == nil {
		return regapi.DirectiveResult{}, ErrDependencyTranscoderMissing
	}
	// Planner batches every ns.dependency operation, including dependencies
	// owned by module manifests. Only authored roots drive whole-graph solving.
	// Filter against a rolling state so a delete is recognized from its old
	// entry and a create/update from its new entry.
	rollingMap := make(regapi.StateMap, len(snapshot)+len(changes))
	for _, entry := range snapshot {
		rollingMap[entry.ID] = entry
	}
	rootChanges := make(regapi.ChangeSet, 0, len(changes))
	for _, op := range changes {
		old, hadOld := rollingMap[op.Entry.ID]
		rolling := make(regapi.State, 0, len(rollingMap))
		for _, entry := range rollingMap {
			rolling = append(rolling, entry)
		}
		resolved, hasResolved := resolveOperationEntry(op, rolling)
		if (hadOld && isRootDependency(old)) || (hasResolved && isRootDependency(resolved)) {
			rootChanges = append(rootChanges, op)
		}
		switch op.Kind {
		case regapi.EntryCreate, regapi.EntryUpdate:
			rollingMap[op.Entry.ID] = op.Entry
		case regapi.EntryDelete:
			delete(rollingMap, op.Entry.ID)
		}
	}
	if len(rootChanges) == 0 {
		return regapi.DirectiveResult{}, nil
	}
	originalIDs := make(map[string]struct{}, len(snapshot))
	for _, entry := range snapshot {
		originalIDs[idKey(entry.ID)] = struct{}{}
	}
	freshRoots := make(map[string]struct{}, len(rootChanges))
	for _, op := range rootChanges {
		if op.Kind != regapi.EntryCreate {
			continue
		}
		key := idKey(op.Entry.ID)
		if _, existed := originalIDs[key]; !existed {
			freshRoots[key] = struct{}{}
		}
	}
	if len(rootChanges) == 1 {
		driver, ok := rootExpansionDriver(rootChanges[0], snapshot)
		if !ok {
			return regapi.DirectiveResult{}, nil
		}
		return h.expand(ctx, driver, snapshot, nil, nil, freshRoots, rootChanges)
	}
	changes = rootChanges
	// Preserve ownership from both sides of the batch. Looking only at the
	// folded state loses modules owned by an earlier delete or retarget, leaving
	// their entries and embedded packs live after the root has gone away.
	extraControlled, err := h.collectControlledModules(ctx, snapshot, transcoder)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	extraMutable := make(map[string]struct{})
	stateMap := make(regapi.StateMap, len(snapshot)+len(changes)-1)
	for _, entry := range snapshot {
		stateMap[entry.ID] = entry
	}
	for _, op := range changes[:len(changes)-1] {
		rolling := make(regapi.State, 0, len(stateMap))
		for _, entry := range stateMap {
			rolling = append(rolling, entry)
		}
		affected, opErr := h.operationModules(ctx, op, rolling, transcoder)
		if opErr != nil {
			return regapi.DirectiveResult{}, opErr
		}
		for module := range affected {
			extraMutable[module] = struct{}{}
		}
		switch op.Kind {
		case regapi.EntryCreate, regapi.EntryUpdate:
			stateMap[op.Entry.ID] = op.Entry
		case regapi.EntryDelete:
			delete(stateMap, op.Entry.ID)
		}
	}
	working := make(regapi.State, 0, len(stateMap))
	for _, entry := range stateMap {
		working = append(working, entry)
	}
	// A root retagged as module-owned is declaratively a root deletion. Drive
	// expansion with that deletion so cleanup cannot be skipped merely because
	// the final form is still an ns.dependency entry.
	driver, ok := rootExpansionDriver(changes[len(changes)-1], working)
	if !ok {
		return regapi.DirectiveResult{}, nil
	}
	return h.expand(ctx, driver, working, extraControlled, extraMutable, freshRoots, changes)
}

// ReconcileResolution materializes a previously selected graph. An unchanged
// deployment replays it without resolving again. A changed deployment resolves
// the final combined declarations once and binds the repaired graph to the new
// baseline. History is reduced before either path, so this remains a whole-graph
// operation rather than one expansion per historical version.
func (h *DependencyHandler) ReconcileResolution(
	ctx context.Context,
	current regapi.State,
	target regapi.State,
	resolution *regapi.DependencyResolution,
) (regapi.DirectiveResult, error) {
	if h == nil || h.hub == nil {
		return regapi.DirectiveResult{}, ErrDependencyHandlerNotConfigured
	}
	if resolution == nil || !resolution.Valid() {
		return regapi.DirectiveResult{}, NewStoredResolutionError("", nil)
	}
	transcoder := payload.GetTranscoder(ctx)
	if transcoder == nil {
		return regapi.DirectiveResult{}, ErrDependencyTranscoderMissing
	}

	snapshotDeps, err := h.collectSnapshotDependencies(ctx, target, transcoder)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	// Lenient fold: committed state must always reconcile — replay is anchored
	// by the stored root/reference partition, and parameter drift is handled by
	// the parameter reconciliation sweep, never by a fold conflict here.
	rootDeps, refDeps, err := foldRootDependencyComponents(snapshotDeps, nil, false)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	desiredDeps := append(append([]desiredDependency(nil), rootDeps...), refDeps...)

	// The registry carries the pristine deployment separately from both the
	// live state and history target. Neither is a deployment input.
	baselineDigest, err := h.deploymentBaselineDigest(ctx, target, transcoder)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	refreshReason, err := h.resolutionRefreshReason(ctx, target, rootDeps, refDeps, resolution, baselineDigest, transcoder)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}

	replacingOwners := make(map[string]struct{})
	if refreshReason != "" {
		for _, dep := range desiredDeps {
			replacingOwners[dep.definition.Component] = struct{}{}
		}
	}
	solverDeps := h.solverDependencies(desiredDeps, replacingOwners, nil)
	if refreshReason != "" {
		// A new deployment releases old package pins, not authored overrides
		// made after that package's last selection. Keep those in the solve.
		overrides, replayErr := h.ownedDependencyChanges(ctx, resolution, transcoder)
		if replayErr != nil {
			return regapi.DirectiveResult{}, replayErr
		}
		retained := make(map[regapi.ID]struct{}, len(solverDeps))
		for _, dep := range solverDeps {
			retained[dep.entry.ID] = struct{}{}
		}
		for _, dep := range desiredDeps {
			if _, already := retained[dep.entry.ID]; already {
				continue
			}
			if operation, authored := overrides[dep.entry.ID]; authored && operation.Kind != regapi.EntryDelete {
				solverDeps = append(solverDeps, dep)
			}
		}
	}
	var resolved []ResolvedModule
	effectiveResolution := resolution.Canonical()
	if refreshReason != "" {
		logger := h.logger
		if logger == nil {
			logger = zap.NewNop()
		}
		if upgraded, stored, ok := h.upgradeLegacyReferencedResolution(ctx, current, snapshotDeps, resolution, baselineDigest, transcoder); ok {
			logger.Info("upgrading legacy dependency resolution in place: stored selection satisfies folded reference declarations",
				zap.String("stored_resolution_digest", resolution.Digest),
				zap.String("upgraded_resolution_digest", upgraded.Digest))
			effectiveResolution = upgraded
			resolved = stored
		} else {
			logger.Warn("stored dependency resolution does not match deployment baseline; resolving final declarations",
				zap.String("reason", refreshReason),
				zap.String("stored_baseline_digest", resolution.BaselineDigest),
				zap.String("deployment_baseline_digest", baselineDigest),
				zap.String("stored_resolution_digest", resolution.Digest))
			resolved, err = h.refreshResolvedModules(ctx, current, transcoder, resolution, solverDeps)
			if err != nil {
				return regapi.DirectiveResult{}, err
			}
			effectiveResolution = dependencyResolution(rootDeps, refDeps, resolved)
			effectiveResolution.BaselineDigest = baselineDigest
			effectiveResolution = effectiveResolution.Canonical()
		}
	} else {
		// Unowned declaration drift is not module materialization. Reject it
		// before attempting artifact access, as on the original strict path.
		rootDeps, refDeps, declarationErr := h.collectResolutionDependencies(ctx, target, transcoder, resolution.Roots, resolution.References)
		if declarationErr != nil {
			ownedRoots := false
			for _, entry := range target {
				if entry.Kind == regapi.NamespaceDependency && entry.Registry.Root && entryModule(entry) != "" {
					ownedRoots = true
					break
				}
			}
			if !ownedRoots {
				return regapi.DirectiveResult{}, declarationErr
			}
			solverDeps = nil
		} else {
			solverDeps = append(append([]desiredDependency(nil), rootDeps...), refDeps...)
		}
		resolved, err = resolvedModulesFromStored(resolution)
		if err != nil {
			return regapi.DirectiveResult{}, err
		}
	}
	for _, root := range solverDeps {
		selected, ok := selectedModuleVersion(resolved, root.definition.Component)
		if !ok || !storedVersionSatisfies(selected, root.definition.Version) {
			return regapi.DirectiveResult{}, NewStoredResolutionError("selected module does not satisfy its declaration", map[string]any{
				"component": root.definition.Component,
				"selected":  selected,
				"declared":  root.definition.Version,
				"entry_id":  root.entry.ID.String(),
			})
		}
	}
	if err := h.refreshReplacementModuleIdentities(resolved); err != nil {
		return regapi.DirectiveResult{}, err
	}
	effectiveResolution.Deployment = h.deployment.Canonical()
	if refreshReason != "" || (resolution.BaselineDigest != "" && resolution.BaselineDigest != baselineDigest) {
		effectiveResolution.BaselineDigest = baselineDigest
	}
	if refreshReason != "" {
		if err := recordBindings(ctx, effectiveResolution, resolutionBindingIndex(resolution), nil, transcoder); err != nil {
			return regapi.DirectiveResult{}, err
		}
	}
	effectiveResolution = effectiveResolution.Canonical()
	// A local replacement is a mutable development source. Reconciliation uses
	// its current identity to decide which resident entries must be reloaded,
	// while effectiveResolution remains the immutable checkpoint for this
	// history version.

	desiredModules := resolvedModuleSet(resolved)
	// A stored graph is authoritative by content identity, not merely version.
	_, installedDigests := h.currentModuleIdentities(ctx)
	baselineDigests := h.baselineModuleDigests()
	replay, restoring := regapi.DependencyReplayStateFromContext(ctx)
	replayedPacks := make(map[string]struct{})
	touched := make(map[string]struct{}, len(desiredModules))
	mutable := make(map[string]struct{}, len(desiredModules))
	nonStrictRequirements := make(map[string]struct{})
	parameterModules, err := changedDependencyParameterModules(ctx, current, target, transcoder)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	for module := range parameterModules {
		if _, desired := desiredModules[module]; !desired {
			continue
		}
		// Parameter changes must be linked from the raw artifact. Re-linking the
		// resident entry would apply append targets ("+=") a second time.
		mutable[module] = struct{}{}
		touched[module] = struct{}{}
	}
	for _, mod := range resolved {
		module := mod.Org + "/" + mod.Name
		baselineDigest := baselineDigests[module+"@"+mod.Version]
		installedDigest := installedDigests[module]
		if installedDigest == "" {
			installedDigest = baselineDigest
		}
		if !artifactDigestsEqual(installedDigest, mod.Digest) {
			mutable[module] = struct{}{}
			touched[module] = struct{}{}
		} else if _, replacement := h.replacementPath(module); !replacement && !h.hasCurrentUnpackedModule(mod) {
			touched[module] = struct{}{}
		}
		if restoring && mod.Source != moduleSourceReplacementTreeV1 {
			replayedPacks[module] = struct{}{}
			// The replay starts from deployment declarations. The live digest
			// does not identify the declarations in that baseline.
			if !artifactDigestsEqual(baselineDigest, mod.Digest) {
				if _, loaded := touched[module]; !loaded {
					nonStrictRequirements[module] = struct{}{}
				}
				touched[module] = struct{}{}
				mutable[module] = struct{}{}
			}
		}
	}
	if refreshReason != "" {
		// Lock/cache identity alone cannot prove that the target contains the
		// selected owner's declarations: history replays over source entries.
		// Reload owners whose old declarations were released from the solve.
		retained := make(map[string]struct{}, len(solverDeps))
		for _, dep := range solverDeps {
			retained[idKey(dep.entry.ID)] = struct{}{}
		}
		for _, dep := range desiredDeps {
			if _, keep := retained[idKey(dep.entry.ID)]; keep {
				continue
			}
			owner := entryModule(dep.entry)
			if _, selected := desiredModules[owner]; selected {
				delete(nonStrictRequirements, owner)
				touched[owner] = struct{}{}
				mutable[owner] = struct{}{}
			}
		}
	}
	controlled, err := h.reconciliationControlledModules(ctx, current, target, transcoder, desiredModules)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}

	var moduleEntries regapi.State
	var combined []regapi.Entry
	unpackPlan := &unpackPlan{}
	defer func() { _ = unpackPlan.cleanup() }()
	// Modules reloaded only to relink requirement targets keep their resident
	// entries.
	requirementTargets := make(map[string]struct{})
	toLoad := touched
	for {
		loaded, loadedPlan, err := h.loadModuleEntries(ctx, filterResolvedModules(resolved, toLoad), target, transcoder)
		if err != nil {
			return regapi.DirectiveResult{}, err
		}
		unpackPlan.staged = append(unpackPlan.staged, loadedPlan.take()...)
		moduleEntries = append(moduleEntries, loaded...)
		combined = make([]regapi.Entry, 0, len(target)+len(moduleEntries))
		for _, entry := range target {
			if module := entryModule(entry); module != "" {
				if _, dependencyOwned := controlled[module]; dependencyOwned {
					if _, desired := desiredModules[module]; !desired {
						continue
					}
					if _, changed := touched[module]; changed && !hasAuthoredPackOperation(replay, replayedPacks, entry) {
						continue
					}
				}
			}
			combined = append(combined, entry)
		}
		resident := residentUnchangedModuleEntries(current, combined, controlled, desiredModules, touched)
		for _, entry := range append(resident, moduleEntries...) {
			if hasAuthoredPackOperation(replay, replayedPacks, entry) {
				continue
			}
			combined = append(combined, entry)
		}
		combined, err = h.replayOwnedDependencyChanges(ctx, combined, effectiveResolution, transcoder)
		if err != nil {
			return regapi.DirectiveResult{}, err
		}
		parameterModules, err := changedDependencyParameterModules(ctx, current, combined, transcoder)
		if err != nil {
			return regapi.DirectiveResult{}, err
		}
		targets, err := changedRequirementTargets(ctx, current, combined, transcoder)
		if err != nil {
			return regapi.DirectiveResult{}, err
		}
		addModuleSet(requirementTargets, targets.entries)
		toLoad = make(map[string]struct{})
		for module := range parameterModules {
			if _, desired := desiredModules[module]; !desired {
				continue
			}
			if _, loaded := touched[module]; loaded {
				if _, nonStrict := nonStrictRequirements[module]; nonStrict {
					delete(nonStrictRequirements, module)
					mutable[module] = struct{}{}
				}
				continue
			}
			toLoad[module] = struct{}{}
			touched[module] = struct{}{}
			mutable[module] = struct{}{}
		}
		for module := range targets.modules {
			if _, desired := desiredModules[module]; !desired {
				continue
			}
			if _, loaded := touched[module]; loaded {
				continue
			}
			toLoad[module] = struct{}{}
			touched[module] = struct{}{}
			nonStrictRequirements[module] = struct{}{}
		}
		if len(toLoad) == 0 {
			break
		}
	}
	if refreshReason == "" {
		recordedRoots := make(map[string]struct{}, len(resolution.Roots)+len(resolution.References))
		for _, root := range resolution.Roots {
			recordedRoots[root.ID] = struct{}{}
		}
		for _, ref := range resolution.References {
			recordedRoots[ref.ID] = struct{}{}
		}
		for i := range combined {
			if combined[i].Kind != regapi.NamespaceDependency || entryModule(combined[i]) == "" {
				continue
			}
			if _, recorded := recordedRoots[combined[i].ID.String()]; recorded {
				combined[i].Registry.Root = true
			}
		}
		// Root application materialization can replace its dependency
		// declarations. Validate the saved root/reference partition only after
		// restoring that artifact, not against old files plus authored replay.
		rootDeps, _, err = h.collectResolutionDependencies(ctx, combined, transcoder, resolution.Roots, resolution.References)
		if err != nil {
			return regapi.DirectiveResult{}, err
		}
		if got := dependencyInputDigest(rootDeps); got != resolution.InputDigest {
			return regapi.DirectiveResult{}, NewStoredResolutionError("stored dependency input digest does not match declarations", map[string]any{
				"stored": resolution.InputDigest, "current": got,
			})
		}
		if err := validateMaterializedDependencies(ctx, combined, resolved, transcoder); err != nil {
			return regapi.DirectiveResult{}, err
		}
	}

	// All restored declarations are now present, including edits newer than
	// their owner's selection. Let the canonical linker read this final state
	// rather than stale declarations from the raw artifact.
	if refreshReason != "" && len(effectiveResolution.Bindings) > 0 {
		// A deployment change may select new artifact defaults. Recompute only
		// modern recorded bindings; older ambiguous history keeps its policy.
		bindings := resolutionBindingIndex(effectiveResolution)
		var authored regapi.ChangeSet
		for _, entry := range combined {
			if _, recorded := bindings[entry.ID.String()]; recorded {
				authored = append(authored, regapi.Operation{Kind: regapi.EntryUpdate, Entry: entry})
			}
		}
		artifacts, plan, err := h.bindingArtifacts(ctx, resolved, moduleEntries, combined, authored, transcoder)
		if err != nil {
			return regapi.DirectiveResult{}, err
		}
		defer func() { _ = plan.cleanup() }()
		authoredEntries, err := authoredDependencyEntries(ctx, artifacts, authored, transcoder)
		if err != nil {
			return regapi.DirectiveResult{}, err
		}
		if err := recordBindings(ctx, effectiveResolution, make(map[string]regapi.DependencyBinding), authoredEntries, transcoder); err != nil {
			return regapi.DirectiveResult{}, err
		}
		effectiveResolution = effectiveResolution.Canonical()
	}
	boundEntries, err := bindingDependencies(ctx, combined, resolutionBindingIndex(effectiveResolution), transcoder)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	strictTouched := make(map[string]struct{}, len(touched))
	for module := range touched {
		if _, nonStrict := nonStrictRequirements[module]; !nonStrict {
			strictTouched[module] = struct{}{}
		}
	}
	pipeline := build.New(
		stages.Override(stages.WithMissingOverrideEntriesIgnored()),
		stages.Disable(),
		stages.Link(stages.WithDependencies(mergeLinkDependencies(boundEntries, combined)), stages.WithStrictRequirementModules(sortedSetKeys(strictTouched))),
		stages.Override(stages.WithMissingOverrideEntriesIgnored()),
	)
	if err := pipeline.Execute(ctx, &combined); err != nil {
		return regapi.DirectiveResult{}, NewDependencyPipelineError(err)
	}

	// Reconciliation owns the whole graph for deletes. Artifacts that replace
	// the deployment baseline or whose live identity or parameters changed are
	// mutable. A module can be reloaded solely to repair its unpacked filesystem
	// cache; relinking that artifact must not turn normalization into registry
	// updates and restart unrelated services during undo/redo.
	additional, err := (operationPlanner{resolver: h.resolver}).plan(target, combined, operationPlanOptions{
		controlledModules:  controlled,
		mutableModules:     mutable,
		requirementTargets: requirementTargets,
	})
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	refreshKeys := moduleRootRefreshedEntries(ctx, transcoder, unpackPlan.staged, current)
	additional = appendModuleRootRefreshes(additional, combined, refreshKeys)
	scoped := make([]regapi.ScopedOperation, 0, len(additional))
	for _, op := range additional {
		scoped = append(scoped, regapi.ScopedOperation{Operation: op, Scope: regapi.ScopeBaseline})
	}
	packEffect, err := h.buildEmbedPackEffect(ctx, resolved, controlled)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	var effects []regapi.Effect
	artifactEffect, err := h.buildArtifactEffect(ctx, resolved, combined)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	filesystemEffect, err := h.buildModuleFilesystemEffect(resolved, controlled, unpackPlan)
	if err != nil {
		return regapi.DirectiveResult{}, err
	}
	if artifactEffect != nil {
		effects = append(effects, artifactEffect)
	}
	if filesystemEffect != nil {
		effects = append(effects, filesystemEffect)
	}
	if packEffect != nil {
		effects = append(effects, packEffect)
	}
	if refreshReason != "" {
		finalDeps, err := h.collectSnapshotDependencies(ctx, combined, transcoder)
		if err != nil {
			return regapi.DirectiveResult{}, err
		}
		if err := validateMaterializedDependencies(ctx, combined, resolved, transcoder); err != nil {
			return regapi.DirectiveResult{}, err
		}
		if dependencyInputDigest(finalDeps) != dependencyInputDigest(snapshotDeps) {
			rootDeps, refDeps, err = foldRootDependencyComponents(finalDeps, nil, false)
			if err != nil {
				return regapi.DirectiveResult{}, err
			}
			bindings := resolutionBindingIndex(effectiveResolution)
			effectiveResolution, err = h.resolutionForSnapshot(ctx, combined, rootDeps, refDeps, resolved, transcoder)
			if err != nil {
				return regapi.DirectiveResult{}, err
			}
			if err := recordBindings(ctx, effectiveResolution, bindings, nil, transcoder); err != nil {
				return regapi.DirectiveResult{}, err
			}
			effectiveResolution = effectiveResolution.Canonical()
		}
	}
	return regapi.DirectiveResult{
		Applied:    true,
		Resolution: effectiveResolution,
		Additional: scoped,
		Effects:    effects,
		Refresh:    moduleRootRefreshIDs(combined, refreshKeys),
	}, nil
}

// replacementZeroVersion labels a replacement tree that declares no version
// and has never been recorded under one. Identity is the tree digest; the
// label only has to be a well-formed release.
const replacementZeroVersion = "0.0.0"

// touchedModuleIdentities returns the resolved modules this operation actually
// affects: those new or version/digest-changed relative to the snapshot, plus the
// module of the dependency entry being changed in this operation. Modules
// already installed at the same version that this operation does not target are
// trusted — they were validated when installed — and are excluded from strict
// requirement enforcement, so a partial update does not re-validate
// dependencies it did not touch.
func touchedModuleIdentities(
	modules []ResolvedModule,
	installedVersions map[string]string,
	installedDigests map[string]string,
	opComponent string,
) []string {
	names := make([]string, 0, len(modules))
	for _, mod := range modules {
		if mod.Org == "" || mod.Name == "" {
			continue
		}
		name := mod.Org + "/" + mod.Name
		version, known := installedVersions[name]
		// Learning a previously unrecorded digest does not change a resident
		// selection. Only a known content identity can prove a digest change.
		digestMatches := mod.Digest == "" || installedDigests[name] == "" || artifactDigestsEqual(installedDigests[name], mod.Digest)
		if !known || version != mod.Version || !digestMatches || name == opComponent {
			names = append(names, name)
		}
	}
	return names
}
func stringSet(values []string) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value != "" {
			out[value] = struct{}{}
		}
	}
	return out
}
func sortedSetKeys(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for value := range values {
		keys = append(keys, value)
	}
	sort.Strings(keys)
	return keys
}
func resolvedModuleSet(modules []ResolvedModule) map[string]struct{} {
	out := make(map[string]struct{}, len(modules))
	for _, mod := range modules {
		if mod.Org == "" || mod.Name == "" {
			continue
		}
		out[mod.Org+"/"+mod.Name] = struct{}{}
	}
	return out
}
func filterResolvedModules(modules []ResolvedModule, keep map[string]struct{}) []ResolvedModule {
	if len(modules) == 0 || len(keep) == 0 {
		return nil
	}
	out := make([]ResolvedModule, 0, len(modules))
	for _, mod := range modules {
		if mod.Org == "" || mod.Name == "" {
			continue
		}
		if _, ok := keep[mod.Org+"/"+mod.Name]; ok {
			out = append(out, mod)
		}
	}
	return out
}
func (h *DependencyHandler) shouldUnpackModules() bool {
	if h.lock == nil {
		return false
	}
	return h.lock.ShouldUnpackModules()
}
func (h *DependencyHandler) moduleUsesDirectoryMode(moduleName string) bool {
	if _, ok := h.replacementPath(moduleName); ok {
		return true
	}
	return h.shouldUnpackModules()
}
func (h *DependencyHandler) operationModules(
	ctx context.Context,
	op regapi.Operation,
	snapshot regapi.State,
	transcoder payload.Transcoder,
) (map[string]struct{}, error) {
	modules := make(map[string]struct{})
	entry, ok := resolveOperationEntry(op, snapshot)
	if !ok || !isRootDependency(entry) {
		return modules, nil
	}
	def, err := decodeDependency(ctx, transcoder, entry)
	if err != nil {
		return nil, err
	}
	if def.Component != "" {
		modules[def.Component] = struct{}{}
	}
	return modules, nil
}
func idKey(id regapi.ID) string {
	if strings.TrimSpace(id.NS) == "" {
		name := strings.TrimSpace(id.Name)
		if strings.Contains(name, ":") {
			parsed := regapi.ParseID(name)
			if parsed.NS != "" || parsed.Name != "" {
				return strings.TrimSpace(parsed.NS) + ":" + strings.TrimSpace(parsed.Name)
			}
		}
	}
	if s := strings.TrimSpace(id.String()); s != "" {
		if strings.HasPrefix(s, ":") && strings.Contains(strings.TrimPrefix(s, ":"), ":") {
			s = strings.TrimPrefix(s, ":")
		}
		parsed := regapi.ParseID(s)
		if parsed.NS != "" || parsed.Name != "" {
			return strings.TrimSpace(parsed.NS) + ":" + strings.TrimSpace(parsed.Name)
		}
	}
	if id.NS != "" || id.Name != "" {
		return strings.TrimSpace(id.NS) + ":" + strings.TrimSpace(id.Name)
	}
	return strings.TrimSpace(id.String())
}
func idsEqual(a, b regapi.ID) bool {
	if idKey(a) == idKey(b) {
		return true
	}
	return strings.TrimSpace(a.String()) == strings.TrimSpace(b.String())
}
func resolveOperationEntry(op regapi.Operation, snapshot regapi.State) (regapi.Entry, bool) {
	if op.Entry.Kind != "" && op.Entry.Data != nil {
		return op.Entry, true
	}
	for _, entry := range snapshot {
		if idsEqual(entry.ID, op.Entry.ID) {
			return entry, true
		}
	}
	return regapi.Entry{}, false
}
func decodeDependency(ctx context.Context, transcoder payload.Transcoder, entry regapi.Entry) (DependencyDefinition, error) {
	def, err := entrypkg.DecodeEntryConfigRaw[DependencyDefinition](ctx, transcoder, entry)
	if err != nil {
		return DependencyDefinition{}, NewDependencyEntryDecodeError(entry.ID.String(), err)
	}
	return *def, nil
}
func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
func withOptionalTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}
func modKey(mod ResolvedModule) string {
	return mod.Org + "/" + mod.Name + "@" + mod.Version
}
func formatResolutionErrors(errs []ResolutionError) string {
	if len(errs) == 0 {
		return ""
	}
	msg := errs[0].String()
	for i := 1; i < len(errs); i++ {
		msg += "; " + errs[i].String()
	}
	return msg
}

// NewClientFromAuth creates a client that reads the selected registry's current
// credential before each request. An empty URL selects the default registry.
func NewClientFromAuth(registryURL string) (*Client, error) {
	projectDir, _ := os.Getwd()
	authCfg := auth.NewConfig(projectDir)
	store := auth.NewStore(authCfg)

	if registryURL == "" {
		registryURL = store.DefaultRegistry()
	}

	client, err := NewClient(Options{
		BaseURL: registryURL,
		TokenSource: func() string {
			// The handler lives for the runtime's lifetime. Login, logout and
			// rotation update this store after the client has been constructed.
			cred, _ := store.Get(registryURL)
			if cred != nil {
				return cred.Token
			}
			return ""
		},
	})
	if err != nil {
		return nil, err
	}
	return client, nil
}

var (
	ErrDependencyHandlerNotConfigured = apierror.New(apierror.Internal, "dependency handler not configured").WithRetryable(apierror.False)
	ErrDependencyTranscoderMissing    = apierror.New(apierror.Internal, "payload transcoder not available").WithRetryable(apierror.False)
	ErrDependencyNoContent            = apierror.New(apierror.NotFound, "no download URL available").WithRetryable(apierror.False)
)

const registryAuthHint = "registry authentication required: start the process with WIPPY_TOKEN set, push a token at runtime via hub.auth.authenticate, or run `wippy auth login`"
