// SPDX-License-Identifier: MPL-2.0

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"github.com/wippyai/runtime/boot/deps/artifact"
	bootauth "github.com/wippyai/runtime/boot/deps/auth"
	"github.com/wippyai/runtime/boot/deps/graph"
	"github.com/wippyai/runtime/boot/deps/hub"
	"github.com/wippyai/runtime/boot/deps/lock"
	appinit "github.com/wippyai/runtime/cmd/internal/app"
	"github.com/wippyai/runtime/cmd/internal/entries"
	"github.com/wippyai/runtime/cmd/internal/hubclient"
	"go.uber.org/zap"
)

// downloadWappViaHubOrLegacy attempts the hub-mediated download first
// (single HTTPS hop to the hub, hub retries into S3); if the hub doesn't
// advertise the endpoint yet (404 / 405) and a presigned S3 URL is
// available, falls back to the legacy direct-to-S3 flow.
func downloadWappViaHubOrLegacy(ctx context.Context, hubClient *hub.Client, info *hub.DownloadInfo, wappPath string) error {
	if info.Digest != "" {
		err := hubClient.DownloadViaHub(ctx, info.Digest, wappPath)
		if err == nil {
			return nil
		}
		if !hub.IsHubEndpointMissing(err) || info.URL == "" {
			return err
		}
	}
	return hubClient.DownloadToFile(ctx, info.URL, wappPath)
}

var installCmd = &cobra.Command{
	Use:   "install [module...]",
	Short: "Install dependencies from lock file",
	Long: `Install dependencies from wippy.lock file

Downloads and installs all modules specified in the lock file.
If the lock file is missing, runs 'wippy init' followed by 'wippy update'.

Modules are installed to the vendor directory specified in the lock file.
Workspace replacements selected from the merged runtime config are validated and skipped by
install because the runtime loads those modules directly from local source.

When module names are provided as arguments, only those modules are processed.
Use with --refresh to re-download modules when cache might be stale:
  wippy install --refresh
  wippy install --refresh acme/ui wippy/relay`,
	RunE: runInstall,
}

func init() {
	rootCmd.AddCommand(installCmd)

	installCmd.Flags().StringP("lock-file", "l", defaultLockFile, "path to lock file")
	installCmd.Flags().Bool("refresh", false, "re-download modules even if already cached")
	installCmd.Flags().Bool("force", false, "alias for --refresh")
	installCmd.Flags().Bool("repair", false, "alias for --refresh")
	installCmd.Flags().String("registry", "", "registry URL (default: from credentials)")
	installCmd.Flags().StringArray("profile", nil, "apply a workspace profile from the merged runtime config (repeatable, applied in order)")
	installCmd.Flags().StringArray("set", nil, "override a merged runtime config value (format: section.path=value, repeatable)")
}

