// SPDX-License-Identifier: MPL-2.0

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/wippyai/runtime/api/boot"
	ctxapi "github.com/wippyai/runtime/api/context"
	logapi "github.com/wippyai/runtime/api/logs"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/process"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/relay"
	secapi "github.com/wippyai/runtime/api/security"
	embedapi "github.com/wippyai/runtime/api/service/fs/embed"
	hostapi "github.com/wippyai/runtime/api/service/host"
	terminalapi "github.com/wippyai/runtime/api/service/terminal"
	supervisorapi "github.com/wippyai/runtime/api/supervisor"
	bootpkg "github.com/wippyai/runtime/boot"
	"github.com/wippyai/runtime/boot/deps/client"
	appinit "github.com/wippyai/runtime/cmd/internal/app"
	"github.com/wippyai/runtime/cmd/internal/banner"
	"github.com/wippyai/runtime/cmd/internal/bootconfig"
	"github.com/wippyai/runtime/cmd/internal/entries"
	"github.com/wippyai/runtime/cmd/internal/style"
	embedpkg "github.com/wippyai/runtime/service/fs/embed"
	terminalservice "github.com/wippyai/runtime/service/terminal"
	entryutil "github.com/wippyai/runtime/system/entry"
	securitysys "github.com/wippyai/runtime/system/security"
	supervisorpkg "github.com/wippyai/runtime/system/supervisor"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var runCmd = &cobra.Command{
	Use:   "run [command|file.wapp|org/module[@version]]",
	Short: "Start the runtime or execute a command",
	Long: `Start the Wippy runtime environment.

Without arguments, starts the full runtime from wippy.lock.
With a command name, executes the matching process entry.
With a .wapp file, runs directly from the pack file.
With an org/module reference, restores a recorded deployment when wippy.lock is
absent, or bootstraps from hub when no deployment is recorded.
When wippy.lock exists, the reference must match its selected deployment root
and the runtime starts from the locked graph without resolving hub again.

Use 'wippy run list' to see available commands.

Examples:
  wippy run                                 # Start the runtime
  wippy run list                            # List available commands
  wippy run greet                           # Run a named entrypoint
  wippy run -x app:cli                      # Execute specific process
  wippy run snapshot.wapp                   # Run from pack file
  wippy run acme/http                       # Bootstrap latest when no lock exists
  wippy run acme/http@1.2.3                 # Bootstrap a specific version
  wippy run acme/http                       # Restart the established locked deployment`,
	Args:               cobra.ArbitraryArgs,
	DisableFlagParsing: false,
	RunE:               runApp,
}

var listCmd = &cobra.Command{
	Use:   "list",
	Short: "List available commands",
	Long:  `List all process entries that have command metadata defined.`,
	RunE:  runList,
}

var testCmd = &cobra.Command{
	Use:   "test [file.wapp|org/module[@version]] [args...]",
	Short: "Run the test entrypoint",
	Long: `Run the test entrypoint of the local app, a .wapp file, or a hub module.

Only the entry declaring the "test" use case is executed; 'wippy run' never runs it.
Arguments after the optional source are passed to the test entrypoint.

Examples:
  wippy test                                # Run the local app's tests
  wippy test storage                        # Pass "storage" to the test entrypoint
  wippy test acme/http                      # Run a hub module's tests
  wippy test acme/http storage              # Pass "storage" to a hub module's tests`,
	Args:               cobra.ArbitraryArgs,
	DisableFlagParsing: false,
	RunE:               runTest,
}

func init() {
	rootCmd.AddCommand(runCmd)
	rootCmd.AddCommand(testCmd)
	runCmd.AddCommand(listCmd)
	listCmd.Flags().StringArray("profile", nil, "apply a workspace profile from the merged runtime config (repeatable, applied in order)")
	listCmd.Flags().StringArray("set", nil, "override a merged runtime config value (format: section.path=value, repeatable)")
	runCmd.Flags().StringSliceP("override", "o", nil, "Override entry values (format: namespace:entry:field=value)")
	runCmd.Flags().StringP("exec", "x", "", "Execute process and exit (format: namespace:entry)")
	runCmd.Flags().String("host", "", "Terminal host ID for exec (defaults to command metadata, then a single terminal.host)")
	runCmd.Flags().String("registry", "", "Registry URL for hub modules (default: from credentials)")
	runCmd.Flags().StringArray("set", nil, "override a merged runtime config value (format: section.path=value, repeatable)")
	runCmd.Flags().StringArray("profile", nil, "apply a profile from the merged runtime config or packed runtime metadata (repeatable, applied in order)")

	testCmd.Flags().StringSliceP("override", "o", nil, "Override entry values (format: namespace:entry:field=value)")
	testCmd.Flags().String("host", "", "Terminal host ID for exec (defaults to command metadata, then a single terminal.host)")
	testCmd.Flags().String("registry", "", "Registry URL for hub modules (default: from credentials)")
	testCmd.Flags().StringArray("set", nil, "override a merged runtime config value (format: section.path=value, repeatable)")
	testCmd.Flags().StringArray("profile", nil, "apply a profile from the merged runtime config or packed runtime metadata (repeatable, applied in order)")
}

