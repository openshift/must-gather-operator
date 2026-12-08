//go:build e2e
// +build e2e

package e2e

import (
	"strings"
	"testing"
)

func TestSFTPArtifactLabelSelection(t *testing.T) {
	for _, tc := range []struct {
		filter       string
		artifactOnly bool
		invalid      bool
	}{
		{filter: ""},
		{filter: "SFTPArtifact", artifactOnly: true},
		{filter: "(sftpartifact)", artifactOnly: true},
		{filter: "/^SFTPArtifact$/", artifactOnly: true},
		{filter: "!unrelated"},
		{filter: "!SFTPArtifact"},
		{filter: "(SFTPArtifact", invalid: true},
	} {
		t.Run(tc.filter, func(t *testing.T) {
			got, err := selectsOnlySFTPArtifacts(tc.filter)
			if got != tc.artifactOnly || (err != nil) != tc.invalid {
				t.Fatalf("artifact-only = %v, error = %v, want %v, invalid = %v", got, err, tc.artifactOnly, tc.invalid)
			}
		})
	}
}

func TestSFTPArtifactPinnedImage(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name  string
		image string
		valid bool
	}{
		{name: "registry", image: "registry.example.com/test/sftp-verifier" + digest, valid: true},
		{name: "registry port and tag", image: "registry.example.com:5000/test/sftp-verifier:build-1" + digest, valid: true},
		{name: "IPv6 registry", image: "[2001:db8::1]:5000/test/sftp-verifier" + digest, valid: true},
		{name: "short name", image: "sftp-verifier" + digest, valid: true},
		{name: "URL scheme", image: "https://registry.example.com/test/sftp-verifier" + digest},
		{name: "bad registry port", image: "registry.example.com:port/test/sftp-verifier" + digest},
		{name: "empty component", image: "registry.example.com//sftp-verifier" + digest},
		{name: "uppercase repository", image: "registry.example.com/test/SFTP-verifier" + digest},
		{name: "invalid tag", image: "registry.example.com/test/sftp-verifier:" + digest},
		{name: "tag only", image: "registry.example.com/test/sftp-verifier:latest"},
		{name: "short digest", image: "registry.example.com/test/sftp-verifier@sha256:abcd"},
		{name: "missing repository", image: digest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := digestPinnedImage.MatchString(tc.image); got != tc.valid {
				t.Fatalf("reference valid = %v, want %v", got, tc.valid)
			}
		})
	}
}
