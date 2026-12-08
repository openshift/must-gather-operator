// Package sftptransport provides connection and transfer policy for SFTP
// preflight and upload. Callers own retry policy and local archive lifecycle.
package sftptransport

import (
	"context"
	"crypto/fips140"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// DefaultHost is the managed SFTP endpoint used when a caller omits a host.
const DefaultHost = "sftp.access.redhat.com"

// Config contains the connection inputs common to preflight and upload.
type Config struct {
	Target   string
	Username string
	Password string
	Proxy    ProxySettings
	// ProxyCAPEM is nil when system trust is selected. A configured bundle
	// must be supplied as a non-nil slice, even when its contents are empty.
	ProxyCAPEM []byte
	// TCPDialTimeout bounds a TCP dial. A zero value leaves timing to ctx.
	TCPDialTimeout time.Duration
}

// Session is one SFTP connection. Canceling the context passed to Connect
// closes the connection and interrupts in-flight protocol operations.
type Session struct {
	ctx       context.Context
	conn      net.Conn
	client    *sftp.Client
	closeOnce sync.Once
	closeErr  error
}

// Connect opens an SFTP session over SSH using cfg. Establishing the session
// is sufficient for preflight. The caller must close a successful session.
func Connect(ctx context.Context, cfg Config) (*Session, error) {
	dialer := net.Dialer{Timeout: cfg.TCPDialTimeout}
	return connector{dial: dialer.DialContext, handshake: openSSH}.connect(ctx, cfg)
}

type dialFunc func(context.Context, string, string) (net.Conn, error)

type connector struct {
	dial      dialFunc
	handshake func(net.Conn, string, *ssh.ClientConfig) (*ssh.Client, error)
}

func (c connector) connect(ctx context.Context, cfg Config) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, operationError("connect", err)
	}
	address, err := normalizeAddress(cfg.Target, "22")
	if err != nil {
		return nil, err
	}
	proxy, err := cfg.Proxy.resolve(address)
	if err != nil {
		return nil, err
	}
	roots, err := proxyRoots(cfg.ProxyCAPEM)
	if err != nil {
		return nil, err
	}

	var conn net.Conn
	if proxy == nil {
		conn, err = dialTCP(ctx, c.dial, address)
	} else {
		conn, err = connectProxy(ctx, c.dial, proxy, address, roots)
	}
	if err != nil {
		return nil, err
	}

	sshClient, err := c.handshake(conn, address, sshConfig(cfg))
	if err != nil {
		_ = conn.Close()
		return nil, phaseError(ctx, "SSH handshake", err)
	}
	sftpClient, err := sftp.NewClient(sshClient, sftp.MaxPacketChecked(writePacketSize))
	if err != nil {
		_ = sshClient.Close()
		return nil, phaseError(ctx, "open subsystem", err)
	}
	session := &Session{ctx: ctx, conn: conn, client: sftpClient}
	if err := ctx.Err(); err != nil {
		_ = session.Close()
		return nil, operationError("connect", err)
	}
	return session, nil
}

func sshConfig(cfg Config) *ssh.ClientConfig {
	client := &ssh.ClientConfig{
		User: cfg.Username,
		Auth: []ssh.AuthMethod{ssh.Password(cfg.Password)},
		// Preserve the existing managed SFTP endpoint's host-key policy.
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // #nosec G106
	}
	if fipsBuild || fips140.Enabled() {
		// The vendored SSH defaults can negotiate X25519 and use GCM with
		// caller-supplied nonces. Both fail in strict Go FIPS mode.
		client.Config = ssh.Config{
			KeyExchanges: []string{ssh.KeyExchangeECDHP256, ssh.KeyExchangeECDHP384, ssh.KeyExchangeECDHP521},
			Ciphers:      []string{ssh.CipherAES128CTR, ssh.CipherAES192CTR, ssh.CipherAES256CTR},
			MACs:         []string{ssh.HMACSHA256ETM, ssh.HMACSHA512ETM, ssh.HMACSHA256, ssh.HMACSHA512},
		}
		client.HostKeyAlgorithms = []string{
			ssh.CertAlgoRSASHA256v01, ssh.CertAlgoRSASHA512v01,
			ssh.CertAlgoECDSA256v01, ssh.CertAlgoECDSA384v01, ssh.CertAlgoECDSA521v01,
			ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521,
			ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512,
		}
	}
	return client
}

func openSSH(conn net.Conn, address string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	sshConn, chans, reqs, err := ssh.NewClientConn(conn, address, cfg)
	if err != nil {
		return nil, err
	}
	return ssh.NewClient(sshConn, chans, reqs), nil
}

// Close shuts down the connection. It may be called more than once.
func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		// Close the wire first so shutdown cannot wait for a remote SSH reply.
		if err := s.conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			s.closeErr = phaseError(s.ctx, "close session", err)
		}
		_ = s.client.Close()
	})
	return s.closeErr
}

type contextConn struct {
	net.Conn
	stop func() bool
}

func (c *contextConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func dialTCP(ctx context.Context, dial dialFunc, address string) (net.Conn, error) {
	conn, err := dial(ctx, "tcp", address)
	if err != nil {
		return nil, phaseError(ctx, "TCP dial", err)
	}
	return &contextConn{Conn: conn, stop: context.AfterFunc(ctx, func() { _ = conn.Close() })}, nil
}

func operationError(phase string, cause error) error {
	return fmt.Errorf("SFTP %s: %w", phase, cause)
}

// phaseError preserves safe failure classes instead of exposing network, file
// or peer error text. In particular, a proxy can echo authorization headers.
func phaseError(ctx context.Context, phase string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return operationError(phase, ctxErr)
	}
	var networkErr net.Error
	var dnsErr *net.DNSError
	switch {
	case errors.Is(err, context.Canceled):
		return operationError(phase, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return operationError(phase, context.DeadlineExceeded)
	case errors.As(err, &networkErr) && networkErr.Timeout():
		return operationError(phase, os.ErrDeadlineExceeded)
	case errors.As(err, &dnsErr):
		return operationError(phase, errors.New("name resolution failed"))
	case errors.Is(err, syscall.ECONNREFUSED):
		return operationError(phase, syscall.ECONNREFUSED)
	case errors.Is(err, os.ErrPermission):
		return operationError(phase, os.ErrPermission)
	case errors.Is(err, io.ErrUnexpectedEOF):
		return operationError(phase, io.ErrUnexpectedEOF)
	case errors.Is(err, io.ErrShortWrite):
		return operationError(phase, io.ErrShortWrite)
	case errors.Is(err, io.ErrNoProgress):
		return operationError(phase, io.ErrNoProgress)
	default:
		return operationError(phase, errors.New("operation failed"))
	}
}