// commandMeta represents the command metadata from entry.Meta
type commandMeta struct {
	// Host selects the terminal host for this command when --host is omitted.
	// It does not change the command's security context.
	Host string `json:"host,omitempty"`
	// Security is the security context the command runs under when launched
	// from the CLI. It lives inside meta.command on purpose: it applies only
	// to the trusted terminal-launcher path, never to ordinary spawns of the
	// same process entry.
	Security *secapi.Config `json:"security"`
	Name     string         `json:"name"`
	Short    string         `json:"short"`
	UseCase  string         `json:"use_case"`
	Main     bool           `json:"main"`
}

// runApp is the primary `wippy run` execution flow.
// It resolves invocation mode (runtime, pack, hub module, exec), bootstraps
// components, loads registry entries, and blocks until shutdown.
func runApp(cmd *cobra.Command, args []string) error {
	return runWithUseCase(cmd, args, defaultUseCase)
}

func runTest(cmd *cobra.Command, args []string) error {
	return runWithUseCase(cmd, args, "test")
}

// commandHost applies the operator's selection equally to source and pack launches.
func commandHost(cmd *cobra.Command) string {
	if cmd == nil {
		return ""
	}
	host, _ := cmd.Flags().GetString("host")
	return host
}

func runWithUseCase(cmd *cobra.Command, args []string, useCase string) (result error) {
	memLimit := initMemoryLimit()

	execSpec := ""
	execHost := commandHost(cmd)
	registryURL := ""
	if cmd != nil {
		execSpec, _ = cmd.Flags().GetString("exec")
		registryURL, _ = cmd.Flags().GetString("registry")
	}

	caller := context.Background()
	if cmd != nil {
		caller = cmd.Context()
	}

	// With an explicit entry, every positional token belongs to that process.
	// Otherwise a leading .wapp file or hub module reference selects the
	// deployment source and the remaining tokens address its entrypoint.
	var source string
	var positional []string
	if execSpec == "" {
		positional = args
		if len(args) > 0 && (strings.HasSuffix(args[0], ".wapp") || isHubModuleRef(args[0])) {
			source, positional = args[0], args[1:]
		}
	}

	if strings.HasSuffix(source, ".wapp") {
		return runFromPackFile(cmd, source, positional, useCase)
	}
	commandName, commandArgs := entrypointArgs(positional, useCase)

	if execSpec != "" || commandName != "" || useCase != defaultUseCase {
		flagsChanged := cmd != nil && (cmd.Flags().Changed("silent") || cmd.Flags().Changed("verbose") || cmd.Flags().Changed("very-verbose") || cmd.Flags().Changed("console"))
		if !flagsChanged {
			silentLogs = true
		}
	}

	banner.Print(silentLogs)

	logger, err := createCommandLogger()
	if err != nil {
		return NewCreateLoggerError(err)
	}
	defer func() {
		_ = logger.Sync()
	}()

	logger.Info("initializing runtime", zap.String("memory_limit", formatBytes(memLimit)))

	// Host configuration locates the deployment before its root pack supplies
	// published defaults. A lockless start reads that deployment from history.
	workspaceCfg, err := loadWorkspaceConfig(cmd, logger)
	if err != nil {
		logger.Error("failed to resolve workspace config", zap.Error(err))
		return err
	}
	var runtimeDefaults boot.Config
	var recorded *registry.Deployment
	_, lockErr := os.Stat(defaultLockFile)
	useLock := lockErr == nil
	if lockErr != nil && !os.IsNotExist(lockErr) {
		return lockErr
	}

	if !useLock {
		runtimeDefaults, recorded, err = loadRecordedDeploymentDefaults(caller, workspaceCfg, source, registryURL, logger)
		if err != nil {
			return err
		}
	}
	if source != "" {
		if useLock {
			if _, err := useLockedHubDeployment(source, defaultLockFile); err != nil {
				return err
			}
		} else if recorded == nil {
			// Bootstrap writes the lock and vendors the packs; the start then
			// continues on the locked path every later start takes.
			if err := downloadHubModule(caller, source, registryURL); err != nil {
				return err
			}
			useLock = true
		}
	}
	if useLock {
		runtimeDefaults, err = loadLockRootRuntimeDefaults(defaultLockFile, workspaceCfg, logger)
		if err != nil {
			logger.Error("failed to load deployment runtime defaults", zap.Error(err))
			return err
		}
	}

	cfg, err := loadRuntimeConfigWithPinnedWorkspace(cmd, logger, runtimeDefaults, workspaceCfg)
	if err != nil {
		logger.Error("failed to resolve runtime config", zap.Error(err))
		return err
	}
	if recorded != nil {
		if err := validateRecordedHistoryConfig(workspaceCfg, cfg); err != nil {
			return err
		}
	}

	parent, err := detachFromCaller(caller)
	if err != nil {
		logger.Error("failed to initialize bootstrap context", zap.Error(err))
		return NewInitializeBootstrapContextError(err)
	}
	parent, cancelRuntime := context.WithCancel(parent)
	defer cancelRuntime()
	ctx, err := bootpkg.NewBootstrapContextWithParent(parent, logger, cfg)
	if err != nil {
		logger.Error("failed to initialize bootstrap context", zap.Error(err))
		return NewInitializeBootstrapContextError(err)
	}
	registryClient := client.NewRegistryClientFromConfig(boot.GetConfig(ctx))
	ctx = appinit.WithRegistryClient(ctx, registryClient)

	logger = logapi.GetLogger(ctx).Named("run")
	logger.Info("infrastructure initialized")
	ctx = entries.WithSourceScan(ctx)
	if err := prepareRunDependencies(ctx, cfg, registryURL, logger.Named("dependencies")); err != nil {
		logger.Error("dependency preparation failed", zap.Error(err))
		return err
	}
	releaseWorkspace, err := holdWorkspaceForRuntime(cfg, logger)
	if err != nil {
		logger.Error("failed to lock workspace", zap.Error(err))
		return err
	}
	defer releaseWorkspace()

	// Create embed registry for fs.embed support with .wapp modules
	embedReg := embedpkg.NewRegistry()
	ctx = embedapi.WithRegistry(ctx, embedReg)
	defer embedReg.Close()

	components, dependencyClient, err := selectedComponentsWithRegistry(registryURL)
	if err != nil {
		return err
	}
	logger.Info("registered components", zap.Int("count", len(components)))

	loader, err := bootpkg.NewLoader(components...)
	if err != nil {
		logger.Error("failed to create loader", zap.Error(err))
		return NewCreateLoaderError(err)
	}

	runtimeShutdown := &runShutdown{}
	var sources *shutdownSources
	defer func() {
		runtimeShutdown.deferCleanup(ctx, &result, loader, logger, silentLogs)
		if sources != nil {
			sources.stop()
		}
	}()

	loadedContext, loadError := loader.Load(ctx)
	if loadedContext != nil {
		ctx = loadedContext
	}
	err = loadError
	if err != nil {
		logger.Error("load failed", zap.Error(err))
		return NewLoadComponentsError(err)
	}
	logger.Info("components loaded successfully")

	sources = setupShutdownSources(ctx)

	err = loader.Start(ctx)
	if err != nil {
		logger.Error("start failed", zap.Error(err))
		return NewStartComponentsError(err)
	}

	if err := entries.LoadFromLockFileWithClient(ctx, logger, dependencyClient); err != nil {
		logger.Error("entry loading failed", zap.Error(err))
		return err
	}

	if !silentLogs {
		logger.Info("runtime ready")
	}

	// Resolve the entrypoint to execute. Bare `wippy run` (default use case, no
	// named entrypoint) boots the app without executing one; any other use case,
	// or an explicit name, selects an entrypoint declaratively by use case.
	if commandName != "" || useCase != defaultUseCase {
		commands, err := collectCommands(ctx)
		if err != nil {
			return err
		}

		entryID, err := selectEntrypoint(commands, commandName, useCase)
		if err != nil {
			return err
		}

		execSpec = entryID
		args = commandArgs
	}

	// Handle exec: launch process and wait for completion
	if execSpec != "" {
		if readiness := bootpkg.GetReadiness(ctx); readiness != nil {
			if err := readiness.Wait(ctx); err != nil {
				return fmt.Errorf("boot readiness failed: %w", err)
			}
		}

		shutdown, err := launchExecUntilShutdown(ctx, sources, logger, execSpec, execHost, args)
		if err != nil {
			return err
		}
		if shutdown {
			return nil
		}
	}

	if err := waitForShutdownOrBootFailure(ctx, sources, logger); err != nil {
		return err
	}
	return ctx.Err()
}

