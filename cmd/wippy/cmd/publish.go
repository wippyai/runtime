// SPDX-License-Identifier: MPL-2.0

package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/Masterminds/semver/v3"
	"github.com/spf13/cobra"
	"github.com/wippyai/runtime/api/attrs"
	"github.com/wippyai/runtime/api/boot"
	"github.com/wippyai/runtime/api/version"
	"github.com/wippyai/runtime/boot/build"
	"github.com/wippyai/runtime/boot/build/stages"
	bootauth "github.com/wippyai/runtime/boot/deps/auth"
	"github.com/wippyai/runtime/boot/deps/config"
	"github.com/wippyai/runtime/boot/deps/hub"
	appinit "github.com/wippyai/runtime/cmd/internal/app"
	"github.com/wippyai/runtime/cmd/internal/entries"
	"github.com/wippyai/runtime/cmd/internal/style"
	"github.com/wippyai/wapp"
)

var publishCmd = &cobra.Command{
	Use:   "publish",
	Short: "Publish module to the hub",
	Long: `Publish a module to the wippy hub.

Reads configuration from wippy.yaml in the current directory,
packs the module, and uploads it to the hub. With --wapp it uploads an
existing pack byte for byte, so the Hub records the digest a lock file
already pins for that pack.

Version can be provided via --version flag, wippy.yaml, or
selected interactively by bumping the latest published version.

Examples:
  wippy publish                       # Auto-bump from latest version
  wippy publish --version 1.2.0       # Publish specific version
  wippy publish --dry-run             # Pack only, don't upload
  wippy publish --wapp tools.wapp     # Upload an existing pack unchanged
  wippy publish --label latest        # Publish as mutable label`,
	RunE: runPublish,
}

func init() {
	rootCmd.AddCommand(publishCmd)

	publishCmd.Flags().String("version", "", "version to publish (overrides wippy.yaml)")
	publishCmd.Flags().Bool("dry-run", false, "pack only, don't upload")
	publishCmd.Flags().String("label", "", "publish as mutable label instead of version")
	publishCmd.Flags().String("release-notes", "", "release notes text")
	publishCmd.Flags().Bool("protected", false, "mark version as protected")
	publishCmd.Flags().String("config", ".", "path to directory containing wippy.yaml")
	publishCmd.Flags().String("registry", "", "registry URL (default: from credentials)")
	publishCmd.Flags().StringSlice("embed", nil, "embed fs.directory entries by id or name (default: none)")
	publishCmd.Flags().Bool("create", false, "create the module on the registry if it does not yet exist")
	publishCmd.Flags().String("module-visibility", "private", "visibility for newly created modules (--create only): public or private")
	publishCmd.Flags().String("module-type", "", "module type: library, application, agent or plugin (overrides `type:` in wippy.yaml)")
	publishCmd.Flags().String("module-display-name", "", "display name for newly created modules (--create only)")
	publishCmd.Flags().String("wapp", "", "upload this existing .wapp byte for byte instead of packing the source; its metadata supplies the version")
}

