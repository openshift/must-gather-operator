package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestUploadDispatchWithoutManager(t *testing.T) {
	const child = "MGO_TEST_STANDALONE_UPLOAD"
	if os.Getenv(child) == "1" {
		os.Args = []string{os.Args[0], "upload", "--help"}
		main()
		t.Fatal("upload dispatch did not terminate the process")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestUploadDispatchWithoutManager$")
	cmd.Env = []string{child + "=1", "KUBECONFIG=" + t.TempDir() + "/missing-config"}
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "Usage of upload:") || !strings.Contains(string(output), "trusted-ca-bundle") {
		t.Fatalf("standalone dispatch failed: %v\n%s", err, output)
	}
}