// loadRuntimeConfig resolves the effective runtime configuration for run-like
// commands by merging:
// 1) config file/defaults,
// 2) CLI logger/event-stream overrides,
// 3) explicit -o override fields.
func loadRuntimeConfig(cmd *cobra.Command, logger *zap.Logger) (boot.Config, error) {
	return loadRuntimeConfigWithDefaults(cmd, logger, nil)
}

// loadRuntimeConfigWithDefaults resolves runtime configuration like
// loadRuntimeConfig, but first seeds it with optional runtime defaults.
// Defaults are applied with lower precedence than file and CLI settings.
func loadRuntimeConfigWithDefaults(cmd *cobra.Command, logger *zap.Logger, runtimeDefaults boot.Config) (boot.Config, error) {
	return composeRuntimeConfig(cmd, logger, runtimeDefaults, fullConfigResolution)
}

// loadRuntimeConfigWithPinnedWorkspace keeps local workspace paths selected by
// the first pass. A packed profile may change vars used elsewhere, but it must
// not indirectly redirect a workspace replacement after that replacement has
// already selected the pack providing the profile.
func loadRuntimeConfigWithPinnedWorkspace(cmd *cobra.Command, logger *zap.Logger, runtimeDefaults, workspaceCfg boot.Config) (boot.Config, error) {
	resolution := fullConfigResolution
	resolution.resolveVariables = func(cfg boot.Config) (boot.Config, error) {
		if workspaceCfg != nil {
			workspace := workspaceCfg.Sub("workspace")
			values := make(map[string]any)
			for _, key := range workspace.Keys() {
				if value, ok := workspace.Get(key); ok {
					values[key] = value
				}
			}
			if len(values) > 0 {
				cfg = bootconfig.Merge(cfg, boot.NewConfig(boot.WithSection("workspace", values)))
			}
		}
		return bootconfig.ResolveVariables(cfg)
	}
	return composeRuntimeConfig(cmd, logger, runtimeDefaults, resolution)
}

// loadWorkspaceConfig resolves the local runtime config layers — config files,
// native defaults and overrides, locally defined profiles, --set — without any
// pack defaults. It exists to locate the deployment root before the root pack
// is read. Its resolved workspace section is pinned in the full config: packs
// cannot directly publish machine-local sections, and packed profile variables
// must not indirectly redirect a locally selected source. Only the workspace
// section is variable-resolved; other sections may reference variables that
// the pack defines.
func loadWorkspaceConfig(cmd *cobra.Command, logger *zap.Logger) (boot.Config, error) {
	return composeRuntimeConfig(cmd, logger, nil, workspaceConfigResolution)
}