func runPublish(cmd *cobra.Command, _ []string) error {
	silentLogs = true

	configDir, _ := cmd.Flags().GetString("config")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	versionFlag, _ := cmd.Flags().GetString("version")
	label, _ := cmd.Flags().GetString("label")
	releaseNotes, _ := cmd.Flags().GetString("release-notes")
	protected, _ := cmd.Flags().GetBool("protected")
	registryURL, _ := cmd.Flags().GetString("registry")
	embedFlag, _ := cmd.Flags().GetStringSlice("embed")
	embedChanged := cmd.Flags().Changed("embed")
	createIfMissing, _ := cmd.Flags().GetBool("create")
	moduleVisibility, _ := cmd.Flags().GetString("module-visibility")
	moduleType, _ := cmd.Flags().GetString("module-type")
	moduleDisplayName, _ := cmd.Flags().GetString("module-display-name")
	wappPath, _ := cmd.Flags().GetString("wapp")

	if wappPath != "" && label != "" {
		return NewPublishConfigError(fmt.Errorf("--wapp publishes an exact version and cannot be combined with --label"))
	}
	if wappPath != "" && embedChanged {
		return NewPublishConfigError(fmt.Errorf("--wapp publishes the pack as built and cannot be combined with --embed"))
	}

	cfg, err := config.Load(configDir)
	if err != nil {
		return NewPublishConfigError(err)
	}

	if versionFlag != "" {
		cfg.Version = versionFlag
	}

	// --module-type overrides the manifest, mirroring --version. Empty leaves
	// wippy.yaml's `type:` in place; empty in both is "not declared", which
	// hub accepts only for a module that already exists.
	if moduleType != "" {
		cfg.Type = moduleType
	}
	if err := config.ValidateModuleType(cfg.Type); err != nil {
		return NewPublishConfigError(err)
	}

	if label != "" {
		if err := cfg.ValidateForLabel(); err != nil {
			return NewPublishConfigError(err)
		}
	} else {
		if err := cfg.Validate(); err != nil {
			return NewPublishConfigError(err)
		}
	}

	// Keep validation, the displayed digest, and every upload attempt bound to
	// one immutable copy. A release build may replace the source path while a
	// publish is waiting for module registration or a Hub retry.
	var sealedPath string
	if wappPath != "" {
		sealedPath, err = snapshotPublishPack(wappPath)
		if err != nil {
			return NewPublishConfigError(err)
		}
		defer os.Remove(sealedPath)
		packVersion, err := readPublishablePack(sealedPath, wappPath, cfg.FullName())
		if err != nil {
			return NewPublishConfigError(err)
		}
		if cfg.Version != "" && cfg.Version != packVersion {
			return NewPublishConfigError(fmt.Errorf("pack version %q does not match publish version %q", packVersion, cfg.Version))
		}
		cfg.Version = packVersion
	}

	projectDir, _ := os.Getwd()
	authCfg := bootauth.NewConfig(projectDir)
	store := bootauth.NewStore(authCfg)

	if registryURL == "" {
		registryURL = store.DefaultRegistry()
	}

	var token string
	if !dryRun {
		cred, err := store.Get(registryURL)
		if err != nil {
			return NewPublishNotAuthenticatedError(registryURL, err)
		}
		token = cred.Token
	}

	// Resolve version interactively when not provided and not publishing a label
	if !dryRun && label == "" && cfg.Version == "" {
		hubClient, clientErr := hub.NewClient(hub.Options{
			BaseURL: registryURL,
			Token:   token,
		})
		if clientErr != nil {
			return NewPublishClientError(registryURL, clientErr)
		}

		resolved, resolveErr := promptVersion(cmd.Context(), hubClient, cfg, registryURL)
		if resolveErr != nil {
			return resolveErr
		}
		cfg.Version = resolved
	}

	if label == "" {
		if err := config.ValidateVersion(cfg.Version); err != nil {
			return NewPublishConfigError(err)
		}
	}

	fmt.Println()
	printPublishInfo(cfg, label, registryURL)

	var outputFile, digest string
	if wappPath != "" {
		outputFile = sealedPath
		var size int64
		digest, size, err = digestAndSizeFromFile(sealedPath)
		if err != nil {
			return NewPublishDigestError(err)
		}
		printSuccess(fmt.Sprintf("Pack selected: %s (%s)", wappPath, formatFileSize(size)))
	} else {
		app, err := appinit.Init(cmd.Context(), verbose, veryVerbose, console, silentLogs, appStartTime)
		if err != nil {
			return NewInitAppError(err)
		}

		outputFile = filepath.Join(os.TempDir(), cfg.OutputFileName())
		defer os.Remove(outputFile)

		printStatus("Packing module...")

		embedPatterns := cfg.Embed
		if embedChanged {
			embedPatterns = embedFlag
		}
		packResult, err := packModule(app.Ctx, app, cfg, configDir, outputFile, embedPatterns)
		if err != nil {
			return err
		}
		digest = packResult.Digest

		printSuccess(fmt.Sprintf("Pack created: %s (%s)", packResult.Path, formatFileSize(packResult.Size)))
	}
	printStatus("Digest: sha256:" + digest)

	if dryRun {
		printSuccess("Dry run complete")
		fmt.Println()
		return nil
	}

	printStatus("Connecting to hub...")

	client, err := hub.NewClient(hub.Options{
		BaseURL: registryURL,
		Token:   token,
	})
	if err != nil {
		return NewPublishClientError(registryURL, err)
	}

	registeredThisRun := false
	if createIfMissing {
		if err := ensureModuleRegistered(cmd.Context(), client, registryURL, cfg, moduleDisplayName, cfg.Type, moduleVisibility); err != nil {
			return err
		}
		registeredThisRun = true
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Minute)
	defer cancel()

	// Prefer the hub-mediated upload path (one robust HTTP hop, hub-side
	// retry into S3, never the brittle client→S3 path that's bitten
	// Windows users with winsock resets). Fall back to the legacy
	// InitiatePublish/PUT/ConfirmPublish triplet only if the new endpoint
	// is missing — i.e., publishing against an older hub.
	publishID, warnings, err := publishViaHubOrLegacy(ctx, client, registryURL, cfg, outputFile, label, releaseNotes, protected)
	if err != nil && !registeredThisRun && hub.IsModuleNotFound(err) {
		// First publish of a module that was never registered: create it
		// (private by default) and retry, so `wippy publish` just works.
		// A user without create permission gets the real 403 here — that
		// is the honest failure, not something to paper over.
		printStatus(fmt.Sprintf("Module %s/%s not registered yet — creating it", cfg.Organization, cfg.ModuleName))
		if regErr := ensureModuleRegistered(cmd.Context(), client, registryURL, cfg, moduleDisplayName, cfg.Type, moduleVisibility); regErr != nil {
			return regErr
		}
		publishID, warnings, err = publishViaHubOrLegacy(ctx, client, registryURL, cfg, outputFile, label, releaseNotes, protected)
	}
	if err != nil {
		if errors.Is(err, hub.ErrQuotaExceeded) {
			return NewPublishQuotaExceededError(hub.QuotaReason(err))
		}

		return err
	}

	printStatus("Processing...")

	status, err := client.WaitForCompletion(ctx, publishID, func(s *hub.StatusResult) {
		printStatus(fmt.Sprintf("Status: %s", s.StatusString()))
	})
	if err != nil {
		printPublishFailure(publishID, status)
		return NewPublishProcessingError(registryURL, err)
	}

	fmt.Println()

	if status.IsCompleted() {
		if label != "" {
			printSuccess(fmt.Sprintf("Published %s/%s@%s", cfg.Organization, cfg.ModuleName, label))
		} else {
			printSuccess(fmt.Sprintf("Published %s/%s@%s", cfg.Organization, cfg.ModuleName, cfg.Version))
		}
		for _, w := range warnings {
			printWarning(w)
		}
	}

	fmt.Println()

	return nil
}

