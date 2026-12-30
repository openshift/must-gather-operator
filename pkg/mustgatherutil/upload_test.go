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
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestUploadObfuscateCommand lets the upload script invoke the real cleaner
// through the test binary without an installed operator image.
func TestUploadObfuscateCommand(t *testing.T) {
	if flag.Arg(0) != "obfuscate" {
		return
	}
	if RunObfuscate(flag.Args()[1:]) != 0 {
		t.Fatal("obfuscation failed")
	}
}

func TestUploadArchive(t *testing.T) {
	const (
		ip      = "192.0.2.47"
		mac     = "02:00:00:00:01:23"
		name    = "node-" + ip + ".txt"
		payload = "IP " + ip + " peer " + ip + " MAC " + mac + "\n"
	)
	for _, tc := range []struct {
		name                  string
		pvc, custom, disabled bool
	}{
		{name: "gather on reused PVC", pvc: true},
		{name: "separate source PVC"},
		{name: "custom IP-only rules", custom: true},
		{name: "obfuscation disabled", disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage := t.TempDir()
			input := t.TempDir()
			if tc.pvc {
				input = filepath.Join(stage, "raw")
				for _, dir := range []string{input, filepath.Join(stage, "cleaned"), filepath.Join(stage, "reports")} {
					if err := os.Mkdir(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				for _, file := range []string{"cleaned/report.yaml", "cleaned/obfuscation.log", "reports/old.log", "obfuscation.log"} {
					writeObfuscateTestFile(t, stage, file, "stale-private-value")
				}
			}
			writeObfuscateTestFile(t, input, name, payload)
			link := filepath.Join(input, "latest")
			if err := os.Symlink(name, link); err != nil {
				t.Fatal(err)
			}
			config := obfuscateDefaultConfigPath()
			if tc.custom {
				config = filepath.Join(stage, "config.yaml")
				writeObfuscateTestFile(t, stage, "config.yaml", obfuscateIPOnlyConfig)
			}

			archive := filepath.Join(t.TempDir(), "received.tar.gz")
			logs, err := runUpload(input, stage, config, archive, !tc.disabled)
			if err != nil {
				t.Fatalf("upload failed: %v\n%s", err, logs)
			}
			batch := readObfuscateTestFile(t, archive+".batch")
			lines := strings.Split(strings.TrimSpace(batch), "\n")
			want := "put " + filepath.Join(stage, "sample.tar.gz") + " 123_sample.tar.gz"
			if len(lines) != 2 || lines[0] != want || strings.TrimSpace(lines[1]) != "bye" {
				t.Fatalf("unexpected SFTP batch: %q", batch)
			}
			if target, err := os.Readlink(link); err != nil || target != name {
				t.Fatalf("raw symlink changed: target %q, err %v", target, err)
			}
			// Verbose tar listings include link targets, which are absent from file contents.
			names, err := exec.Command("tar", "-tvzf", archive).Output()
			if err != nil {
				t.Fatal(err)
			}
			contents, err := exec.Command("tar", "-xOzf", archive).Output()
			if err != nil {
				t.Fatal(err)
			}
			if tc.disabled {
				if !strings.Contains(string(names), "latest -> "+name) || string(contents) != payload {
					t.Fatal("unobfuscated archive changed")
				}
				return
			}
			if strings.Contains(string(names), "/latest") {
				t.Error("raw symlink was included in the obfuscated archive")
			}
			if _, err := os.Lstat(filepath.Join(stage, "cleaned", "latest")); !os.IsNotExist(err) {
				t.Errorf("expected symlink to be omitted from cleaned output, lstat error: %v", err)
			}
			shared := string(names) + string(contents) + string(logs)
			for _, forbidden := range []string{ip, "report.yaml", "obfuscation.log", "stale-private-value"} {
				if strings.Contains(shared, forbidden) {
					t.Errorf("found private value %q in archive or upload logs", forbidden)
				}
			}
			token := extractObfuscateConsistentIPToken(t, string(contents))
			if !strings.Contains(string(names), "node-"+token+".txt") || !strings.Contains(string(contents), "IP "+token+" peer "+token) {
				t.Fatal("expected consistent IP replacement in filenames and contents")
			}
			if tc.custom {
				if !strings.Contains(string(contents), mac) {
					t.Fatal("IP-only config should preserve MAC addresses")
				}
			} else if strings.Contains(shared, mac) || !strings.Contains(string(contents), "MAC x-mac-") {
				t.Fatal("default config should obfuscate MAC addresses")
			}
			for _, file := range []string{"report.yaml", "obfuscation.log"} {
				if !strings.Contains(readObfuscateTestFile(t, filepath.Join(stage, "reports", file)), ip) {
					t.Errorf("missing original IP in private %s", file)
				}
			}
		})
	}
}

func TestUploadFailureSkipsTransfer(t *testing.T) {
	t.Run("standalone generated report without omissions", func(t *testing.T) {
		raw, reports, stage := t.TempDir(), t.TempDir(), t.TempDir()
		const mac = "02:00:00:00:01:23"
		writeObfuscateTestFile(t, raw, "node.txt", "IP 192.0.2.47 MAC "+mac+"\n")
		args := []string{"--input", raw, "--output", t.TempDir(), "--report-dir", reports, "--config", obfuscateDefaultConfigPath()}
		if rc := RunObfuscate(args); rc != 0 {
			t.Fatalf("generating report failed with exit code %d", rc)
		}
		report := readObfuscateTestFile(t, filepath.Join(reports, "report.yaml"))
		if !strings.Contains(report, mac) || strings.Contains(report, "omissions:") {
			t.Fatal("expected a real MAC mapping without an omissions field")
		}
		// Reprocessing this directory with IP-only rules would preserve the original MAC.
		writeObfuscateTestFile(t, stage, "config.yaml", obfuscateIPOnlyConfig)
		assertUploadRejected(t, reports, stage, filepath.Join(stage, "config.yaml"))
	})
	t.Run("cleaner failure", func(t *testing.T) {
		assertUploadRejected(t, t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "missing.yaml"))
	})
	t.Run("unsafe reports directory", func(t *testing.T) {
		input, stage := t.TempDir(), t.TempDir()
		if err := os.Symlink(input, filepath.Join(stage, "reports")); err != nil {
			t.Fatal(err)
		}
		assertUploadRejected(t, input, stage, obfuscateDefaultConfigPath())
	})

	legacy := []string{"cleaned/report.yaml", "cleaned/obfuscation.log"}
	for _, tc := range []struct {
		name       string
		files      []string
		compressed bool
	}{
		{name: "previous cleaned directory", files: legacy},
		{name: "interrupted run without report", files: []string{"reports/obfuscation.log"}},
		{name: "previous compressed bundle", files: legacy, compressed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, stage := t.TempDir(), t.TempDir()
			if tc.compressed {
				writeObfuscateTestArchive(t, filepath.Join(input, "previous.tar.gz"), tc.files...)
			} else {
				previous := filepath.Join(input, "previous")
				for _, name := range tc.files {
					if err := os.MkdirAll(filepath.Join(previous, filepath.Dir(name)), 0o700); err != nil {
						t.Fatal(err)
					}
					writeObfuscateTestFile(t, previous, name, "private path with MAC 02:00:00:00:01:23")
				}
			}
			writeObfuscateTestFile(t, stage, "config.yaml", obfuscateIPOnlyConfig)
			assertUploadRejected(t, input, stage, filepath.Join(stage, "config.yaml"))
		})
	}
}