// configResolution selects how composeRuntimeConfig applies the selected
// profiles and which sections it resolves variables in.
type configResolution struct {
	applyProfiles    func(boot.Config, []string) (boot.Config, error)
	resolveVariables func(boot.Config) (boot.Config, error)
}

var fullConfigResolution = configResolution{
	applyProfiles:    bootconfig.ApplyProfiles,
	resolveVariables: bootconfig.ResolveVariables,
}

var workspaceConfigResolution = configResolution{
	applyProfiles: func(cfg boot.Config, names []string) (boot.Config, error) {
		applied, _, err := bootconfig.ApplyDefinedProfiles(cfg, names)
		return applied, err
	},
	resolveVariables: func(cfg boot.Config) (boot.Config, error) {
		return bootconfig.ResolveVariablesIn(cfg, "workspace")
	},
}

// composeRuntimeConfig is the one layering order of runtime configuration:
// runtime defaults < config files < native defaults, then selected profiles,
// CLI logging flags, --set, -o overrides, native deployment overrides, and
// variable resolution.
func composeRuntimeConfig(cmd *cobra.Command, logger *zap.Logger, runtimeDefaults boot.Config, resolution configResolution) (boot.Config, error) {
	cfg, err := loadBootConfig()
	if err != nil {
		return nil, err
	}

	if cfg == nil {
		cfg = createDefaultConfig()
	}

	if runtimeDefaults != nil {
		cfg = bootconfig.Merge(runtimeDefaults, cfg)
	}

	cfg = bootconfig.Merge(nativeBootDefaults(), cfg)
	cfg, err = resolution.applyProfiles(cfg, selectedProfiles(cmd))
	if err != nil {
		return nil, err
	}

	cfg = applyCLIOverrides(cfg)

	if cmd != nil {
		if sets, _ := cmd.Flags().GetStringArray("set"); len(sets) > 0 {
			cfg, err = applySetOverrides(cfg, sets)
			if err != nil {
				return nil, err
			}
		}

		if overrides, _ := cmd.Flags().GetStringSlice("override"); len(overrides) > 0 {
			cfg, err = applyOverrideFlags(cfg, overrides, logger)
			if err != nil {
				return nil, err
			}
		}
	}

	return resolution.resolveVariables(applyNativeDeploymentConfig(cfg))
}

func selectedProfiles(cmd *cobra.Command) []string {
	if cmd == nil || cmd.Flags().Lookup("profile") == nil {
		return nil
	}
	profiles, _ := cmd.Flags().GetStringArray("profile")
	return profiles
}

func applyRuntimeProfilesAndVariables(cfg boot.Config, profiles []string) (boot.Config, error) {
	profiled, err := bootconfig.ApplyProfiles(cfg, profiles)
	if err != nil {
		return nil, err
	}
	return bootconfig.ResolveVariables(profiled)
}

// isProcessKind returns true if the entry kind is a process type (lua or wasm).
func isProcessKind(kind registry.Kind) bool {
	return strings.HasPrefix(kind, "process.")
}

// extractCommandMeta decodes command metadata from entry.Meta. Decoding the
// complete typed structure keeps command discovery and launch on the same
// schema, including nested actor metadata.
func extractCommandMeta(meta map[string]any) (*commandMeta, error) {
	if meta == nil {
		return nil, nil
	}

	cmdData, ok := meta["command"]
	if !ok {
		return nil, nil
	}

	encoded, err := json.Marshal(cmdData)
	if err != nil {
		return nil, fmt.Errorf("encode command metadata: %w", err)
	}
	var commandFields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &commandFields); err != nil {
		return nil, fmt.Errorf("decode command metadata fields: %w", err)
	}
	var command commandMeta
	if err := json.Unmarshal(encoded, &command); err != nil {
		return nil, fmt.Errorf("decode command metadata: %w", err)
	}
	if command.Name == "" {
		if _, declared := commandFields["host"]; declared {
			return nil, fmt.Errorf("decode command metadata: host requires a command name")
		}
		if _, declared := commandFields["security"]; declared {
			return nil, fmt.Errorf("decode command metadata: security requires a command name")
		}
		return nil, nil
	}
	if command.UseCase == "" {
		command.UseCase = defaultUseCase
	}
	if _, declared := commandFields["host"]; declared {
		namespace, name, err := parseExecSpec(command.Host)
		if err != nil || command.Host != namespace+":"+name || strings.ContainsAny(command.Host, " \t\r\n") {
			return nil, fmt.Errorf("decode command metadata: host must be a namespace:name identifier")
		}
	}

	if securityData, declared := commandFields["security"]; declared {
		if bytes.Equal(bytes.TrimSpace(securityData), []byte("null")) {
			return nil, fmt.Errorf("decode command metadata: security must be an object")
		}

		var config secapi.Config
		decoder := json.NewDecoder(bytes.NewReader(securityData))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&config); err != nil {
			return nil, fmt.Errorf("decode command security metadata: %w", err)
		}
		if err := validateCommandSecurityConfig(&config); err != nil {
			return nil, fmt.Errorf("decode command security metadata: %w", err)
		}
		command.Security = &config
	}

	return &command, nil
}