// publishViaHubOrLegacy runs the publish flow once. It prefers the new
// hub-mediated upload endpoint (single HTTPS hop to the hub, hub retries
// into S3) and falls back to the legacy presigned-URL triplet only if the
// hub responds 404 to the new path. Returns the publish workflow id to
// poll on and any non-fatal warnings returned by the hub.
func publishViaHubOrLegacy(
	ctx context.Context,
	client *hub.Client,
	registryURL string,
	cfg *config.ModuleConfig,
	outputFile, label, releaseNotes string,
	protected bool,
) (string, []string, error) {
	printStatus("Uploading via hub...")

	in := hub.UploadInput{
		Org:          cfg.Organization,
		Module:       cfg.ModuleName,
		Version:      cfg.Version,
		Label:        label,
		ReleaseNotes: releaseNotes,
		FilePath:     outputFile,
		Protected:    protected,
		ModuleType:   cfg.Type,
	}
	out, err := client.PublishViaHub(ctx, in)
	if err == nil {
		return out.PublishID, out.Warnings, nil
	}
	// Only fall back when the *server* tells us the hub-mediated endpoint
	// doesn't exist. Any other failure (auth, validation, network, or a
	// module-not-found that runPublish auto-registers + retries) is the
	// real failure and shouldn't be papered over by the legacy path.
	if !hub.IsHubEndpointMissing(err) {
		if errors.Is(err, hub.ErrQuotaExceeded) {
			return "", nil, err
		}
		return "", nil, NewPublishUploadError(registryURL, err)
	}

	printStatus("Hub-mediated upload not available, using legacy flow...")

	// Legacy fallback: InitiatePublish → PUT to presigned URL → ConfirmPublish.
	params := &hub.PublishParams{
		Org:          cfg.Organization,
		Module:       cfg.ModuleName,
		Digest:       "", // hub fills in from the upload body it sees
		ReleaseNotes: releaseNotes,
		Protected:    protected,
		ModuleType:   cfg.Type,
	}
	if label != "" {
		params.Label = label
	} else {
		params.Version = cfg.Version
	}
	// The legacy InitiatePublish needs Digest + Size so the hub can size
	// the presigned URL; the caller computed them while packing.
	params.Digest, params.Size, err = digestAndSizeFromFile(outputFile)
	if err != nil {
		return "", nil, NewPublishUploadError(registryURL, err)
	}
	result, err := client.InitiatePublish(ctx, params)
	if err != nil {
		if errors.Is(err, hub.ErrQuotaExceeded) {
			return "", nil, err
		}
		return "", nil, NewPublishInitiateError(registryURL, err)
	}
	if err := client.Upload(ctx, result.UploadURL, outputFile); err != nil {
		return "", nil, NewPublishUploadError(registryURL, err)
	}
	if err := client.ConfirmPublish(ctx, result.PublishID); err != nil {
		return "", nil, NewPublishConfirmError(registryURL, err)
	}
	return result.PublishID, nil, nil
}

func digestAndSizeFromFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, fmt.Errorf("open %s: %w", filepath.Base(path), err)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, fmt.Errorf("hash %s: %w", filepath.Base(path), err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// promptVersion fetches the latest published version from the hub and presents
// bump options for the user to select interactively.
func promptVersion(ctx context.Context, client *hub.Client, cfg *config.ModuleConfig, registryURL string) (string, error) {
	labelStyle := style.New().Bold(true).Foreground(14)
	dimStyle := style.New().Foreground(8)

	fmt.Println()
	fmt.Printf("%s %s/%s\n", labelStyle.Render("Module:"), cfg.Organization, cfg.ModuleName)

	info, err := client.GetModule(ctx, cfg.Organization, cfg.ModuleName)
	if err != nil && !errors.Is(err, hub.ErrModuleNotFound) {
		return "", fmt.Errorf("failed to fetch module info for %s/%s from %s: %w", cfg.Organization, cfg.ModuleName, registryURL, err)
	}

	// New module with no published versions
	if err != nil || info == nil || info.LatestVersion == "" {
		fmt.Printf("%s\n\n", dimStyle.Render("No published versions found"))
		fmt.Printf("  [1] 0.1.0 %s\n", dimStyle.Render("(initial)"))
		fmt.Printf("  [2] 1.0.0\n")
		fmt.Printf("  [c] custom\n\n")

		choice := readInput("Select version [1]: ")
		switch choice {
		case "", "1":
			return "0.1.0", nil
		case "2":
			return "1.0.0", nil
		case "c":
			return readVersion()
		default:
			return parseOrDefault(choice, "0.1.0")
		}
	}

	current, parseErr := semver.NewVersion(info.LatestVersion)
	if parseErr != nil {
		return "", fmt.Errorf("invalid version from hub %q: %w", info.LatestVersion, parseErr)
	}

	patch := current.IncPatch()
	minor := current.IncMinor()
	major := current.IncMajor()

	fmt.Printf("%s %s\n\n", labelStyle.Render("Latest:"), info.LatestVersion)
	fmt.Printf("  [1] %s %s\n", patch.String(), dimStyle.Render("(patch)"))
	fmt.Printf("  [2] %s %s\n", minor.String(), dimStyle.Render("(minor)"))
	fmt.Printf("  [3] %s %s\n", major.String(), dimStyle.Render("(major)"))
	fmt.Printf("  [c] custom\n\n")

	choice := readInput("Select version [1]: ")
	switch choice {
	case "", "1":
		return patch.String(), nil
	case "2":
		return minor.String(), nil
	case "3":
		return major.String(), nil
	case "c":
		return readVersion()
	default:
		return parseOrDefault(choice, patch.String())
	}
}

func readInput(prompt string) string {
	fmt.Print(prompt)
	var input string
	_, _ = fmt.Scanln(&input)
	return strings.TrimSpace(input)
}

func readVersion() (string, error) {
	v := readInput("Enter version: ")
	v = strings.TrimPrefix(v, "v")
	if v == "" {
		return "", fmt.Errorf("no version provided")
	}
	if _, err := semver.NewVersion(v); err != nil {
		return "", fmt.Errorf("invalid semver %q: %w", v, err)
	}
	return v, nil
}

func parseOrDefault(input, fallback string) (string, error) {
	v := strings.TrimPrefix(input, "v")
	if _, err := semver.NewVersion(v); err == nil {
		return v, nil
	}
	return fallback, nil
}

type packResult struct {
	Path   string
	Digest string
	Size   int64
}

func packModule(ctx context.Context, app *appinit.Context, cfg *config.ModuleConfig, srcDir, outputPath string, embedPatterns []string) (*packResult, error) {
	srcPath := srcDir
	if _, err := os.Stat(filepath.Join(srcDir, "src")); err == nil {
		srcPath = filepath.Join(srcDir, "src")
	}

	dirFS := config.NewSourceFS(os.DirFS(srcPath), cfg, srcDir, srcPath)
	srcEntries, err := app.Loader.LoadFS(ctx, dirFS)
	if err != nil {
		return nil, NewLoadEntriesError(fmt.Sprintf("source path %s", srcPath), err)
	}

	definitionCount := 0
	for _, e := range srcEntries {
		if e.Kind == "ns.definition" {
			definitionCount++
		}
	}

	if definitionCount == 0 {
		return nil, NewPublishNoDefinitionError()
	}

	if definitionCount > 1 {
		return nil, NewPublishMultipleDefinitionsError(definitionCount)
	}

	disableOpts := stages.DisableOptions{
		Entries:     cfg.EntryExcludes(),
		MetaFilters: cfg.ExcludeMeta,
	}

	pipelineStages := []boot.Stage{
		stages.Override(),
		stages.DisableWithOptions(disableOpts),
		stages.Link(stages.WithDeferredDefaultAppends()),
		stages.Override(),
	}
	if len(embedPatterns) > 0 {
		pipelineStages = append(pipelineStages, stages.EmbedFS(srcDir, embedPatterns...))
	}

	pipeline := build.New(pipelineStages...)
	if err := pipeline.Execute(ctx, &srcEntries); err != nil {
		return nil, NewExecutePipelineError(err)
	}

	resources := stages.GetResources(ctx)
	if err := validateArtifactResources(
		ctx,
		resources,
		cfg.Version,
	); err != nil {
		return nil, NewPackWithResourcesError(fmt.Errorf("validate artifacts: %w", err))
	}

	metadata, err := modulePackMetadataFromConfig(cfg, srcDir, cfg.FullName(), "")
	if err != nil {
		return nil, NewPublishConfigError(err)
	}
	metadata["wippy_version"] = version.Version
	metadata["wippy_commit"] = version.Commit
	metadata["entry_count"] = len(srcEntries)
	resources = normalizeModulePack(metadata, resources)

	packWriter := wapp.NewWriter()

	file, err := os.Create(outputPath)
	if err != nil {
		return nil, NewCreatePackFileError(fmt.Errorf("pack file %s: %w", outputPath, err))
	}
	defer file.Close()

	wappEntries := entries.ConvertToWappEntries(srcEntries)
	wappMetadata := wapp.Metadata(metadata)

	if len(resources) > 0 {
		if err := packWriter.PackWithResources(wappMetadata, wappEntries, resources, file); err != nil {
			return nil, NewPackWithResourcesError(fmt.Errorf("pack file %s: %w", outputPath, err))
		}
	} else {
		if err := packWriter.PackEntries(wappMetadata, wappEntries, file); err != nil {
			return nil, NewPackEntriesError(fmt.Errorf("pack file %s: %w", outputPath, err))
		}
	}

	if err := file.Close(); err != nil {
		return nil, NewClosePackFileError(fmt.Errorf("pack file %s: %w", outputPath, err))
	}

	if err := verifyPackedResources(outputPath, resources); err != nil {
		return nil, NewPackIntegrityError(fmt.Errorf("pack file %s: %w", outputPath, err))
	}

	stat, err := os.Stat(outputPath)
	if err != nil {
		return nil, NewStatOutputFileError(fmt.Errorf("pack file %s: %w", outputPath, err))
	}

	digest, err := computeFileDigest(outputPath)
	if err != nil {
		return nil, NewPublishDigestError(err)
	}

	return &packResult{
		Path:   outputPath,
		Size:   stat.Size(),
		Digest: digest,
	}, nil
}

// snapshotPublishPack captures one private copy for validation and upload.
// It prevents a concurrent rebuild from changing the bytes after validation.
// The caller owns and removes the returned path.
func snapshotPublishPack(path string) (string, error) {
	source, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open pack %s: %w", path, err)
	}
	defer source.Close()

	snapshot, err := os.CreateTemp("", "wippy-publish-*.wapp")
	if err != nil {
		return "", fmt.Errorf("create pack snapshot: %w", err)
	}
	snapshotPath := snapshot.Name()
	if _, err := io.Copy(snapshot, source); err != nil {
		_ = snapshot.Close()
		_ = os.Remove(snapshotPath)
		return "", fmt.Errorf("snapshot pack %s: %w", path, err)
	}
	if err := snapshot.Close(); err != nil {
		_ = os.Remove(snapshotPath)
		return "", fmt.Errorf("close pack snapshot: %w", err)
	}
	return snapshotPath, nil
}

