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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const obfuscateIPOnlyConfig = `config:
  obfuscate:
    - type: IP
      replacementType: Consistent
      target: All
  omit: []
`

func TestDefaultObfuscateConfigPath(t *testing.T) {
	if DefaultObfuscateConfigPath != "/etc/must-gather-clean/default-config.yaml" {
		t.Fatalf("unexpected default config path: %q", DefaultObfuscateConfigPath)
	}
}

func TestRunObfuscateRejectsUnknownFlags(t *testing.T) {
	args := []string{"--input", "/tmp/in", "--output", "/tmp/out", "--bogus-flag"}
	if got := RunObfuscate(args); got != 1 {
		t.Fatalf("expected exit 1 for unknown flag, got %d", got)
	}
}

func TestRunObfuscateRequiresInputAndOutput(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "missing both", args: nil},
		{name: "missing output", args: []string{"--input", "/tmp/in"}},
		{name: "missing input", args: []string{"--output", "/tmp/out"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RunObfuscate(tc.args); got == 0 {
				t.Fatal("expected non-zero exit when required flags missing")
			}
		})
	}
}

func TestRunObfuscateRejectsMissingConfigFile(t *testing.T) {
	inputDir := t.TempDir()
	outputDir := t.TempDir()
	missingConfig := filepath.Join(t.TempDir(), "missing-config.yaml")

	args := []string{
		"--input", inputDir,
		"--output", outputDir,
		"--config", missingConfig,
	}

	if got := RunObfuscate(args); got == 0 {
		t.Fatal("expected non-zero exit when config file is missing")
	}
}

func TestRunObfuscatePreservesReportOnFailure(t *testing.T) {
	inputDir := t.TempDir()
	outputDir := t.TempDir()
	reportDir := t.TempDir()
	previous := "previous private report 192.0.2.47\n"
	writeObfuscateTestFile(t, reportDir, "report.yaml", previous)

	args := []string{"--input", inputDir, "--output", outputDir, "--report-dir", reportDir,
		"--config", filepath.Join(t.TempDir(), "missing-config.yaml")}
	if got := RunObfuscate(args); got == 0 {
		t.Fatal("expected obfuscation to fail with a missing config")
	}
	if got := readObfuscateTestFile(t, filepath.Join(reportDir, "report.yaml")); got != previous {
		t.Fatalf("failed retry replaced the previous report: %q", got)
	}
	assertOnlyPrivateReport(t, reportDir)
}

func TestRunObfuscateReadOnlyReportParent(t *testing.T) {
	parent := t.TempDir()
	reports := filepath.Join(parent, "reports")
	if err := os.Mkdir(reports, 0o700); err != nil {
		t.Fatal(err)
	}
	writeObfuscateTestFile(t, reports, "report.yaml", "previous report")
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(parent, 0o700); err != nil {
			t.Error(err)
		}
	})

	input := t.TempDir()
	writeObfuscateTestFile(t, input, "node.txt", "IP 192.0.2.47\n")
	args := []string{"--input", input, "--output", t.TempDir(), "--report-dir", reports, "--config", obfuscateDefaultConfigPath()}
	if got := RunObfuscate(args); got != 0 {
		t.Fatalf("writable report directory with read-only parent: exit %d", got)
	}
	if !strings.Contains(readObfuscateTestFile(t, filepath.Join(reports, "report.yaml")), "192.0.2.47") {
		t.Fatal("report was not replaced")
	}
	assertOnlyPrivateReport(t, reports)
}

func assertOnlyPrivateReport(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "report.yaml" {
		t.Fatalf("expected only the report after staging, got %v", entries)
	}
}

