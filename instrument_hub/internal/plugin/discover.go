package plugin

import (
	"fmt"
	"os"
	"path/filepath"
)

func Discover(root string) (map[string]Manifest, error) {
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return map[string]Manifest{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]Manifest)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(root, entry.Name(), "plugin.json")
		manifest, err := LoadManifest(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("plugin %s: %w", entry.Name(), err)
		}
		if previous, ok := out[manifest.ID]; ok {
			return nil, fmt.Errorf("duplicate plugin id %q in %q and %q", manifest.ID, previous.Entry, manifest.Entry)
		}
		out[manifest.ID] = manifest
	}
	return out, nil
}
