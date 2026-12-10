package mustgather

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/openshift/must-gather-operator/pkg/mustgatherutil"
	"github.com/openshift/must-gather-operator/pkg/sftptransport"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"k8s.io/utils/ptr"
)

func TestValidateSFTPWithRetry(t *testing.T) {
	rejected := errors.New("authentication rejected")
	for _, tc := range []struct {
		name     string
		attempts []error
		want     error
		cancel   bool
	}{
		{name: "success", attempts: []error{nil}},
		{name: "authentication rejected", attempts: []error{rejected}, want: rejected},
		{name: "connection refused", attempts: []error{syscall.ECONNREFUSED}, want: syscall.ECONNREFUSED},
		{name: "definite DNS failure", attempts: []error{&net.DNSError{Err: "no such host"}}},
		{name: "typed network timeout", attempts: []error{&net.DNSError{IsTimeout: true}, nil}},
		{name: "timeout exhausted", attempts: []error{os.ErrDeadlineExceeded, os.ErrDeadlineExceeded, os.ErrDeadlineExceeded}, want: os.ErrDeadlineExceeded},
		{name: "attempt deadline then success", attempts: []error{context.DeadlineExceeded, nil}},
		{name: "canceled during attempt", attempts: []error{context.DeadlineExceeded}, want: context.Canceled, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			originalDial := sftpDialFunc
			t.Cleanup(func() { sftpDialFunc = originalDial })
			var calls int
			sftpDialFunc = func(context.Context, sftptransport.Config) error {
				calls++
				if calls > len(tc.attempts) {
					t.Fatal("unexpected additional preflight attempt")
				}
				if tc.cancel {
					cancel()
				}
				return tc.attempts[calls-1]
			}
			want := tc.want
			if want == nil {
				want = tc.attempts[len(tc.attempts)-1]
			}
			err := validateSFTPWithRetry(ctx, logr.Discard(), sftptransport.Config{Target: "sftp.example.test"})
			if !errors.Is(err, want) || calls != len(tc.attempts) {
				t.Errorf("preflight returned %v after %d attempts, want %v after %d", err, calls, want, len(tc.attempts))
			}
		})
	}
}

func TestSharedPreflightCancellation(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	accepted := make(chan struct{})
	disconnected := make(chan struct{})
	go func() {
		defer close(disconnected)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		// Keep the SSH handshake waiting until preflight closes the connection.
		_, _ = io.Copy(io.Discard, conn)
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- checkSFTPConnection(ctx, sftptransport.Config{Target: listener.Addr().String()})
	}()
	select {
	case <-accepted:
	case <-ctx.Done():
		t.Fatal("preflight did not dial the fixture")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected canceled SSH setup, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("preflight did not return after cancel")
	}
	select {
	case <-disconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("preflight left the connection open")
	}
}

const sharedUploadFixtureEnv = "MGO_TEST_SHARED_UPLOAD_FIXTURE"