// readPublishablePack validates an existing pack for publication as module and
// returns the exact version its metadata declares. The pack must identify
// module by name and namespace and hold exactly one ns.definition entry.
func readPublishablePack(path, displayPath, module string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open pack %s: %w", displayPath, err)
	}
	defer file.Close()

	reader, err := wapp.NewReader(file)
	if err != nil {
		return "", fmt.Errorf("read pack %s: %w", displayPath, err)
	}
	packMetadata, err := reader.GetMetadata()
	if err != nil {
		return "", fmt.Errorf("read pack metadata %s: %w", displayPath, err)
	}
	metadata := attrs.NewBagFrom(packMetadata)
	for _, key := range []string{"name", "namespace", "version"} {
		if _, ok := metadata[key]; !ok {
			return "", fmt.Errorf("pack metadata has no %q", key)
		}
	}
	if err := validateModulePackIdentity(metadata, module); err != nil {
		return "", err
	}
	version := metadata.GetString("version", "")
	if err := config.ValidateVersion(version); err != nil {
		return "", err
	}

	packEntries, err := reader.GetEntries()
	if err != nil {
		return "", fmt.Errorf("read pack entries %s: %w", displayPath, err)
	}
	definitionCount := 0
	for _, entry := range packEntries {
		if entry.Kind == "ns.definition" {
			definitionCount++
		}
	}
	if definitionCount == 0 {
		return "", NewPublishNoDefinitionError()
	}
	if definitionCount > 1 {
		return "", NewPublishMultipleDefinitionsError(definitionCount)
	}
	for _, resource := range reader.ListResources() {
		if _, err := reader.GetFS(resource.ID); err != nil {
			return "", fmt.Errorf("read pack resource %s in %s: %w", resource.ID.String(), displayPath, err)
		}
	}
	return version, nil
}

func computeFileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

func printPublishInfo(cfg *config.ModuleConfig, label, registry string) {
	labelStyle := style.New().Bold(true).Foreground(14)
	infoStyle := style.New().Foreground(12)

	fmt.Printf("%s %s/%s\n", labelStyle.Render("Module:"), cfg.Organization, cfg.ModuleName)
	if label != "" {
		fmt.Printf("%s %s\n", labelStyle.Render("Label:"), label)
	} else {
		fmt.Printf("%s %s\n", labelStyle.Render("Version:"), cfg.Version)
	}
	fmt.Printf("%s %s\n", labelStyle.Render("Registry:"), infoStyle.Render(registry))
	fmt.Println()
}

func printStatus(msg string) {
	dimStyle := style.New().Foreground(8)
	fmt.Printf("  %s\n", dimStyle.Render(msg))
}

func printSuccess(msg string) {
	successStyle := style.New().Foreground(10).Bold(true)
	fmt.Printf("  %s\n", successStyle.Render(msg))
}

func printWarning(msg string) {
	warnStyle := style.New().Foreground(11).Bold(true)
	fmt.Printf("  %s %s\n", warnStyle.Render("warning:"), msg)
}

// printPublishFailure surfaces the correlation id, server error code and
// an actionable hint so a failed publish is self-explanatory instead of
// an opaque message. The command still returns a non-zero error — this
// only enriches the output, it never masks the failure.
func printPublishFailure(publishID string, status *hub.StatusResult) {
	errStyle := style.New().Foreground(9).Bold(true)
	dimStyle := style.New().Foreground(8)

	fmt.Println()
	if publishID != "" {
		fmt.Printf("  %s %s\n", dimStyle.Render("publish id:"), publishID)
	}
	if status == nil {
		return
	}
	code := status.ErrorCode
	if code != "" {
		fmt.Printf("  %s %s — %s\n", errStyle.Render("error:"), code, status.ErrorMessage)
	} else if status.ErrorMessage != "" {
		fmt.Printf("  %s %s\n", errStyle.Render("error:"), status.ErrorMessage)
	}
	if h := hintFor(code); h != "" {
		fmt.Printf("  %s %s\n", dimStyle.Render("hint:"), h)
	}
}

