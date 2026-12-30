/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package mustgatherutil

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"k8s.io/apimachinery/pkg/util/yaml"
)

// A source PVC may contain entire previous runs. Their private data may fall
// outside the current rules, so check loose files before cleaning.
func checkObfuscationInput(input string) error {
	root, err := os.OpenRoot(input)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			// The cleaner probes Kubernetes files before applying omission
			// rules in its second pass. Confine that probe to regular inputs.
			switch filepath.Ext(name) {
			case ".yaml", ".yml", ".json":
				target, err := root.Stat(name)
				if err != nil || !target.Mode().IsRegular() {
					return fmt.Errorf("cannot safely inspect linked resource %q", name)
				}
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("cannot safely obfuscate non-regular file %q", name)
		}
		switch entry.Name() {
		case "obfuscation.log", stagedConfigName:
			return fmt.Errorf("found previous obfuscation metadata at %q, select only the raw gather input", name)
		case "report.yaml":
			return checkInputReport(root, name)
		}
		if isGatherArchive(name) {
			return fmt.Errorf("compressed archive %q cannot be safely obfuscated because archive member names are preserved", name)
		}
		return nil
	})
}

func isGatherArchive(name string) bool {
	return strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tgz")
}

func checkInputReport(root *os.Root, name string) error {
	dir := filepath.Dir(name)
	privateReport := fmt.Errorf("found previous obfuscation metadata in %q, select only the raw gather input", dir)
	parent := filepath.Base(filepath.Join(root.Name(), dir))
	if parent == "reports" || parent == "cleaned" {
		return privateReport
	}
	if _, err := root.Lstat(filepath.Join(dir, "watermark.txt")); err == nil {
		return privateReport
	} else if !os.IsNotExist(err) {
		return err
	}

	// A report copied on its own has no marker. The cleaner omits empty
	// sections, so either mappings or omitted paths can accompany the config.
	content, err := root.ReadFile(name)
	if err != nil {
		return err
	}
	var document any
	if err := yaml.Unmarshal(content, &document); err != nil {
		return fmt.Errorf("cannot identify report %q: %w", name, err)
	}
	fields, _ := document.(map[string]any)
	_, config := fields["config"]
	_, replacements := fields["replacements"]
	_, omissions := fields["omissions"]
	if config && (replacements || omissions) {
		return privateReport
	}
	return nil
}
