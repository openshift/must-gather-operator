package upload

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestUploadSFTPDestination(t *testing.T) {
	script, err := filepath.Abs("../../build/bin/upload")
	if err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	const sshpass = "#!/bin/sh\nprintf '%s\\n' \"$@\" > sshpass-args\n"
	if err := os.WriteFile(filepath.Join(binDir, "sshpass"), []byte(sshpass), 0o700); err != nil {
		t.Fatal(err)
	}
	path := binDir + string(os.PathListSeparator) + os.Getenv("PATH")

	hosts := []struct {
		name string
		host string
		want string
	}{
		{name: "bare IPv6", host: "2001:db8::10", want: "[2001:db8::10]"},
		{name: "bracketed IPv6", host: "[2001:db8::10]", want: "[2001:db8::10]"},
		{name: "IPv4", host: "192.0.2.10", want: "192.0.2.10"},
		{name: "single-label hostname", host: "db", want: "db"},
		{name: "DNS hostname", host: "sftp.example.test", want: "sftp.example.test"},
		{name: "default host", want: "sftp.access.redhat.com"},
	}
	modes := []struct {
		name string
		env  string
		args []string
	}{
		{name: "direct", args: []string{"-b", "-"}},
		{
			name: "HTTP proxy",
			env:  "http_proxy=http://proxy.example.test:3128",
			args: []string{"-o ProxyCommand nc --proxy proxy.example.test:3128 --proxy-type http %h %p"},
		},
		{
			name: "HTTPS proxy",
			env:  "https_proxy=https://proxy.example.test:3129",
			args: []string{"-o ProxyCommand https-proxy-connect-util %h %p"},
		},
	}

	for _, host := range hosts {
		for _, mode := range modes {
			t.Run(host.name+"/"+mode.name, func(t *testing.T) {
				workDir := t.TempDir()
				for _, dir := range []string{"gather", "upload"} {
					if err := os.Mkdir(filepath.Join(workDir, dir), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(workDir, "gather", "must-gather.log"), []byte("fixture\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				cmd := exec.CommandContext(t.Context(), "bash", script)
				cmd.Dir = workDir
				cmd.Env = []string{
					"PATH=" + path,
					"username=test-user",
					"password=test-password",
					"caseid=01234567",
					"internal_user=false",
					"must_gather_output=gather",
					"must_gather_upload=upload",
				}
				if host.host != "" {
					cmd.Env = append(cmd.Env, "host="+host.host)
				}
				if mode.env != "" {
					cmd.Env = append(cmd.Env, mode.env)
				}
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("uploader failed: %v\n%s", err, output)
				}

				recorded, err := os.ReadFile(filepath.Join(workDir, "sshpass-args"))
				if err != nil {
					t.Fatalf("read sshpass arguments: %v", err)
				}
				got := strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n")
				want := append(slices.Clone(mode.args), "test-user@"+host.want)
				if len(got) < len(want) || !slices.Equal(got[len(got)-len(want):], want) {
					t.Errorf("sshpass arguments %q, want suffix %q", got, want)
				}
			})
		}
	}
}