func validateCommandSecurityConfig(config *secapi.Config) error {
	if config == nil {
		return fmt.Errorf("security configuration is nil")
	}
	if config.Actor.ID == "" && len(config.Actor.Meta) == 0 && len(config.PolicyGroups) == 0 && len(config.Policies) == 0 {
		return fmt.Errorf("security configuration is empty")
	}
	for _, groupID := range config.PolicyGroups {
		if groupID.NS == "" && groupID.Name == "" {
			return fmt.Errorf("security policy group reference is empty")
		}
	}
	for _, policyID := range config.Policies {
		if policyID.NS == "" && policyID.Name == "" {
			return fmt.Errorf("security policy reference is empty")
		}
	}
	return nil
}

// runList prints all command-enabled process entries from resolved lock modules.
func runList(cmd *cobra.Command, _ []string) error {
	silentLogs = true

	app, err := appinit.Init(cmd.Context(), verbose, veryVerbose, console, silentLogs, appStartTime)
	if err != nil {
		return NewInitAppError(err)
	}
	runtimeCfg, err := loadRuntimeConfig(cmd, app.Logger)
	if err != nil {
		return err
	}
	boot.WithConfig(app.Ctx, runtimeCfg)

	lockPath, lockObj, err := loadValidatedLock(".", defaultLockFile, runtimeCfg, app.Logger)
	if err != nil {
		return err
	}

	var commands []struct {
		Name    string
		Short   string
		UseCase string
		EntryID string
	}

	allEntries, err := ensureModulesAndLoadEntries(app.Ctx, lockPath, lockObj, app.Logger.Named("list"), false)
	if err != nil {
		return err
	}

	for _, e := range allEntries {
		if !isProcessKind(e.Kind) {
			continue
		}

		cmdMeta, err := extractCommandMeta(e.Meta)
		if err != nil {
			return fmt.Errorf("decode command metadata for %s: %w", e.ID.String(), err)
		}
		if cmdMeta == nil {
			continue
		}

		commands = append(commands, struct {
			Name    string
			Short   string
			UseCase string
			EntryID string
		}{
			Name:    cmdMeta.Name,
			Short:   cmdMeta.Short,
			UseCase: cmdMeta.UseCase,
			EntryID: e.ID.String(),
		})
	}

	if len(commands) == 0 {
		fmt.Println("No commands found.")
		fmt.Println("\nTo define a command, add 'command' to entry meta:")
		fmt.Println("  meta:")
		fmt.Println("    command:")
		fmt.Println("      name: greet")
		fmt.Println("      short: Greet the user")
		return nil
	}

	titleStyle := style.New().Bold(true).Foreground(12)
	nameStyle := style.New().Bold(true).Foreground(10)
	dimStyle := style.New().Foreground(8)

	fmt.Println(titleStyle.Render("Available commands:"))
	fmt.Println()

	for _, c := range commands {
		fmt.Printf("  %s", nameStyle.Render(c.Name))
		if c.Short != "" {
			fmt.Printf("  %s", c.Short)
		}
		if c.UseCase != defaultUseCase {
			fmt.Printf("  %s", dimStyle.Render(fmt.Sprintf("[wippy %s]", commandForUseCase(c.UseCase))))
		}
		fmt.Printf("  %s\n", dimStyle.Render("("+c.EntryID+")"))
	}

	fmt.Println()
	fmt.Println(dimStyle.Render("Run with: wippy run <command>"))

	return nil
}

// loadBootConfig reads config from file, applies defaults, and injects boot
// metadata (config path + directory) into the effective config.
func loadBootConfig() (boot.Config, error) {
	cfgPaths := runtimeConfigPaths()
	configPathsAbs := make([]string, len(cfgPaths))
	for i, path := range cfgPaths {
		absolute, err := filepath.Abs(path)
		if err != nil {
			absolute = path
		}
		configPathsAbs[i] = absolute
	}
	cfgPathAbs := configPathsAbs[0]
	configMeta := boot.NewConfig(boot.WithSection("boot", map[string]any{
		"config_path":  cfgPathAbs,
		"config_paths": configPathsAbs,
		"config_dir":   filepath.Dir(cfgPathAbs),
	}))

	cfg, err := loadRuntimeConfigFiles()
	if err != nil {
		return nil, err
	}

	defaults := createDefaultConfig()
	if cfg == nil {
		return bootconfig.Merge(defaults, configMeta), nil
	}

	return bootconfig.Merge(bootconfig.Merge(defaults, cfg), configMeta), nil
}

func loadRuntimeConfigFiles() (boot.Config, error) {
	if nativeOptions != nil && len(configFiles) == 0 {
		return nil, nil
	}
	if len(configFiles) == 0 {
		return bootconfig.Load(defaultConfigFile)
	}
	return bootconfig.LoadFiles(configFiles)
}

// createDefaultConfig returns the baseline config implied by global CLI flags.
func createDefaultConfig() boot.Config {
	var opts []boot.ConfigOption

	if profiler {
		opts = append(opts, boot.WithSection("profiler", map[string]any{
			"enabled": true,
			"address": "localhost:6060",
		}))
	}

	return boot.NewConfig(opts...)
}

