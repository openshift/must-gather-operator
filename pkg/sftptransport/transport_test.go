package sftptransport

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

func TestNormalizeTarget(t *testing.T) {
	for input, want := range map[string]string{
		"db":                "db:22",
		"sftp.example.test": "sftp.example.test:22", "sftp.example.test:2222": "sftp.example.test:2222",
		"192.0.2.10": "192.0.2.10:22", "[192.0.2.10]": "192.0.2.10:22", "2001:db8::2": "[2001:db8::2]:22",
		"[2001:db8::2]": "[2001:db8::2]:22", "[2001:db8::2]:2222": "[2001:db8::2]:2222",
	} {
		if got, err := NormalizeTarget(input); err != nil || got != want {
			t.Errorf("normalize %q to %q, got %q, %v", input, want, got, err)
		}
	}
	for _, input := range []string{"", "example.test:0", "example.test:bad", "bad host", "[example.test]", "[example.test]:2222", "host\r\n"} {
		if _, err := NormalizeTarget(input); err == nil {
			t.Errorf("accepted invalid target %q", input)
		}
	}
}

func TestConnectorClosesOnSetupFailure(t *testing.T) {
	t.Run("TCP errors preserve a safe timeout class", func(t *testing.T) {
		c := connector{dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, &net.DNSError{Err: "fixture private data", Name: "sensitive.test", IsTimeout: true}
		}}
		_, err := c.connect(t.Context(), Config{Target: "host.test"})
		if !errors.Is(err, os.ErrDeadlineExceeded) || strings.Contains(err.Error(), "private data") || strings.Contains(err.Error(), "sensitive.test") {
			t.Fatalf("expected sanitized timeout, got %v", err)
		}
	})
	t.Run("SSH errors close the TCP connection", func(t *testing.T) {
		client, peer := net.Pipe()
		defer peer.Close()
		c := connector{
			dial: func(context.Context, string, string) (net.Conn, error) { return client, nil },
			handshake: func(net.Conn, string, *ssh.ClientConfig) (*ssh.Client, error) {
				return nil, errors.New("fixture private data")
			},
		}
		_, err := c.connect(t.Context(), Config{Target: "host.test"})
		if err == nil || !strings.Contains(err.Error(), "SSH handshake") || strings.Contains(err.Error(), "private data") {
			t.Fatalf("expected sanitized handshake failure, got %v", err)
		}
		_ = peer.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("expected the failed handshake connection to be closed, got %v", err)
		}
	})
	t.Run("subsystem rejection closes SSH", func(t *testing.T) {
		address, done := serveSSHFixture(t, false, nil)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		_, err := Connect(ctx, fixtureConfig(address))
		if err == nil || !strings.Contains(err.Error(), "open subsystem") {
			t.Fatalf("expected subsystem failure, got %v", err)
		}
		waitForFixture(t, done)
	})
}

func fixtureConfig(address string) Config {
	return Config{Target: address, Username: "fixture-user", Password: "fixture-password"}
}

func serveSSHFixture(t *testing.T, enableSFTP bool, files *fixtureFiles, keyExchanges ...string) (string, <-chan struct{}) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	conf := &ssh.ServerConfig{PasswordCallback: func(meta ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
		if meta.User() != "fixture-user" || string(password) != "fixture-password" {
			return nil, errors.New("test authentication rejected")
		}
		return nil, nil
	}}
	conf.KeyExchanges = keyExchanges
	conf.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = listener.Close()
		waitForFixture(t, done)
	})
	go func() {
		defer close(done)
		wire, err := listener.Accept()
		if err != nil {
			return
		}
		defer wire.Close()
		conn, channels, requests, err := ssh.NewServerConn(wire, conf)
		if err != nil {
			return
		}
		defer conn.Close()
		go ssh.DiscardRequests(requests)
		for ch := range channels {
			channel, requests, err := ch.Accept()
			if err != nil {
				return
			}
			for req := range requests {
				accepted := req.Type == "subsystem" && enableSFTP
				if err := req.Reply(accepted, nil); err != nil {
					break
				}
				if accepted {
					server := sftp.NewRequestServer(channel, sftp.Handlers{
						FilePut: files, FileGet: files, FileCmd: files, FileList: files,
					})
					_ = server.Serve()
					_ = server.Close()
					break
				}
			}
			_ = channel.Close()
		}
	}()
	return listener.Addr().String(), done
}

func waitForFixture(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("SSH server connection did not close")
	}
}

func TestSFTPKeyExchangeOutsideFIPS(t *testing.T) {
	if fipsPolicyActive() {
		t.Skip("requires a non-FIPS runtime")
	}
	address, _ := serveSSHFixture(t, true, &fixtureFiles{}, ssh.KeyExchangeDH14SHA256)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	session, err := Connect(ctx, fixtureConfig(address))
	if err != nil {
		t.Fatalf("expected compatibility with group14 SHA-256: %v", err)
	}
	defer session.Close()
}