func TestRunObfuscateWithDefaultConfig(t *testing.T) {
	inputDir := t.TempDir()
	outputDir := t.TempDir()
	reportDir := t.TempDir()

	if err := os.Symlink(filepath.Join(outputDir, "leaked.yaml"), filepath.Join(reportDir, "report.yaml")); err != nil {
		t.Fatal(err)
	}
	writeObfuscateTestFile(t, inputDir, "hosts-a.txt", "host 10.0.0.5\n")
	writeObfuscateTestFile(t, inputDir, "hosts-b.txt", "peer 10.0.0.5\n")
	writeObfuscateTestFile(t, inputDir, "secret.yaml", `apiVersion: v1
kind: Secret
metadata:
  name: test-secret
  namespace: default
data:
  token: YWJj
`)
	writeObfuscateTestFile(t, inputDir, "configmap.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test-config\n")

	args := []string{
		"--input", inputDir,
		"--output", outputDir,
		"--report-dir", reportDir,
		"--config", obfuscateDefaultConfigPath(),
	}
	if got := RunObfuscate(args); got != 0 {
		t.Fatalf("expected successful obfuscation with default config, exit=%d", got)
	}

	assertNoObfuscateReport(t, outputDir)
	if report := readObfuscateTestFile(t, filepath.Join(reportDir, "report.yaml")); !strings.Contains(report, "10.0.0.5") {
		t.Fatal("expected original IP in the private report")
	}

	outputA := readObfuscateTestFile(t, filepath.Join(outputDir, "hosts-a.txt"))
	outputB := readObfuscateTestFile(t, filepath.Join(outputDir, "hosts-b.txt"))
	if strings.Contains(outputA, "10.0.0.5") || strings.Contains(outputB, "10.0.0.5") {
		t.Fatalf("expected IP obfuscation, got a=%q b=%q", outputA, outputB)
	}

	tokenA := extractObfuscateConsistentIPToken(t, outputA)
	tokenB := extractObfuscateConsistentIPToken(t, outputB)
	if tokenA != tokenB {
		t.Fatalf("expected consistent IP token across files, got %q and %q", tokenA, tokenB)
	}

	for _, name := range []string{"secret.yaml", "configmap.yaml", "leaked.yaml"} {
		if _, err := os.Stat(filepath.Join(outputDir, name)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be omitted from output, stat err=%v", name, err)
		}
	}
}

func TestRunObfuscateWithCustomIPOnlyConfig(t *testing.T) {
	inputDir := t.TempDir()
	outputDir := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	config := []byte(obfuscateIPOnlyConfig)
	writeObfuscateTestFile(t, filepath.Dir(configPath), filepath.Base(configPath), string(config))
	writeObfuscateTestFile(t, inputDir, "sample.txt", "ip 10.0.0.1 mac aa:bb:cc:dd:ee:ff\n")

	args := []string{
		"--input", inputDir,
		"--output", outputDir,
		"--config", configPath,
	}
	if got := RunObfuscate(args); got != 0 {
		t.Fatalf("expected successful obfuscation with custom config, exit=%d", got)
	}

	assertNoObfuscateReport(t, outputDir)

	output := readObfuscateTestFile(t, filepath.Join(outputDir, "sample.txt"))
	if strings.Contains(output, "10.0.0.1") {
		t.Fatalf("expected IP obfuscation, got %q", output)
	}
	if !strings.Contains(output, "aa:bb:cc:dd:ee:ff") {
		t.Fatalf("expected MAC preserved with IP-only config, got %q", output)
	}
	extractObfuscateConsistentIPToken(t, output)
}

func TestRunObfuscateSmokeProducesReport(t *testing.T) {
	if os.Getenv("OBFUSCATE_SMOKE") != "1" {
		t.Skip("set OBFUSCATE_SMOKE=1 to run integration smoke test")
	}

	inputDir := t.TempDir()
	outputDir := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	config := []byte(obfuscateIPOnlyConfig)
	if err := os.WriteFile(configPath, config, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(inputDir, "sample.txt"), []byte("contact 10.0.0.1\n"), 0o600); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	reportDir := t.TempDir()
	args := []string{"--input", inputDir, "--output", outputDir, "--report-dir", reportDir, "--config", configPath}
	if got := RunObfuscate(args); got != 0 {
		t.Fatalf("expected successful obfuscation, exit=%d", got)
	}

	assertNoObfuscateReport(t, outputDir)
	if _, err := os.Stat(filepath.Join(reportDir, "report.yaml")); err != nil {
		t.Fatalf("expected private report.yaml: %v", err)
	}
}

func TestRunObfuscateRejectsOverlappingDirectories(t *testing.T) {
	input, output := t.TempDir(), t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(output, alias); err != nil {
		t.Fatal(err)
	}
	for _, reportDir := range []string{input, output, filepath.Join(output, "reports"), alias} {
		args := []string{"--input", input, "--output", output, "--report-dir", reportDir, "--config", obfuscateDefaultConfigPath()}
		if RunObfuscate(args) == 0 {
			t.Errorf("accepted overlapping report directory %q", reportDir)
		}
	}
}