// applyCLIOverrides converts global runtime flags into boot config overrides.
func applyCLIOverrides(cfg boot.Config) boot.Config {
	var opts []boot.ConfigOption

	if verbose || veryVerbose || console {
		loggerCfg := map[string]any{}

		if verbose || veryVerbose {
			loggerCfg["mode"] = "development"
			loggerCfg["level"] = "debug"
		}

		if console {
			loggerCfg["encoding"] = "console"
		}

		if len(loggerCfg) > 0 {
			opts = append(opts, boot.WithSection("logger", loggerCfg))
		}
	}

	logmanagerCfg := map[string]any{}
	if verbose || veryVerbose {
		logmanagerCfg["min_level"] = int(zapcore.DebugLevel)
	} else {
		logmanagerCfg["min_level"] = int(zapcore.InfoLevel)
	}

	if eventStreams {
		logmanagerCfg["stream_to_events"] = true
	}

	opts = append(opts, boot.WithSection("logmanager", logmanagerCfg))

	return bootconfig.Merge(cfg, boot.NewConfig(opts...))
}

// applySetOverrides merges --set section.path=value pairs into the boot config,
// taking precedence over the config file. The first path segment is the section;
// the remainder is the dotted leaf key, matching how the YAML is flattened — so
// `--set cluster.enabled=true` overrides only that leaf and preserves the rest of
// the cluster section. Values are coerced via coerceSetValue.
func applySetOverrides(cfg boot.Config, sets []string) (boot.Config, error) {
	sections := make(map[string]map[string]any)
	for _, s := range sets {
		key, val, ok := strings.Cut(s, "=")
		if !ok {
			return nil, fmt.Errorf("invalid --set %q: expected section.path=value", s)
		}
		key = strings.TrimSpace(key)
		dot := strings.IndexByte(key, '.')
		if dot <= 0 || dot == len(key)-1 {
			return nil, fmt.Errorf("invalid --set %q: key must be section.path (e.g. cluster.enabled)", s)
		}
		section, sub := key[:dot], key[dot+1:]
		if sections[section] == nil {
			sections[section] = make(map[string]any)
		}
		sections[section][sub] = coerceSetValue(val)
	}

	opts := make([]boot.ConfigOption, 0, len(sections))
	for name, vals := range sections {
		opts = append(opts, boot.WithSection(name, vals))
	}
	return bootconfig.Merge(cfg, boot.NewConfig(opts...)), nil
}

// coerceSetValue converts a --set string to the type config consumers expect:
// `true`/`false` to bool, integers to int, decimals to float64; everything else
// (durations like "5s", addresses, names) stays a string.
func coerceSetValue(s string) any {
	switch s {
	case "true":
		return true
	case "false":
		return false
	}
	if i, err := strconv.Atoi(s); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f
	}
	return s
}

// applyOverrideFlags parses repeated `-o namespace:entry:field=value` flags and
// stores them under config.override.
func applyOverrideFlags(cfg boot.Config, overrides []string, logger *zap.Logger) (boot.Config, error) {
	overrideMap := make(map[string]any)

	// Keep CLI declarations separate so alias resolution retains layer precedence.

	for _, override := range overrides {
		namespace, entry, field, value, err := parseOverride(override)
		if err != nil {
			return nil, NewInvalidOverrideError(override, err)
		}

		key := fmt.Sprintf("%s:%s:%s", namespace, entry, field)
		parsedValue := parseOverrideValue(value)
		overrideMap[key] = parsedValue

		if logger != nil {
			logger.Debug("applying override",
				zap.String("key", key),
				zap.Any("value", parsedValue))
		}
	}

	opts := []boot.ConfigOption{
		boot.WithSection("override", overrideMap),
	}

	if cfg != nil {
		return bootconfig.Merge(cfg, boot.NewConfig(opts...)), nil
	}

	return boot.NewConfig(opts...), nil
}

func parseOverrideValue(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw
	}

	switch strings.ToLower(trimmed) {
	case "true":
		return true
	case "false":
		return false
	}

	if i, err := strconv.ParseInt(trimmed, 10, 0); err == nil && strconv.FormatInt(i, 10) == trimmed {
		return int(i)
	}

	if strings.ContainsAny(trimmed, ".eE") {
		if f, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return f
		}
	}

	return raw
}

// parseOverride parses `namespace:entry:field=value`.
func parseOverride(input string) (namespace, entry, field, value string, err error) {
	eqIdx := strings.Index(input, "=")
	if eqIdx == -1 {
		return "", "", "", "", NewMissingSeparatorError("=", "namespace:entry:field=value")
	}

	keyPart := input[:eqIdx]
	value = input[eqIdx+1:]

	firstColonIdx := strings.Index(keyPart, ":")
	if firstColonIdx == -1 {
		return "", "", "", "", NewMissingSeparatorError(":", "namespace:entry:field=value")
	}

	namespace = strings.TrimSpace(keyPart[:firstColonIdx])
	remainder := keyPart[firstColonIdx+1:]

	if namespace == "" {
		return "", "", "", "", NewEmptyFieldError("namespace")
	}

	secondColonIdx := strings.Index(remainder, ":")
	if secondColonIdx == -1 {
		return "", "", "", "", NewMissingSeparatorError(":", "namespace:entry:field=value")
	}

	entry = strings.TrimSpace(remainder[:secondColonIdx])
	field = strings.TrimSpace(remainder[secondColonIdx+1:])

	if entry == "" {
		return "", "", "", "", NewEmptyFieldError("entry name")
	}

	if field == "" {
		return "", "", "", "", NewEmptyFieldError("field")
	}

	return namespace, entry, field, value, nil
}