func hintFor(code string) string {
	switch code {
	case "version_exists":
		return "bump the version (wippy publish --version <next>) — published versions are immutable"
	case "version_missing":
		return "transient infrastructure issue — retry; if it persists report the publish id to ops"
	case "scan_unavailable":
		return "antivirus temporarily unavailable — retry shortly, your upload is preserved"
	case "malware_detected":
		return "the package was flagged by antivirus and held for security review"
	case "storage_quota_exceeded":
		return "delete old versions, set a retention rule, or buy more storage in the portal"
	default:
		return ""
	}
}

func formatFileSize(size int64) string {
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%d B", size)
	}
	div, exp := int64(unit), 0
	for n := size / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(size)/float64(div), "KMGTPE"[exp])
}

func NewPublishConfigError(cause error) error {
	return fmt.Errorf("invalid publish config: %w", cause)
}

func NewPublishNotAuthenticatedError(registryURL string, cause error) error {
	return fmt.Errorf("not authenticated for %s - run 'wippy auth login' first: %w", registryURL, cause)
}

func NewPublishClientError(registryURL string, cause error) error {
	return fmt.Errorf("failed to create hub client for %s: %w", registryURL, cause)
}

func NewPublishInitiateError(registryURL string, cause error) error {
	// Surface a hub quota refusal up-front instead of burying it behind
	// "failed to initiate publish ... resource_exhausted ...". The hub
	// already returns the actionable reason ("Private-module quota
	// exhausted (5 of 5). Ask an admin ..."); just relabel the prefix.
	if connect.CodeOf(cause) == connect.CodeResourceExhausted {
		return fmt.Errorf("quota exceeded on %s: %w", registryURL, cause)
	}
	return fmt.Errorf("failed to initiate publish on %s: %w", registryURL, cause)
}