func runInstall(cmd *cobra.Command, args []string) error {
	app, err := appinit.Init(cmd.Context(), verbose, veryVerbose, console, silentLogs, appStartTime)
	if err != nil {
		return NewInitAppError(err)
	}

	logger := app.Logger.Named("install")
	runtimeCfg, err := loadRuntimeConfig(cmd, logger)
	if err != nil {
		return err
	}

	lockPath, _ := cmd.Flags().GetString("lock-file")
	registryURL, _ := cmd.Flags().GetString("registry")
	releaseWorkspace, err := holdWorkspaceForChange(lockPath, "")
	if err != nil {
		return err
	}
	defer releaseWorkspace()

	if _, err := os.Stat(lockPath); os.IsNotExist(err) {
		logger.Info("lock file not found, running init and update")

		if err := runInit(cmd, args); err != nil {
			return NewInitFailedError(err)
		}

		return runUpdate(cmd, args)
	}

	logger.Info("installing dependencies", zap.String("lock_file", lockPath))

	lockObj, err := newConfiguredLock(lockPath, runtimeCfg, logger)
	if err != nil {
		return NewLoadLockFileError(fmt.Errorf("lock file %s: %w", lockPath, err))
	}

	if err := lock.Validate(lockObj); err != nil {
		return NewInvalidLockFileError(fmt.Errorf("lock file %s: %w", lockObj.Path(), err))
	}

	selection := selectInstallModules(lockObj, args, logger)
	modules := selection.modules
	lockDir := filepath.Dir(lockObj.Path())
	vendorPath := lockObj.GetVendorPath()
	vendorDir := lock.ResolveLockPath(lockDir, vendorPath)
	artifactRoot := artifact.ConfiguredRoot(runtimeCfg, filepath.Dir(vendorDir))
	shouldUnpack := lockObj.ShouldUnpackModules()
	if len(args) > 0 && selection.matched == 0 {
		logger.Warn("no matching modules found in lock file", zap.Strings("requested", args))
		return nil
	}
	if len(modules) == 0 {
		if selection.skippedReplaced > 0 {
			logger.Info("all selected modules are local replacements",
				zap.Int("skipped_replaced", selection.skippedReplaced))
		} else {
			logger.Info("no remote modules to install")
		}
		include := requestedModuleSet(args)
		packs, resources, err := installedArtifactInputs(app.Ctx, lockObj, vendorDir, logger, include)
		if err != nil {
			return NewStoreModuleError("artifacts", err)
		}
		if err := materializeArtifacts(app.Ctx, packs, resources, artifactRoot, len(args) == 0); err != nil {
			return NewStoreModuleError("artifacts", err)
		}
		return nil
	}
	if len(args) > 0 {
		logger.Info("installing specific remote modules",
			zap.Int("count", len(modules)),
			zap.Int("skipped_replaced", selection.skippedReplaced))
	} else {
		logger.Info("remote modules to install",
			zap.Int("count", len(modules)),
			zap.Int("skipped_replaced", selection.skippedReplaced))
	}

	// Get auth credentials
	projectDir, _ := os.Getwd()
	authCfg := bootauth.NewConfig(projectDir)
	store := bootauth.NewStore(authCfg)

	if registryURL == "" {
		registryURL = store.DefaultRegistry()
	}

	cred, _ := store.Get(registryURL)
	var token string
	if cred != nil {
		token = cred.Token
	}

	// Create hub client
	hubClient, err := hub.NewClient(hub.Options{
		BaseURL: registryURL,
		Token:   token,
		OnRetry: hubclient.ReportRetry(os.Stderr),
	})
	if err != nil {
		return NewCreateHubClientError(fmt.Errorf("registry %s: %w", registryURL, err))
	}

	refresh := shouldBypassInstallCache(cmd)
	if refresh {
		logger.Info("refresh enabled, bypassing module cache")
	}

	installed := 0
	cached := 0
	type pendingExtraction struct {
		wappPath string
		dirPath  string
		module   string
		digest   string
	}
	var pendingExtractions []pendingExtraction
	var installedModules []lock.Module

	for _, module := range modules {
		modName, err := graph.ParseName(module.Name)
		if err != nil {
			return NewParseModuleNameError(module.Name, fmt.Errorf("invalid format, expected org/module"))
		}

		moduleRef := module.Name
		if module.Version != "" {
			moduleRef = moduleRef + "@" + module.Version
		}

		dirPath := filepath.Join(vendorDir, lock.ModulePath(modName))

		if !refresh {
			resolved := lock.ResolveModuleDir(vendorDir, modName, module.Version)
			if resolved.IsWapp {
				if err := hub.VerifyDownloadedArtifact(resolved.Path, module.Hash, 0); err != nil {
					return NewStoreModuleError(moduleRef, fmt.Errorf("verify cached WAPP: %w", err))
				}
				if shouldUnpack {
					logger.Info("unpacking .wapp to directory", zap.String("module", module.Name))
					pendingExtractions = append(pendingExtractions, pendingExtraction{
						wappPath: resolved.Path,
						dirPath:  dirPath,
						module:   moduleRef,
						digest:   module.Hash,
					})
				}
				cached++
				continue
			}
			if _, err := os.Stat(resolved.Path); err == nil {
				wappPath := filepath.Join(vendorDir, lock.WappPath(modName, module.Version))
				if info, statErr := os.Stat(wappPath); statErr == nil && info.Mode().IsRegular() {
					if err := hub.VerifyDownloadedArtifact(wappPath, module.Hash, 0); err != nil {
						return NewStoreModuleError(moduleRef, fmt.Errorf("verify cached WAPP: %w", err))
					}
					if shouldUnpack {
						logger.Info("refreshing unpacked module from canonical WAPP",
							zap.String("module", module.Name),
							zap.String("version", module.Version))
						pendingExtractions = append(pendingExtractions, pendingExtraction{
							wappPath: wappPath,
							dirPath:  dirPath,
							module:   moduleRef,
							digest:   module.Hash,
						})
					}
					logger.Info("module already installed, skipping download",
						zap.String("module", module.Name),
						zap.String("version", module.Version))
					cached++
					continue
				}
				logger.Info("installed module is missing its canonical WAPP; repairing",
					zap.String("module", module.Name),
					zap.String("version", module.Version))
			}
		}

		logger.Info("downloading module",
			zap.String("module", module.Name),
			zap.String("version", module.Version))

		// Get download URL from hub
		downloadInfo, err := hubClient.GetDownloadURL(app.Ctx, &hub.DownloadParams{
			Org:     modName.Organization,
			Module:  modName.Module,
			Version: module.Version,
		})
		if err != nil {
			return NewDownloadModuleError(moduleRef, err)
		}

		if downloadInfo.URL == "" && downloadInfo.Digest == "" {
			return NewNoContentDownloadedError(moduleRef)
		}

		// Download .wapp file. Prefer the hub-mediated download path
		// (one HTTPS hop to the hub, hub-side retry into S3) — same
		// motivation as publish: a direct-to-S3 GET from a client on a
		// flaky network fails without retry. Fall back to the legacy
		// presigned-URL flow only if the new endpoint is missing on
		// this hub deployment.
		wappPath := filepath.Join(vendorDir, lock.WappPath(modName, module.Version))
		if err := downloadWappViaHubOrLegacy(app.Ctx, hubClient, downloadInfo, wappPath); err != nil {
			return NewDownloadModuleError(moduleRef, err)
		}
		if err := hub.VerifyDownloadedArtifact(wappPath, downloadInfo.Digest, downloadInfo.Size); err != nil {
			_ = os.Remove(wappPath)
			return NewDownloadModuleError(moduleRef, fmt.Errorf("verify downloaded WAPP: %w", err))
		}
		if shouldUnpack {
			digest := module.Hash
			if downloadInfo.Digest != "" {
				digest = downloadInfo.Digest
			}
			pendingExtractions = append(pendingExtractions, pendingExtraction{
				wappPath: wappPath,
				dirPath:  dirPath,
				module:   moduleRef,
				digest:   digest,
			})
		}

		// Update hash from download info if available
		if downloadInfo.Digest != "" && module.Hash != downloadInfo.Digest {
			module.Hash = downloadInfo.Digest
			lockObj.SetModule(module)
		}

		installedModules = append(installedModules, module)
		installed++
	}

	for _, pending := range pendingExtractions {
		if hub.ExtractedModuleCurrent(pending.wappPath, pending.dirPath, pending.digest) {
			continue
		}
		if err := hub.ExtractModuleDir(pending.wappPath, pending.dirPath, pending.digest); err != nil {
			return NewExtractModuleError(pending.module, err)
		}
	}
	include := requestedModuleSet(args)
	artifactPacks, artifactResources, err := installedArtifactInputs(
		app.Ctx, lockObj, vendorDir, logger, include,
	)
	if err != nil {
		return NewStoreModuleError("artifacts", err)
	}
	if err := materializeArtifacts(
		app.Ctx, artifactPacks, artifactResources, artifactRoot, len(args) == 0,
	); err != nil {
		return NewStoreModuleError("artifacts", err)
	}
	for _, module := range installedModules {
		logger.Info("installed module",
			zap.String("module", module.Name),
			zap.String("version", module.Version))
	}

	// Save updated lock file
	if installed > 0 {
		if err := lockObj.Write(); err != nil {
			logger.Warn("failed to update lock file", zap.Error(fmt.Errorf("lock file %s: %w", lockObj.Path(), err)))
		}
	}

	logMsg := "installation complete"
	logFields := []zap.Field{
		zap.Int("installed", installed),
		zap.Int("cached", cached),
		zap.Int("skipped_replaced", selection.skippedReplaced),
		zap.Int("total", len(modules)),
	}
	logger.Info(logMsg, logFields...)
	if !refresh && installed == 0 && cached > 0 {
		logger.Info("all modules were loaded from cache; use --refresh to re-download")
	}

	return nil
}

