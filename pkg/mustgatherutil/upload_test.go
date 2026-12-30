package mustgatherutil

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/openshift/must-gather-operator/pkg/sftptransport"
)

type uploadTestSession struct {
	send   func(string, io.Reader, int64) error
	closed bool
}

func (s *uploadTestSession) Upload(path string, data io.Reader, size int64) error {
	return s.send(path, data, size)
}

func (s *uploadTestSession) Close() error {
	s.closed = true
	return nil
}

func uploadTestInputs(t *testing.T) (map[string]string, func(string) string) {
	t.Helper()
	source, workspace := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(source, "gather.log"), "diagnostic data")
	env := map[string]string{
		"must_gather_output": source, "must_gather_upload": workspace,
		"caseid": "123", "username": "example-user", "password": "fixture-password", "FILENAME_PREFIX": "must-gather.run",
	}
	return env, func(key string) string { return env[key] }
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func uploadTestArchive(env map[string]string) string {
	return filepath.Join(env["must_gather_upload"], env["FILENAME_PREFIX"]+".tar.gz")
}

func TestUploadUsesFinalizedArchive(t *testing.T) {
	for _, tc := range []struct{ name, internal, remote, host string }{
		{"external default", "", "123_must-gather.run.tar.gz", ""},
		{"internal configured host", "true", "example-user/123_must-gather.run.tar.gz", "sftp.example.test:2222"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, lookup := uploadTestInputs(t)
			env["host"], env["internal_user"] = tc.host, tc.internal
			env["HTTPS_PROXY"], env["https_proxy"], env["no_proxy"] = "https://proxy.example.test", "ignored", "localhost"
			var output, diagnostics bytes.Buffer
			var connected bool
			client := &uploadTestSession{send: func(path string, data io.Reader, size int64) error {
				if path != tc.remote {
					t.Fatalf("unexpected remote name %q", path)
				}
				archive, err := io.ReadAll(data)
				if err != nil || size <= 0 || int64(len(archive)) != size {
					t.Fatalf("invalid archive size %d: %v", size, err)
				}
				entries := readUploadArchive(t, bytes.NewReader(archive))
				expectedName := archiveRootName(env["must_gather_output"]) + "/gather.log"
				if entries[expectedName].contents != "diagnostic data" {
					t.Fatalf("unexpected archive contents: %v", entries)
				}
				if tc.internal == "true" {
					// Successful cleanup is idempotent if the local archive is already gone.
					if err := os.Remove(uploadTestArchive(env)); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}}
			deps := uploadDependencies{connect: func(_ context.Context, cfg sftptransport.Config) (uploadSession, error) {
				connected = true
				if _, err := os.Stat(uploadTestArchive(env)); err != nil {
					t.Fatalf("before connect, expected a complete local archive: %v", err)
				}
				wantHost := tc.host
				if wantHost == "" {
					wantHost = "sftp.access.redhat.com"
				}
				if cfg.Target != wantHost || cfg.Proxy.HTTPS != "https://proxy.example.test" || cfg.Proxy.NoProxy != "localhost" || cfg.ProxyCAPEM != nil || cfg.TCPDialTimeout != 0 {
					t.Fatal("unexpected transport configuration")
				}
				return client, nil
			}}
			code := runUpload(t.Context(), nil, lookup, &output, &diagnostics, deps)
			if code != 0 || diagnostics.Len() != 0 || !strings.Contains(output.String(), "Successfully uploaded") || !connected || !client.closed {
				t.Fatalf("unexpected upload outcome %d, output %q, diagnostics %q", code, output.String(), diagnostics.String())
			}
			if _, err := os.Stat(uploadTestArchive(env)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("archive cleanup failed: %v", err)
			}
		})
	}
}

