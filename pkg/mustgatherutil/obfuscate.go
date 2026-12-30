/*
Copyright 2024.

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
	"encoding/json"
	goflag "flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	mgclean "github.com/openshift/must-gather-clean/pkg/cli"
	"github.com/openshift/must-gather-clean/pkg/schema"
	"k8s.io/klog/v2"
)

const (
	// DefaultObfuscateConfigPath is the built-in obfuscation config location in the operator image.
	DefaultObfuscateConfigPath = "/etc/must-gather-clean/default-config.yaml"
	// ObfuscateWorkerCount is the number of parallel workers for must-gather-clean traversal.
	ObfuscateWorkerCount = 4

	stagedConfigName = ".must-gather-obfuscation-config.json"
)

// RunObfuscate executes the obfuscate subcommand. Args are everything after "obfuscate" on the command line.
// Returns an exit code suitable for os.Exit.
// The caller must keep verbose logs private because they include original filenames.
func RunObfuscate(args []string) int {
	fs := goflag.NewFlagSet("obfuscate", goflag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	klog.InitFlags(fs)

	input := fs.String("input", "", "directory containing the must-gather bundle to obfuscate")
	output := fs.String("output", "", "directory where the obfuscated bundle is written")
	reportDir := fs.String("report-dir", "", "dedicated directory for the replacement report (mode 0700, discarded if omitted)")
	config := fs.String("config", DefaultObfuscateConfigPath, "path to the must-gather-clean configuration file")

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "failed to parse obfuscate flags: %v\n", err)
		return 1
	}

	if *input == "" || *output == "" {
		fmt.Fprintln(os.Stderr, "obfuscate requires --input and --output")
		return 1
	}

	// The cleaner always writes a reversible mapping. Never put it in the bundle.
	if *reportDir == "" {
		tempDir, err := os.MkdirTemp("", "must-gather-reports-")
		if err != nil {
			klog.Errorf("creating temporary report directory: %v", err)
			return 1
		}
		defer os.RemoveAll(tempDir)
		*reportDir = tempDir
	}
	inputDir, err := prepareObfuscationPaths(*input, *output, *reportDir)
	if err != nil {
		klog.Errorf("preparing obfuscation directories: %v", err)
		return 1
	}
	if err := checkObfuscationInput(inputDir); err != nil {
		klog.Errorf("checking obfuscation input: %v", err)
		return 1
	}
	if err := preparePrivateReport(*reportDir); err != nil {
		klog.Errorf("preparing private report: %v", err)
		return 1
	}
	// Stage inside the destination so replacement is atomic even on a mounted volume.
	stagingDir, err := os.MkdirTemp(*reportDir, ".must-gather-report-*")
	if err != nil {
		klog.Errorf("creating private report staging directory: %v", err)
		return 1
	}
	defer os.RemoveAll(stagingDir)
	cleanerConfig, err := stageCleanerConfig(*config, stagingDir)
	if err != nil {
		klog.Errorf("preparing obfuscation config: %v", err)
		return 1
	}

	klog.Infof("obfuscation starting: input=%s output=%s config=%s", *input, *output, *config)
	if err := mgclean.Run(cleanerConfig, inputDir, *output, true, stagingDir, ObfuscateWorkerCount); err != nil {
		klog.Errorf("obfuscation failed: %v", err)
		klog.Flush()
		return 1
	}
	if err := commitPrivateReport(stagingDir, *reportDir); err != nil {
		klog.Errorf("committing private report: %v", err)
		return 1
	}

	klog.Infof("obfuscation completed successfully")
	klog.Flush()
	return 0
}

// The cleaner otherwise copies link targets verbatim, even when it obfuscates
// the linked filename. Apply this omission to both built-in and custom rules
// without modifying the original config or exposing it in the cleaned tree.
func stageCleanerConfig(configPath, stagingDir string) (string, error) {
	config, err := schema.ReadConfigFromPath(configPath)
	if err != nil {
		return "", err
	}
	if !slices.ContainsFunc(config.Config.Omit, func(rule schema.Omit) bool {
		return rule.Type == schema.OmitTypeSymbolicLink
	}) {
		config.Config.Omit = append(config.Config.Omit, schema.Omit{Type: schema.OmitTypeSymbolicLink})
	}
	data, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	path := filepath.Join(stagingDir, stagedConfigName)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// Validate and secure the dedicated report directory. The cleaner writes to a
// staging directory and the completed report is committed atomically later.
func preparePrivateReport(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected a dedicated report directory at %q", dir)
	}
	if info.Mode().Perm() != 0o700 {
		// Do not change permissions on a shared directory supplied by mistake.
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Name() != "report.yaml" && entry.Name() != "obfuscation.log" {
				return fmt.Errorf("use a dedicated private report directory instead of %q", dir)
			}
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func commitPrivateReport(stagingDir, reportDir string) error {
	report := filepath.Join(stagingDir, "report.yaml")
	if err := os.Chmod(report, 0o600); err != nil {
		return err
	}
	return os.Rename(report, filepath.Join(reportDir, "report.yaml"))
}

// The cleaner walks the entire input twice and replaces a nonempty output on retry.
// Keep all three trees separate and give both walks the same resolved input root.
// Otherwise the cleaner can omit the entire input as a single symbolic link.
func prepareObfuscationPaths(input, output, reports string) (string, error) {
	var dirs []string
	for i, dir := range []string{input, output, reports} {
		if i > 0 {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return "", err
			}
		}
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return "", err
		}
		abs, err := filepath.Abs(resolved)
		if err != nil {
			return "", err
		}
		for _, other := range dirs {
			if withinDir(abs, other) || withinDir(other, abs) {
				return "", fmt.Errorf("obfuscation directories must not overlap: %q and %q", abs, other)
			}
		}
		dirs = append(dirs, abs)
	}
	return dirs[0], nil
}

func withinDir(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && filepath.IsLocal(rel)
}