// parseExecSpec parses `namespace:entry`.
func parseExecSpec(spec string) (namespace, entry string, err error) {
	colonIdx := strings.Index(spec, ":")
	if colonIdx == -1 {
		return "", "", NewMissingSeparatorError(":", "namespace:entry")
	}

	namespace = strings.TrimSpace(spec[:colonIdx])
	entry = strings.TrimSpace(spec[colonIdx+1:])

	if namespace == "" {
		return "", "", NewEmptyFieldError("namespace")
	}

	if entry == "" {
		return "", "", NewEmptyFieldError("entry name")
	}

	return namespace, entry, nil
}

// findTerminalHost resolves terminal host automatically when --host is omitted.
func findTerminalHost(ctx context.Context) (string, error) {
	reg := registry.GetRegistry(ctx)
	if reg == nil {
		return "", ErrRegistryNotFound
	}

	allEntries, err := reg.GetAllEntries()
	if err != nil {
		return "", NewQueryTerminalHostsError(err)
	}

	var hosts []string
	for _, e := range allEntries {
		if e.Kind == terminalapi.Host {
			hosts = append(hosts, e.ID.String())
		}
	}

	if len(hosts) == 0 {
		return "", NewNoTerminalHostError()
	}
	if len(hosts) > 1 {
		return "", NewMultipleTerminalHostsError(hosts)
	}
	return hosts[0], nil
}

