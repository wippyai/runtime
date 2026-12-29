// SPDX-License-Identifier: MPL-2.0

package cmd

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCollectMarkdownMediaRefs(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "docs", "media"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "media", "hero.webp"), []byte("RIFF0000WEBP"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "media", "demo.mp4"), []byte("mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "media", "icon.svg"), []byte("<svg/>"), 0o600); err != nil {
		t.Fatal(err)
	}

	readme := `# Demo
![Hero](./docs/media/hero.webp "Overview")
![External](https://example.com/pixel.png)
![SVG](./docs/media/icon.svg)
![Traversal](../../etc/passwd.png)
`
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte(readme), 0o600); err != nil {
		t.Fatal(err)
	}

	wiki := `![Demo](./media/demo.mp4)`
	if err := os.WriteFile(filepath.Join(root, "docs", "guide.md"), []byte(wiki), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := collectMarkdownMediaRefs(root)
	if err != nil {
		t.Fatalf("collectMarkdownMediaRefs: %v", err)
	}
	want := []string{"docs/media/demo.mp4", "docs/media/hero.webp"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
