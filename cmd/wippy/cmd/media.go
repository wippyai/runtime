// SPDX-License-Identifier: MPL-2.0

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	bootauth "github.com/wippyai/runtime/boot/deps/auth"
	"github.com/wippyai/runtime/boot/deps/config"
	"github.com/wippyai/runtime/boot/deps/hub"
)

var mediaCmd = &cobra.Command{
	Use:   "media",
	Short: "Manage module media attachments",
}

var mediaUploadCmd = &cobra.Command{
	Use:   "upload <file>",
	Short: "Upload an image or video attachment for a module",
	Long: `Upload an image or video attachment to the registry CDN for use in module
READMEs and wiki pages. Returns the immutable content-hashed URL.

Supported formats: PNG, JPEG, WebP, AVIF, GIF, MP4, WebM.`,
	Args: cobra.ExactArgs(1),
	RunE: runMediaUpload,
}

func init() {
	rootCmd.AddCommand(mediaCmd)
	mediaCmd.AddCommand(mediaUploadCmd)

	mediaUploadCmd.Flags().String("module", "", "target module in org/name format (default: from wippy.yaml)")
	mediaUploadCmd.Flags().String("config", ".", "path to directory containing wippy.yaml")
	mediaUploadCmd.Flags().String("registry", "", "registry URL (default: from credentials)")
	mediaUploadCmd.Flags().Bool("json", false, "output JSON metadata")
}

func runMediaUpload(cmd *cobra.Command, args []string) error {
	filePath := args[0]
	moduleFlag, _ := cmd.Flags().GetString("module")
	configDir, _ := cmd.Flags().GetString("config")
	registryURL, _ := cmd.Flags().GetString("registry")
	jsonOutput, _ := cmd.Flags().GetBool("json")

	var org, modName string
	if moduleFlag != "" {
		parts := strings.SplitN(strings.TrimSpace(moduleFlag), "/", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return fmt.Errorf("--module must be in org/name format")
		}
		org, modName = parts[0], parts[1]
	} else {
		cfg, err := config.Load(configDir)
		if err != nil {
			return fmt.Errorf("load wippy.yaml (or pass --module org/name): %w", err)
		}
		org, modName = cfg.Organization, cfg.ModuleName
	}

	projectDir, _ := os.Getwd()
	store := bootauth.NewStore(bootauth.NewConfig(projectDir))
	if registryURL == "" {
		registryURL = store.DefaultRegistry()
	}
	cred, err := store.Get(registryURL)
	if err != nil {
		return NewPublishNotAuthenticatedError(registryURL, err)
	}

	client, err := hub.NewClient(hub.Options{
		BaseURL: registryURL,
		Token:   cred.Token,
	})
	if err != nil {
		return NewPublishClientError(registryURL, err)
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
	defer cancel()

	asset, err := client.UploadMedia(ctx, org, modName, filePath)
	if err != nil {
		return fmt.Errorf("media upload failed: %w", err)
	}

	if jsonOutput {
		data, err := json.MarshalIndent(asset, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(data))
		return nil
	}

	alt := strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	fmt.Printf("Uploaded %s (%s, %s)\n", asset.ContentType, formatFileSize(asset.SizeBytes), asset.Visibility)
	fmt.Printf("URL: %s\n", asset.URL)
	fmt.Printf("Markdown: ![%s](%s)\n", alt, asset.URL)
	return nil
}

var markdownImageRefRe = regexp.MustCompile(`!\[[^\]]*\]\(\s*<?([^)\s>]+)>?(?:\s+["'][^"']*["'])?\s*\)`)

var sidecarMediaExts = map[string]struct{}{
	".png":  {},
	".jpg":  {},
	".jpeg": {},
	".webp": {},
	".avif": {},
	".gif":  {},
	".mp4":  {},
	".webm": {},
}

// collectMarkdownMediaRefs finds unique local relative media files referenced by
// README.md and docs/**/*.md inside rootDir. Traversal outside rootDir is ignored.
func collectMarkdownMediaRefs(rootDir string) ([]string, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}

	mdFiles := make([]string, 0, 8)
	readmePath := filepath.Join(absRoot, "README.md")
	if info, statErr := os.Stat(readmePath); statErr == nil && !info.IsDir() {
		mdFiles = append(mdFiles, readmePath)
	}

	docsDir := filepath.Join(absRoot, "docs")
	if info, statErr := os.Stat(docsDir); statErr == nil && info.IsDir() {
		_ = filepath.WalkDir(docsDir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			if strings.EqualFold(filepath.Ext(p), ".md") {
				mdFiles = append(mdFiles, p)
			}
			return nil
		})
	}

	seen := make(map[string]struct{})
	for _, mdFile := range mdFiles {
		data, readErr := os.ReadFile(mdFile)
		if readErr != nil {
			continue
		}
		relDir, relErr := filepath.Rel(absRoot, filepath.Dir(mdFile))
		if relErr != nil {
			continue
		}
		relDir = filepath.ToSlash(relDir)

		matches := markdownImageRefRe.FindAllSubmatch(data, -1)
		for _, m := range matches {
			if len(m) < 2 {
				continue
			}
			target := strings.TrimSpace(string(m[1]))
			if target == "" || strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") || strings.Contains(target, "://") {
				continue
			}
			if idx := strings.IndexAny(target, "?#"); idx >= 0 {
				target = target[:idx]
			}
			ext := strings.ToLower(path.Ext(target))
			if _, ok := sidecarMediaExts[ext]; !ok {
				continue
			}

			cleaned := path.Clean(path.Join(relDir, target))
			if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
				continue
			}
			fullPath := filepath.Join(absRoot, filepath.FromSlash(cleaned))
			info, statErr := os.Stat(fullPath)
			if statErr != nil || info.IsDir() {
				continue
			}
			seen[cleaned] = struct{}{}
		}
	}

	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

// syncPublishSidecarMedia uploads local relative README/wiki media files outside
// the .wapp archive and links them to the published module version.
func syncPublishSidecarMedia(ctx context.Context, client *hub.Client, cfg *config.ModuleConfig, configDir, version string) error {
	refs, err := collectMarkdownMediaRefs(configDir)
	if err != nil || len(refs) == 0 {
		return err
	}

	printStatus(fmt.Sprintf("Uploading %d media attachment(s)...", len(refs)))
	mappings := make(map[string]string, len(refs))
	for _, relPath := range refs {
		fullPath := filepath.Join(configDir, filepath.FromSlash(relPath))
		asset, uploadErr := client.UploadMedia(ctx, cfg.Organization, cfg.ModuleName, fullPath)
		if uploadErr != nil {
			if hub.IsHubEndpointMissing(uploadErr) {
				printStatus("Registry does not support media attachments yet; skipping sidecar media upload")
				return nil
			}
			return fmt.Errorf("upload media %s: %w", relPath, uploadErr)
		}
		mappings[relPath] = asset.ID
	}

	if _, linkErr := client.LinkVersionMedia(ctx, cfg.Organization, cfg.ModuleName, version, mappings); linkErr != nil {
		if hub.IsHubEndpointMissing(linkErr) {
			return nil
		}
		return fmt.Errorf("link version media: %w", linkErr)
	}
	printSuccess(fmt.Sprintf("Linked %d media attachment(s) to %s/%s@%s", len(mappings), cfg.Organization, cfg.ModuleName, version))
	return nil
}