func TestRunObfuscateResolvesInputRoot(t *testing.T) {
	input, output := t.TempDir(), t.TempDir()
	writeObfuscateTestFile(t, input, "node.txt", "IP 192.0.2.47\n")
	alias := filepath.Join(t.TempDir(), "input")
	if err := os.Symlink(input, alias); err != nil {
		t.Fatal(err)
	}
	args := []string{"--input", alias, "--output", output, "--config", obfuscateDefaultConfigPath()}
	if rc := RunObfuscate(args); rc != 0 {
		t.Fatalf("obfuscating from a linked root: exit %d", rc)
	}
	extractObfuscateConsistentIPToken(t, readObfuscateTestFile(t, filepath.Join(output, "node.txt")))
}

func TestRunObfuscatePrivateReportPermissions(t *testing.T) {
	input := t.TempDir()
	writeObfuscateTestFile(t, input, "diagnostic.txt", "host 192.0.2.47\n")
	for _, existing := range []bool{false, true} {
		name := "new directory"
		if existing {
			name = "existing permissive directory"
		}
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "reports")
			if existing {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				writeObfuscateTestFile(t, dir, "report.yaml", "stale report")
			}
			args := []string{"--input", input, "--output", t.TempDir(), "--config", obfuscateDefaultConfigPath(), "--report-dir", dir}
			if rc := RunObfuscate(args); rc != 0 {
				t.Fatalf("obfuscation failed with exit code %d", rc)
			}
			report := filepath.Join(dir, "report.yaml")
			for file, want := range map[string]os.FileMode{dir: 0o700, report: 0o600} {
				info, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Mode().Perm(); got != want {
					t.Errorf("permissions on %s = %04o, want %04o", file, got, want)
				}
			}
			if !strings.Contains(readObfuscateTestFile(t, report), "192.0.2.47") {
				t.Fatal("expected a fresh private mapping")
			}
		})
	}
}

func TestPrivateReportRejectsSharedDirectory(t *testing.T) {
	dir := t.TempDir()
	writeObfuscateTestFile(t, dir, "unrelated.txt", "keep")
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := preparePrivateReport(dir); err == nil {
		t.Fatal("expected an error for a shared report directory")
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatal("the permissions of an unrelated directory were changed")
	}
	assertNoObfuscateReport(t, dir)
}

func TestCheckObfuscationInput(t *testing.T) {
	input := t.TempDir()
	for _, content := range []string{"ordinary diagnostic", "diagnostic:\n  config: {}\n  omissions: []\n  replacements: []\n"} {
		writeObfuscateTestFile(t, input, "report.yaml", content)
		if err := checkObfuscationInput(input); err != nil {
			t.Fatalf("standalone diagnostic should be allowed: %v", err)
		}
	}
	for _, marker := range []string{"obfuscation.log", "watermark.txt"} {
		t.Run(marker, func(t *testing.T) {
			dir := t.TempDir()
			writeObfuscateTestFile(t, dir, "report.yaml", "private")
			writeObfuscateTestFile(t, dir, marker, "previous run")
			if err := checkObfuscationInput(dir); err == nil {
				t.Fatal("accepted a previous obfuscation report")
			}
		})
	}
}

func TestCheckObfuscationInputRejectsPrivateArtifacts(t *testing.T) {
	for _, name := range []string{"reports/report.yaml", "cleaned/report.yaml", stagedConfigName, "report.yaml"} {
		t.Run(name, func(t *testing.T) {
			input := t.TempDir()
			if err := os.MkdirAll(filepath.Join(input, filepath.Dir(name)), 0o700); err != nil {
				t.Fatal(err)
			}
			writeObfuscateTestFile(t, input, name, "replacements: [truncated")
			if err := checkObfuscationInput(input); err == nil {
				t.Fatalf("accepted an interrupted run's %s", name)
			}
		})
	}
}