func TestPreflightAndNativeUploadThroughTrustedProxy(t *testing.T) {
	if os.Getenv(sharedUploadFixtureEnv) == "1" {
		args := os.Args[slices.Index(os.Args, "--")+1:]
		os.Exit(mustgatherutil.RunUpload(args))
	}

	const (
		target    = "sftp.example.test:2222"
		username  = "sftp-fixture"
		password  = "sftp-password"
		proxyUser = "fixture@test"
		proxyPass = "p:%"
		prefix    = "fixture-run"
	)
	destination := t.TempDir()
	hostKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(hostKey)
	if err != nil {
		t.Fatal(err)
	}
	var sshLogins atomic.Int32
	sshConfig := &ssh.ServerConfig{
		PasswordCallback: func(meta ssh.ConnMetadata, given []byte) (*ssh.Permissions, error) {
			if meta.User() != username || string(given) != password {
				return nil, errors.New("fixture authentication rejected")
			}
			sshLogins.Add(1)
			return nil, nil
		},
	}
	sshConfig.AddHostKey(signer)

	wantAuthorization := "Basic " + base64.StdEncoding.EncodeToString([]byte(proxyUser+":"+proxyPass))
	var proxyChallenges atomic.Int32
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodConnect || req.Host != target {
			t.Errorf("unexpected proxy request %s %q", req.Method, req.Host)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Header.Get("Proxy-Authorization") {
		case "":
			proxyChallenges.Add(1)
			w.Header().Set("Proxy-Authenticate", `Basic realm="fixture"`)
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		case wantAuthorization:
		default:
			t.Error("proxy credentials did not decode exactly once")
			w.WriteHeader(http.StatusForbidden)
			return
		}

		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		serveProxiedSFTPFixture(&proxyBannerConn{Conn: conn}, sshConfig, destination)
	}))
	defer proxy.Close()

	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL.User = url.UserPassword(proxyUser, proxyPass)
	t.Setenv("HTTPS_PROXY", proxyURL.String())
	t.Setenv("https_proxy", "https://unused.invalid:1")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("NO_PROXY", "excluded.example.test")
	t.Setenv("no_proxy", "sftp.example.test")

	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := sftptransport.Config{Target: target, Username: username, Password: password, Proxy: sftptransport.ProxySettingsFromEnv(os.Getenv)}
	if err := checkSFTPConnection(ctx, cfg); err == nil || !strings.Contains(err.Error(), "SFTP proxy TLS") {
		t.Fatalf("system roots unexpectedly trusted the fixture proxy: %v", err)
	}
	cfg.ProxyCAPEM = ca
	if err := checkSFTPConnection(ctx, cfg); err != nil {
		t.Fatalf("preflight through the shared TLS proxy: %v", err)
	}
	if entries, err := os.ReadDir(destination); err != nil || len(entries) != 0 {
		t.Fatalf("preflight should only open the subsystem: %v, %v", entries, err)
	}
	internalDirectory := filepath.Join(destination, username)
	if err := os.Mkdir(internalDirectory, 0o700); err != nil {
		t.Fatal(err)
	}

	mg := createMustGatherObjectWithUploadTarget()
	mg.Spec.UploadTarget.SFTP.Host = ptr.To(target)
	job := getJobTemplate("gather-image", "operator-image", *mg, "trusted-ca", prefix)
	uploader := findUploadContainerInJob(t, job)
	if len(uploader.Args) != 3 || uploader.Args[2] != "--trusted-ca-bundle="+trustedCABundlePath {
		t.Fatalf("expected configured mounted CA option, got %q", uploader.Args)
	}
	source, workspace := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "gather.log"), []byte("fixture diagnostic"), 0o600); err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(workspace, trustedCABundleKey)
	if err := os.WriteFile(caPath, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestPreflightAndNativeUploadThroughTrustedProxy$", "--", "--trusted-ca-bundle="+caPath) // #nosec G204 -- current test binary and fixture path
	cmd.Env = []string{sharedUploadFixtureEnv + "=1", "GODEBUG=" + os.Getenv("GODEBUG"), "GORACE=atexit_sleep_ms=0"}
	for _, env := range uploader.Env {
		if env.ValueFrom == nil {
			cmd.Env = append(cmd.Env, env.Name+"="+env.Value)
		}
	}
	cmd.Env = append(cmd.Env,
		"must_gather_output="+source, "must_gather_upload="+workspace,
		"username="+username, "password="+password,
	)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Successfully uploaded") {
		t.Fatalf("native upload through the shared TLS proxy: %v\n%s", err, out)
	}
	if proxyChallenges.Load() != 2 || sshLogins.Load() != 2 {
		t.Fatalf("expected both adapters to authenticate through the same proxy, got %d challenges and %d SSH logins", proxyChallenges.Load(), sshLogins.Load())
	}

	archiveName := mg.Spec.UploadTarget.SFTP.CaseID + "_" + prefix + ".tar.gz"
	memberName := strings.TrimPrefix(filepath.ToSlash(filepath.Join(source, "gather.log")), "/")
	checkFixtureArchive(t, filepath.Join(internalDirectory, archiveName), memberName)
	if _, err := os.Stat(filepath.Join(workspace, prefix+".tar.gz")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("native upload did not clean up after acknowledged transfer: %v", err)
	}
}

// proxyBannerConn puts the CONNECT response and first SSH banner in one write.
type proxyBannerConn struct {
	net.Conn
	started bool
}

func (c *proxyBannerConn) Write(p []byte) (int, error) {
	if c.started {
		return c.Conn.Write(p)
	}
	c.started = true
	const response = "HTTP/1.1 200 Connection Established\r\n\r\n"
	n, err := c.Conn.Write(append([]byte(response), p...))
	return max(0, n-len(response)), err
}

func serveProxiedSFTPFixture(conn net.Conn, cfg *ssh.ServerConfig, directory string) {
	server, channels, requests, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer server.Close()
	go ssh.DiscardRequests(requests)
	for ch := range channels {
		channel, requests, err := ch.Accept()
		if err != nil {
			return
		}
		for req := range requests {
			if req.Type != "subsystem" {
				_ = req.Reply(false, nil)
				continue
			}
			if err := req.Reply(true, nil); err != nil {
				break
			}
			files, err := sftp.NewServer(channel, sftp.WithServerWorkingDirectory(directory))
			if err == nil {
				_ = files.Serve()
				_ = files.Close()
			}
			break
		}
		_ = channel.Close()
	}
}

func checkFixtureArchive(t *testing.T, filename, memberName string) {
	t.Helper()
	file, err := os.Open(filename)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer compressed.Close()
	archive := tar.NewReader(compressed)
	found := false
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read uploaded tar: %v", err)
		}
		if header.Name != memberName {
			continue
		}
		if found {
			t.Fatalf("duplicate archive member %q", memberName)
		}
		data, err := io.ReadAll(archive)
		if err != nil || string(data) != "fixture diagnostic" {
			t.Fatalf("unexpected archived diagnostic contents: %q, %v", data, err)
		}
		found = true
	}
	// The small fixture reaches gzip EOF well before the trailing data limit.
	if bytesRead, err := io.CopyN(io.Discard, compressed, 1<<20); err != io.EOF {
		t.Fatalf("uploaded gzip trailer not validated after %d trailing bytes: %v", bytesRead, err)
	}
	if !found {
		t.Fatalf("missing archive member %q", memberName)
	}
}