func installedArtifactPacks(
	lockObj *lock.Lock,
	vendorDir string,
	include map[string]struct{},
) ([]artifact.WAPP, error) {
	if lockObj == nil {
		return nil, nil
	}
	packs := make([]artifact.WAPP, 0, len(lockObj.GetModules()))
	for _, module := range lockObj.GetModules() {
		if len(include) > 0 {
			if _, selected := include[module.Name]; !selected {
				continue
			}
		}
		if _, replaced := lockObj.GetReplacement(module.Name); replaced {
			continue
		}
		name, err := graph.ParseName(module.Name)
		if err != nil {
			return nil, fmt.Errorf("parse module %q: %w", module.Name, err)
		}
		path := filepath.Join(vendorDir, lock.WappPath(name, module.Version))
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf(
				"canonical WAPP for %s@%s is unavailable; run wippy install --refresh: %w",
				module.Name, module.Version, err,
			)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("canonical WAPP for %s@%s is not a regular file", module.Name, module.Version)
		}
		if err := hub.VerifyDownloadedArtifact(path, module.Hash, 0); err != nil {
			return nil, fmt.Errorf("verify canonical WAPP for %s@%s: %w", module.Name, module.Version, err)
		}
		packs = append(packs, artifact.WAPP{
			Path:          path,
			ModuleVersion: module.Version,
		})
	}
	return packs, nil
}