func assertUploadRejected(t *testing.T, input, stage, config string) {
	t.Helper()
	writeObfuscateTestFile(t, input, "sample.txt", "IP 192.0.2.47\n")
	archive := filepath.Join(t.TempDir(), "received.tar.gz")
	if logs, err := runUpload(input, stage, config, archive, true); err == nil {
		t.Fatalf("expected staging or obfuscation to fail\n%s", logs)
	}
	if _, err := os.Stat(archive + ".batch"); !os.IsNotExist(err) {
		t.Fatalf("expected no SFTP invocation, batch stat error: %v", err)
	}
}

func runUpload(input, stage, config, archive string, enabled bool) ([]byte, error) {
	// Record every SFTP batch and capture the file named by the actual put command.
	cmd := exec.Command("bash", "-c", `
function /usr/local/bin/must-gather-operator { "$test_binary" -test.run='^TestUploadObfuscateCommand$' -- "$@"; }
function sshpass {
    local command src dst
    cat >> "$archive.batch"
    read -r command src dst < "$archive.batch"
    [[ "$command" == put && "$src" == "$must_gather_upload/sample.tar.gz" ]]
    cp -- "$src" "$archive"
}
source ../../build/bin/upload
`)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "test_binary=" + os.Args[0], "archive=" + archive,
		"must_gather_output=" + input, "must_gather_upload=" + stage, "obfuscate_config=" + config,
		"FILENAME_PREFIX=sample", "caseid=123", "username=test", "password=test", "host=test.invalid",
	}
	if enabled {
		cmd.Env = append(cmd.Env, "obfuscate=true")
	}
	return cmd.CombinedOutput()
}