// ensureModuleRegistered registers org/module on the hub (private by
// default). Idempotent: an existing module is a no-op. A real failure
// (notably 403 — no create permission in the org) is returned verbatim
// so the user sees the honest cause, never a masked one.
func ensureModuleRegistered(ctx context.Context, client *hub.Client, registryURL string, cfg *config.ModuleConfig, displayName, moduleType, moduleVisibility string) error {
	if displayName == "" {
		displayName = cfg.ModuleName
	}
	keywords := cfg.Keywords
	if keywords == nil {
		keywords = []string{}
	}
	// Hub still accepts an undeclared type when creating a module (it defaults to
	// "application" and warns) so that older clients keep working. Match that
	// here rather than hard-failing: upgrading the CLI must not break a pipeline
	// that publishes a brand-new module. The warning is how the user learns to
	// declare it before enforcement lands.
	if moduleType == "" {
		moduleType = "application"
		printStatus(fmt.Sprintf(
			"WARNING: %s/%s has no module type declared; defaulting to 'application'. "+
				"Add `type: library|application|agent|plugin` to wippy.yaml (or pass --module-type) — "+
				"this default is deprecated and will become an error.",
			cfg.Organization, cfg.ModuleName))
	}

	regCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	regResult, regErr := client.RegisterModule(regCtx, &hub.RegisterModuleParams{
		Org:           cfg.Organization,
		Name:          cfg.ModuleName,
		DisplayName:   displayName,
		Description:   cfg.Description,
		ModuleType:    moduleType,
		Visibility:    moduleVisibility,
		License:       cfg.License,
		Keywords:      keywords,
		RepositoryURL: cfg.Repository,
		HomepageURL:   cfg.Homepage,
	})
	switch {
	case regErr == nil:
		printStatus(fmt.Sprintf("Registered module %s/%s (visibility=%s, type=%s)",
			regResult.OrgName, regResult.Name, regResult.Visibility, regResult.ModuleType))
		return nil
	case errors.Is(regErr, hub.ErrModuleAlreadyExists):
		printStatus(fmt.Sprintf("Module %s/%s already exists", cfg.Organization, cfg.ModuleName))
		return nil
	default:
		return fmt.Errorf("register module on %s: %w", registryURL, regErr)
	}
}

func NewPublishUploadError(registryURL string, cause error) error {
	return fmt.Errorf("failed to upload package to %s: %w", registryURL, cause)
}

func NewPublishQuotaExceededError(reason string) error {
	if reason == "" {
		reason = "the organization is over its plan quota; upgrade the plan or reduce usage and try again"
	}

	return fmt.Errorf("cannot publish: %s", reason)
}

func NewPublishConfirmError(registryURL string, cause error) error {
	return fmt.Errorf("failed to confirm upload on %s: %w", registryURL, cause)
}

func NewPublishProcessingError(registryURL string, cause error) error {
	return fmt.Errorf("publish processing failed on %s: %w", registryURL, cause)
}

func NewPublishDigestError(cause error) error {
	return fmt.Errorf("failed to compute digest: %w", cause)
}

func NewPublishNoDefinitionError() error {
	return fmt.Errorf("module must have exactly one ns.definition entry")
}

func NewPublishMultipleDefinitionsError(count int) error {
	return fmt.Errorf("module has %d ns.definition entries, must have exactly 1", count)
}