func TestUploadFailureRetainsReadableArchive(t *testing.T) {
	for _, tc := range []struct {
		name       string
		connectErr error
		transfer   error
	}{
		{name: "connect denied", connectErr: errors.New("connection failed")},
		{name: "remote open rejected", transfer: os.ErrPermission},
		{name: "interrupted", transfer: context.Canceled},
		{name: "short write", transfer: io.ErrShortWrite},
		{name: "close failed", transfer: errors.New("remote close failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, lookup := uploadTestInputs(t)
			var output, diagnostics bytes.Buffer
			client := &uploadTestSession{send: func(string, io.Reader, int64) error { return tc.transfer }}
			deps := uploadDependencies{connect: func(context.Context, sftptransport.Config) (uploadSession, error) {
				if tc.connectErr != nil {
					return nil, tc.connectErr
				}
				return client, nil
			}}
			if code := runUpload(t.Context(), nil, lookup, &output, &diagnostics, deps); code == 0 ||
				strings.Contains(output.String(), "Successfully uploaded") || !strings.Contains(diagnostics.String(), "Upload failed") {
				t.Fatalf("unexpected upload outcome %d, output %q, diagnostics %q", code, output.String(), diagnostics.String())
			}
			file, err := os.Open(uploadTestArchive(env))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if entries := readUploadArchive(t, file); len(entries) != 2 {
				t.Fatalf("expected complete retained archive, got %v", entries)
			}
			if tc.connectErr == nil && !client.closed {
				t.Fatal("session was not closed")
			}
		})
	}
}

func TestUploadDoesNotConnectWithoutFinalizedArchive(t *testing.T) {
	for _, scenario := range []string{"missing input", "publish failure", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			env, lookup := uploadTestInputs(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch scenario {
			case "missing input":
				env["must_gather_output"] = filepath.Join(env["must_gather_output"], "missing")
			case "publish failure":
				if err := os.Mkdir(uploadTestArchive(env), 0o700); err != nil {
					t.Fatal(err)
				}
			case "canceled":
				cancel()
			}
			var diagnostics bytes.Buffer
			if code := runUpload(ctx, nil, lookup, io.Discard, &diagnostics, uploadDependencies{}); code == 0 || !strings.Contains(diagnostics.String(), "Archive creation failed") {
				t.Fatalf("expected archive failure, exit %d, diagnostics %q", code, diagnostics.String())
			}
			if matches, err := filepath.Glob(filepath.Join(env["must_gather_upload"], ".*.tar.gz-*")); err != nil || len(matches) != 0 {
				t.Fatalf("temporary archive left after failure: %v, %v", matches, err)
			}
		})
	}
}

func TestUploadRejectsUnsafeNamesAndPartialCredentials(t *testing.T) {
	for _, tc := range []struct{ key, value, want string }{
		{"FILENAME_PREFIX", "", "invalid archive filename"},
		{"FILENAME_PREFIX", "../outside", "invalid archive filename"},
		{"FILENAME_PREFIX", "a\nlog", "invalid archive filename"},
		{"caseid", "not/a/component", "invalid archive filename"},
		{"password", "", "requires caseid, username and password"},
	} {
		env, lookup := uploadTestInputs(t)
		env[tc.key] = tc.value
		var diagnostics bytes.Buffer
		if code := runUpload(t.Context(), nil, lookup, io.Discard, &diagnostics, uploadDependencies{}); code != 1 || !strings.Contains(diagnostics.String(), tc.want) {
			t.Fatalf("unexpected validation result for %s: exit %d, %q", tc.key, code, diagnostics.String())
		}
	}
}

func TestUploadConfiguredTrustFailureRetainsArchive(t *testing.T) {
	for _, existing := range []bool{true, false} {
		env, lookup := uploadTestInputs(t)
		caPath := filepath.Join(t.TempDir(), "ca-bundle.crt")
		if existing {
			writeTestFile(t, caPath, "")
		}
		var diagnostics bytes.Buffer
		var called bool
		deps := uploadDependencies{connect: func(_ context.Context, cfg sftptransport.Config) (uploadSession, error) {
			called = true
			if cfg.ProxyCAPEM == nil || len(cfg.ProxyCAPEM) != 0 {
				t.Fatal("an empty configured bundle must remain distinct from system trust")
			}
			return nil, errors.New("invalid trust")
		}}
		if code := runUpload(t.Context(), []string{"--trusted-ca-bundle", caPath}, lookup, io.Discard, &diagnostics, deps); code != 1 || called != existing {
			t.Fatalf("unavailable trust returned exit %d, connect %v, diagnostics %q", code, called, diagnostics.String())
		}
		if _, err := os.Stat(uploadTestArchive(env)); err != nil {
			t.Fatalf("archive was not retained: %v", err)
		}
	}
}