func TestSFTPKeyExchangeWithOpenSSLFIPSPolicy(t *testing.T) {
	// Set the policy signal after startup so this exercises SSH negotiation
	// independently of the toolchain and the host's OpenSSL configuration.
	t.Setenv("GOLANG_FIPS", "1")
	t.Run("reject group14 SHA-256", func(t *testing.T) {
		address, _ := serveSSHFixture(t, true, &fixtureFiles{}, ssh.KeyExchangeDH14SHA256)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		session, err := Connect(ctx, fixtureConfig(address))
		if err == nil {
			_ = session.Close()
			t.Fatal("expected the restricted SSH policy to reject group14 SHA-256")
		}
		if !strings.Contains(err.Error(), "SSH handshake") {
			t.Fatalf("expected SSH handshake failure, got %v", err)
		}
	})
	t.Run("accept ECDH P-256", func(t *testing.T) {
		address, _ := serveSSHFixture(t, true, &fixtureFiles{}, ssh.KeyExchangeECDHP256)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		session, err := Connect(ctx, fixtureConfig(address))
		if err != nil {
			t.Fatalf("expected the restricted SSH policy to accept ECDH P-256: %v", err)
		}
		defer session.Close()
	})
}

// fixtureFiles only grants write access. Closing the file consumes it
// immediately so successful upload cannot depend on separate metadata calls.
type fixtureFiles struct {
	mu         sync.Mutex
	data       []byte
	consumed   []byte
	path       string
	flags      sftp.FileOpenFlags
	writeError bool
	closeError bool
	openError  bool
	otherOps   int
	stall      func()
}

func (f *fixtureFiles) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.path, f.flags = r.Filepath, r.Pflags()
	if f.openError {
		return nil, os.ErrPermission
	}
	if f.flags.Trunc {
		f.data = f.data[:0]
	}
	return f, nil
}

func (f *fixtureFiles) WriteAt(p []byte, offset int64) (int, error) {
	if f.stall != nil {
		f.stall()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeError && offset == 32*1024 {
		return 0, errors.New("fixture private write error")
	}
	if end := int(offset) + len(p); end > len(f.data) {
		f.data = slices.Grow(f.data, end-len(f.data))[:end]
	}
	return copy(f.data[int(offset):], p), nil
}

func (f *fixtureFiles) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closeError {
		return errors.New("fixture private close error")
	}
	f.consumed, f.data = f.data, nil
	return nil
}

func (f *fixtureFiles) Filecmd(*sftp.Request) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.otherOps++
	return os.ErrPermission
}

func (f *fixtureFiles) Filelist(r *sftp.Request) (sftp.ListerAt, error) { return nil, f.Filecmd(r) }
func (f *fixtureFiles) Fileread(r *sftp.Request) (io.ReaderAt, error)   { return nil, f.Filecmd(r) }

func TestSFTPWireTransfer(t *testing.T) {
	data := bytes.Repeat([]byte("fixture bundle"), transferBufferSize/5)
	for _, tt := range []struct {
		name, wantPhase                   string
		openError, writeError, closeError bool
		stale                             bool
	}{
		{name: "immediate consumption"},
		{name: "replace longer stale archive", stale: true},
		{name: "open denied", openError: true, wantPhase: "open remote file"},
		{name: "failed packet inside a pipeline", writeError: true, wantPhase: "write remote file"},
		{name: "close failure", closeError: true, wantPhase: "close remote file"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			files := &fixtureFiles{
				openError: tt.openError, writeError: tt.writeError, closeError: tt.closeError,
			}
			if tt.stale {
				files.data = bytes.Repeat([]byte("x"), len(data)+writePacketSize)
			}
			address, _ := serveSSHFixture(t, true, files)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			session, err := Connect(ctx, fixtureConfig(address))
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			err = session.Upload("internal/case_run.tar.gz", bytes.NewReader(data), int64(len(data)))
			if tt.wantPhase != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantPhase) || strings.Contains(err.Error(), "fixture private") {
					t.Fatalf("wanted sanitized %s error, got %v", tt.wantPhase, err)
				}
			} else if err != nil {
				t.Fatalf("upload failed: %v", err)
			}
			files.mu.Lock()
			defer files.mu.Unlock()
			if files.path != "/internal/case_run.tar.gz" || files.flags != (sftp.FileOpenFlags{Write: true, Creat: true, Trunc: true}) {
				t.Errorf("unexpected remote open: %q %+v", files.path, files.flags)
			}
			if files.otherOps != 0 {
				t.Error("upload attempted to inspect or change the remote file outside the write handle")
			}
			if tt.wantPhase == "" && (files.data != nil || !bytes.Equal(files.consumed, data)) {
				t.Error("server did not consume the expected archive at close")
			}
		})
	}
}

func TestCancelPendingSFTPWrite(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	files := &fixtureFiles{data: make([]byte, 4), stall: func() { close(started); <-release }}
	address, _ := serveSSHFixture(t, true, files)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := Connect(ctx, fixtureConfig(address))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	done := make(chan error, 1)
	go func() { done <- session.Upload("case_run.tar.gz", strings.NewReader("data"), 4) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("write did not reach the fixture")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation during pending write, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not close the stalled SFTP session")
	}
}