// launchExecProcess starts a process from exec spec and forwards CLI args
// as string payloads.
func launchExecProcess(ctx context.Context, logger *zap.Logger, execSpec, hostID string, args []string) error {
	namespace, entry, err := parseExecSpec(execSpec)
	if err != nil {
		return NewInvalidExecSpecError(err)
	}
	source := registry.NewID(namespace, entry)

	command, err := loadCommandMeta(ctx, source)
	if err != nil {
		return NewLoadCommandMetaError(source.String(), err)
	}

	securityPairs, err := resolveCommandSecurity(ctx, command)
	if err != nil {
		return NewResolveCommandSecurityError(source.String(), err)
	}

	hostID, err = resolveCommandHost(ctx, command, hostID)
	if err != nil {
		return err
	}

	if err := waitForHostRunning(ctx, hostID); err != nil {
		return err
	}
	if err := waitForAutoStartHosts(ctx); err != nil {
		return err
	}

	var input payload.Payloads
	for _, arg := range args {
		input = append(input, payload.NewString(arg))
	}

	// A command entry may declare its own security context (actor + policy
	// scope). The CLI launcher is the trust anchor for terminal commands —
	// the operator started this command on their own deployment — so the
	// launcher resolves the declared context and attaches it to the start
	// context. Without it a command under strict security mode executes with
	// an incomplete context and every check denies.
	result, err := waitForExecResult(ctx, &process.ExecCmd{
		HostID:  hostID,
		Source:  source,
		Input:   input,
		Context: securityPairs,
	})
	if err != nil {
		return fmt.Errorf("execute %s: %w", source.String(), err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// The terminal host also performs this transition from its lifecycle hook,
	// but the CLI owns the awaited ExecResult and must bridge it to the shell
	// even if a host implementation does not emit its own shutdown signal.
	exitCode := terminalservice.ExitCode(result)
	supervisorapi.TriggerShutdownIfIdle(ctx, exitCode)
	logger.Debug("exec process completed",
		zap.String("host", hostID),
		zap.String("source", source.String()),
		zap.Strings("args", args),
		zap.Int("exit_code", exitCode))

	return nil
}

// launchExecUntilShutdown keeps the runtime's shutdown signal observable while
// a command process is running. Cancellation is followed by normal loader
// shutdown, which drains the command host and stops services in order.
func launchExecUntilShutdown(ctx context.Context, sources *shutdownSources, logger *zap.Logger, execSpec, hostID string, args []string) (bool, error) {
	execCtx, stopExecSignals := newExecSignalContext(ctx)
	defer stopExecSignals()

	done := make(chan error, 1)
	go func() { done <- launchExecProcess(execCtx, logger, execSpec, hostID, args) }()

	select {
	case execErr := <-done:
		interrupted := execWasInterrupted(execCtx, ctx, execErr)
		if execErr != nil && !interrupted {
			logger.Error("exec launch failed", zap.Error(execErr))
			return false, execErr
		}
		if interrupted {
			logger.Info("exec interrupted", zap.String("signal", "SIGINT"))
		}
		return false, nil
	case sig := <-sources.signals:
		stopExecSignals()
		execErr := <-done
		_ = execErr // Shutdown has already won; join the canceled launch.
		startShutdown(ctx, sources, logger, shutdownCause{kind: causeSignal, signal: sig}, nil)
		return true, nil
	case <-sources.requests:
		stopExecSignals()
		execErr := <-done
		_ = execErr // Shutdown has already won; join the canceled launch.
		startShutdown(ctx, sources, logger, shutdownCause{kind: causeRequest}, nil)
		return true, nil
	case <-callerCancellation(ctx):
		stopExecSignals()
		execErr := <-done
		_ = execErr // Shutdown has already won; join the canceled launch.
		startShutdown(ctx, sources, logger, shutdownCause{kind: causeCallerCancellation}, nil)
		return true, nil
	}
}

// loadCommandMeta decodes meta.command from the command entry. Host and
// security selection share this single decode.
func loadCommandMeta(ctx context.Context, source registry.ID) (*commandMeta, error) {
	reg := registry.GetRegistry(ctx)
	if reg == nil {
		return nil, ErrRegistryNotFound
	}
	entry, err := reg.GetEntry(source)
	if err != nil {
		return nil, NewGetCommandEntryError(source.String(), err)
	}
	return extractCommandMeta(entry.Meta)
}

// resolveCommandHost orders host selection: an explicit --host, then the host
// declared in meta.command, then automatic discovery. Host selection supplies
// no actor or permission grants.
func resolveCommandHost(ctx context.Context, command *commandMeta, hostID string) (string, error) {
	if hostID != "" {
		return hostID, nil
	}
	if command == nil || command.Host == "" {
		return findTerminalHost(ctx)
	}

	reg := registry.GetRegistry(ctx)
	if reg == nil {
		return "", ErrRegistryNotFound
	}
	// extractCommandMeta accepts a declared host only when it round-trips as
	// namespace:name, so the spec parses here.
	namespace, name, _ := parseExecSpec(command.Host)
	host, err := reg.GetEntry(registry.NewID(namespace, name))
	if err != nil {
		return "", NewGetDeclaredCommandHostError(command.Host, err)
	}
	if host.Kind != terminalapi.Host {
		return "", NewDeclaredCommandHostKindError(command.Host)
	}
	return command.Host, nil
}

// resolveCommandSecurity resolves meta.command.security into context pairs for
// the process start. Commands without a security block resolve to no pairs,
// preserving the caller context. A declared but invalid security block fails
// closed while the metadata decodes, before the process starts.
func resolveCommandSecurity(ctx context.Context, command *commandMeta) ([]ctxapi.Pair, error) {
	if command == nil || command.Security == nil {
		return nil, nil
	}

	return securitysys.ResolveConfigPairs(ctx, command.Security)
}

// waitForHostRunning waits until host is both running in supervisor state and
// discoverable in relay node routing.
func waitForHostRunning(ctx context.Context, hostID string) error {
	sup, ok := supervisorapi.GetSupervisor(ctx).(*supervisorpkg.Supervisor)
	if !ok || sup == nil {
		return fmt.Errorf("supervisor not available")
	}

	node := relay.GetNode(ctx)

	const (
		pollInterval = 10 * time.Millisecond
		timeout      = 5 * time.Second
	)

	deadline := time.Now().Add(timeout)
	for {
		state, err := sup.GetState(hostID)
		supervisorReady := err == nil && state.Status == supervisorapi.StatusRunning

		nodeReady := node == nil
		if node != nil {
			_, nodeReady = node.GetHost(hostID)
		}

		if supervisorReady && nodeReady {
			return nil
		}

		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("host %s not found in supervisor: %w", hostID, err)
			}
			if !nodeReady {
				return fmt.Errorf("timeout waiting for host %s to register in node", hostID)
			}
			return fmt.Errorf("timeout waiting for host %s to start (status: %s)", hostID, state.Status)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// waitForAutoStartHosts waits until each process host that starts with the
// runtime is running. The supervisor starts these hosts at the same time as
// the command host, and the command can spawn processes on them at once.
func waitForAutoStartHosts(ctx context.Context) error {
	reg := registry.GetRegistry(ctx)
	if reg == nil {
		return ErrRegistryNotFound
	}
	all, err := reg.GetAllEntries()
	if err != nil {
		return fmt.Errorf("list auto_start hosts: %w", err)
	}
	for _, entry := range all {
		if entry.Kind != hostapi.Host {
			continue
		}
		cfg, err := entryutil.DecodeEntryConfigFromContext[hostapi.EntryConfig](ctx, entry)
		if err != nil || !cfg.Lifecycle.AutoStart {
			continue
		}
		if err := waitForHostRunning(ctx, entry.ID.String()); err != nil {
			return err
		}
	}
	return nil
}

// setupShutdownSources wires OS termination signals and the supervisor's
// programmatic shutdown requests into separate channels. A hangup from a
// closed terminal stops the run as gracefully as an interrupt or SIGTERM, so
// services stop the processes they started instead of leaving them running.
func setupShutdownSources(ctx context.Context) *shutdownSources {
	sources := &shutdownSources{
		signals:   make(chan os.Signal, 1),
		requests:  make(chan struct{}, 1),
		forceExit: func() { os.Exit(1) },
	}
	signal.Notify(sources.signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	supervisorapi.SetShutdownRequestChannel(ctx, sources.requests)
	return sources
}

// waitForShutdown blocks until the graceful shutdown starts, which the first of
// an OS signal, a shutdown request or the caller's cancellation does. onFirstSignal
// runs when that first trigger is an OS signal.
func waitForShutdown(ctx context.Context, sources *shutdownSources, logger *zap.Logger, onFirstSignal func()) {
	var cause shutdownCause
	select {
	case <-ctx.Done():
		return
	case <-callerCancellation(ctx):
		cause = shutdownCause{kind: causeCallerCancellation}
	case <-sources.requests:
		cause = shutdownCause{kind: causeRequest}
	case sig := <-sources.signals:
		cause = shutdownCause{kind: causeSignal, signal: sig}
	}
	startShutdown(ctx, sources, logger, cause, onFirstSignal)
}