func TestUploadObfuscationModesAndLogs(t *testing.T) {
	for _, tc := range []struct {
		name            string
		local, partial  bool
		copyFails       bool
		cancel          bool
		childCode, exit int
	}{
		{name: "local only", local: true},
		{name: "upload cleaned contents"},
		{name: "local job with partial credentials", local: true, partial: true, exit: 1},
		{name: "child failed", childCode: 7, exit: 7},
		{name: "canceled during child execution", cancel: true, exit: 1},
		{name: "child succeeded but log persistence failed", copyFails: true, exit: 1},
		{name: "child status wins over log persistence failure", childCode: 7, copyFails: true, exit: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, lookup := uploadTestInputs(t)
			env["obfuscate"] = "true"
			env["obfuscate_config"] = filepath.Join(t.TempDir(), "sensitive config.yaml")
			if tc.local {
				delete(env, "caseid")
				delete(env, "username")
				if !tc.partial {
					delete(env, "password")
				}
				delete(env, "FILENAME_PREFIX")
			}
			cleaned := filepath.Join(env["must_gather_upload"], "cleaned")
			var output, diagnostics bytes.Buffer
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			deps := uploadDependencies{
				obfuscate: func(_ context.Context, args []string, logs io.Writer) (int, error) {
					want := []string{"obfuscate", "--input", env["must_gather_output"], "--output", cleaned, "--config", env["obfuscate_config"], "-v=3"}
					if !reflect.DeepEqual(args, want) {
						t.Fatalf("unexpected obfuscation arguments: %q", args)
					}
					if _, err := io.WriteString(logs, "combined child log\n"); err != nil {
						t.Fatal(err)
					}
					writeTestFile(t, filepath.Join(cleaned, "redacted.log"), "obfuscated contents")
					if tc.copyFails {
						if err := os.Mkdir(filepath.Join(cleaned, "obfuscation.log"), 0o700); err != nil {
							t.Fatal(err)
						}
					}
					if tc.cancel {
						cancel()
					}
					return tc.childCode, nil
				},
			}
			if tc.exit == 0 && !tc.local {
				deps.connect = func(context.Context, sftptransport.Config) (uploadSession, error) {
					return &uploadTestSession{send: func(_ string, src io.Reader, _ int64) error {
						entries := readUploadArchive(t, src)
						base := archiveRootName(cleaned)
						if entries[base+"/redacted.log"].contents != "obfuscated contents" || entries[base+"/obfuscation.log"].contents != "combined child log\n" || len(entries) != 3 {
							t.Fatalf("unexpected cleaned archive: %v", entries)
						}
						return nil
					}}, nil
				}
			}
			if code := runUpload(ctx, nil, lookup, &output, &diagnostics, deps); code != tc.exit {
				t.Fatalf("exit = %d, want %d, output %q, diagnostics %q", code, tc.exit, output.String(), diagnostics.String())
			}
			if !strings.Contains(output.String(), "combined child log") {
				t.Fatal("combined log missing from console")
			}
			logs := []string{filepath.Join(env["must_gather_upload"], "obfuscation.log")}
			if !tc.copyFails {
				logs = append(logs, filepath.Join(cleaned, "obfuscation.log"))
			}
			for _, log := range logs {
				if content, err := os.ReadFile(log); err != nil || string(content) != "combined child log\n" {
					t.Fatalf("could not verify log %q: %v", log, err)
				}
			}
			if matches, err := filepath.Glob(filepath.Join(env["must_gather_upload"], "*.tar.gz")); err != nil || len(matches) != 0 {
				t.Fatalf("unexpected archive: %v, %v", matches, err)
			}
		})
	}
}

type uploadArchiveEntry struct {
	header   tar.Header
	contents string
}

func readUploadArchive(t *testing.T, src io.Reader) map[string]uploadArchiveEntry {
	t.Helper()
	compressed, err := gzip.NewReader(src)
	if err != nil {
		t.Fatal(err)
	}
	defer compressed.Close()
	entries := make(map[string]uploadArchiveEntry)
	reader := tar.NewReader(compressed)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		contents, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(header.Name, "./"), "/")
		entries[name] = uploadArchiveEntry{header: *header, contents: string(contents)}
	}
	const maxFixturePadding = 1 << 20
	if count, err := io.Copy(io.Discard, io.LimitReader(compressed, maxFixturePadding)); err != nil || count == maxFixturePadding {
		t.Fatalf("invalid gzip finalization after %d bytes of trailing padding: %v", count, err)
	}
	return entries
}