func TestCheckObfuscationInputLinkedResources(t *testing.T) {
	parent := t.TempDir()
	writeObfuscateTestFile(t, parent, "outside", "other data")
	for _, ext := range []string{".yaml", ".yml", ".json"} {
		t.Run(ext, func(t *testing.T) {
			input := filepath.Join(parent, "raw"+ext)
			if err := os.Mkdir(input, 0o700); err != nil {
				t.Fatal(err)
			}
			writeObfuscateTestFile(t, input, "inside", "diagnostic")
			if err := os.Symlink("inside", filepath.Join(input, "latest"+ext)); err != nil {
				t.Fatal(err)
			}
			if err := checkObfuscationInput(input); err != nil {
				t.Fatalf("link to regular input should be allowed: %v", err)
			}
			if err := os.Symlink("../outside", filepath.Join(input, "external"+ext)); err != nil {
				t.Fatal(err)
			}
			if err := checkObfuscationInput(input); err == nil {
				t.Fatal("allowed cleaner to probe a resource outside the input")
			}
		})
	}
}

func TestCheckObfuscationInputRejectsOmissionsOnlyReport(t *testing.T) {
	input, reports, configDir := t.TempDir(), t.TempDir(), t.TempDir()
	writeObfuscateTestFile(t, input, "private-192.0.2.47.txt", "private")
	writeObfuscateTestFile(t, configDir, "omit.yaml", "config:\n  omit:\n    - type: File\n      pattern: 'private-*'\n")
	args := []string{"--input", input, "--output", t.TempDir(), "--report-dir", reports,
		"--config", filepath.Join(configDir, "omit.yaml")}
	if got := RunObfuscate(args); got != 0 {
		t.Fatalf("generating omissions-only report: exit %d", got)
	}
	report := readObfuscateTestFile(t, filepath.Join(reports, "report.yaml"))
	if !strings.Contains(report, "private-192.0.2.47.txt") || strings.Contains(report, "replacements:") {
		t.Fatal("expected an omitted private filename without replacements")
	}
	if err := checkObfuscationInput(reports); err == nil {
		t.Fatal("accepted a generated report with only omissions")
	}
}

func TestCheckObfuscationInputRejectsArchives(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   []string
		allowed bool
	}{
		{"ordinary.tar.gz", []string{"sample.txt"}, false},
		{"interrupted.tgz", []string{"./previous/reports/obfuscation.log"}, false},
		{"partial.tar.gz", []string{"previous/cleaned/report.yaml"}, false},
		{"report-first.tgz", []string{"data/report.yaml", "./data/watermark.txt"}, false},
		{"marker-first.tar.gz", []string{"data/watermark.txt", "data/report.yaml"}, false},
		{"invalid.tar.gz", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := t.TempDir()
			if tc.files == nil {
				writeObfuscateTestFile(t, input, tc.name, "invalid gzip data")
			} else {
				writeObfuscateTestArchive(t, filepath.Join(input, tc.name), tc.files...)
			}
			if err := checkObfuscationInput(input); (err == nil) != tc.allowed {
				t.Fatalf("allowed = %t, got error %v", tc.allowed, err)
			}
		})
	}
}

func writeObfuscateTestArchive(t *testing.T, dst string, names ...string) {
	t.Helper()
	content := []byte("stale-private-value 02:00:00:00:01:23\n")
	if err := os.WriteFile(dst, obfuscateTestArchive(t, content, names...), 0o600); err != nil {
		t.Fatal(err)
	}
}

func obfuscateTestArchive(t *testing.T, content []byte, names ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range names {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func obfuscateDefaultConfigPath() string {
	return filepath.Join("..", "..", "build", "obfuscate-config.yaml")
}

func writeObfuscateTestFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func readObfuscateTestFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(content)
}

func assertNoObfuscateReport(t *testing.T, outputDir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(outputDir, "report.yaml")); !os.IsNotExist(err) {
		t.Fatalf("expected no report.yaml in shareable output, stat err=%v", err)
	}
}

var obfuscateConsistentIPTokenPattern = regexp.MustCompile(`x-ipv4-\d{10}-x`)

func extractObfuscateConsistentIPToken(t *testing.T, content string) string {
	t.Helper()
	match := obfuscateConsistentIPTokenPattern.FindString(content)
	if match == "" {
		t.Fatalf("expected consistent IP replacement token in %q", content)
	}
	return match
}