func installedArtifactInputs(
	ctx context.Context,
	lockObj *lock.Lock,
	vendorDir string,
	logger *zap.Logger,
	include map[string]struct{},
) ([]artifact.WAPP, []artifact.Resource, error) {
	packs, err := installedArtifactPacks(lockObj, vendorDir, include)
	if err != nil {
		return nil, nil, err
	}
	if lockObj == nil {
		return packs, nil, nil
	}

	var replacementPaths []lock.ModuleLoadPath
	versions := make(map[string]string)
	for _, module := range lockObj.GetModules() {
		versions[module.Name] = module.Version
	}
	for _, modulePath := range lockObj.GetModuleLoadPaths() {
		if len(include) > 0 {
			if _, selected := include[modulePath.Module]; !selected {
				continue
			}
		}
		if _, replaced := lockObj.GetReplacement(modulePath.Module); replaced {
			replacementPaths = append(replacementPaths, modulePath)
		}
	}
	if len(replacementPaths) == 0 {
		return packs, nil, nil
	}

	loaded, err := entries.LoadEntriesFromModuleLoadPaths(ctx, replacementPaths, logger)
	if err != nil {
		return nil, nil, fmt.Errorf("load replacement artifacts: %w", err)
	}
	roots := make(map[string]string, len(replacementPaths))
	for _, modulePath := range replacementPaths {
		root := modulePath.SourceRoot
		if root == "" {
			root = modulePath.Path
		}
		roots[modulePath.Module] = root
	}
	resources, err := artifact.DirectoryResources(ctx, loaded, roots, versions)
	if err != nil {
		return nil, nil, err
	}
	return packs, resources, nil
}

func requestedModuleSet(requested []string) map[string]struct{} {
	if len(requested) == 0 {
		return nil
	}
	selected := make(map[string]struct{}, len(requested))
	for _, module := range requested {
		selected[module] = struct{}{}
	}
	return selected
}

type installSelection struct {
	modules         []lock.Module
	matched         int
	skippedReplaced int
}

func selectInstallModules(lockObj *lock.Lock, requested []string, logger *zap.Logger) installSelection {
	if logger == nil {
		logger = zap.NewNop()
	}
	if lockObj == nil {
		return installSelection{}
	}

	var requestedSet map[string]bool
	if len(requested) > 0 {
		requestedSet = make(map[string]bool, len(requested))
		for _, name := range requested {
			requestedSet[name] = true
		}
	}

	selection := installSelection{}
	for _, module := range lockObj.GetModules() {
		if requestedSet != nil && !requestedSet[module.Name] {
			continue
		}
		selection.matched++

		if repl, ok := lockObj.GetReplacement(module.Name); ok {
			logger.Info("module is replaced by local source; skipping install",
				zap.String("module", module.Name),
				zap.String("replacement", repl.To))
			selection.skippedReplaced++
			continue
		}

		selection.modules = append(selection.modules, module)
	}

	return selection
}

func shouldBypassInstallCache(cmd *cobra.Command) bool {
	return getBoolFlag(cmd, "refresh") || getBoolFlag(cmd, "force") || getBoolFlag(cmd, "repair")
}

func getBoolFlag(cmd *cobra.Command, name string) bool {
	if cmd == nil {
		return false
	}
	flag := cmd.Flags().Lookup(name)
	if flag == nil {
		return false
	}
	value, err := cmd.Flags().GetBool(name)
	return err == nil && value
}
