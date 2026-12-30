package sftptransport

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/idna"
)

// ProxySettings contains the effective values shared by both callers. Resolve
// casing before projecting these values into the Job's lowercase variables.
type ProxySettings struct {
	HTTP    string
	HTTPS   string
	NoProxy string
}

// ErrInvalidProxyURL identifies an invalid selected proxy URL.
var ErrInvalidProxyURL = errors.New("invalid proxy URL")

// ProxySettingsFromEnv resolves non-empty uppercase values before lowercase
// values. Both callers can pass os.Getenv or a test fixture providing values.
func ProxySettingsFromEnv(getenv func(string) string) ProxySettings {
	lookup := func(upper, lower string) string {
		if value := getenv(upper); value != "" {
			return value
		}
		return getenv(lower)
	}
	return ProxySettings{
		HTTP:    lookup("HTTP_PROXY", "http_proxy"),
		HTTPS:   lookup("HTTPS_PROXY", "https_proxy"),
		NoProxy: lookup("NO_PROXY", "no_proxy"),
	}
}

func (p ProxySettings) resolve(address string) (*url.URL, error) {
	raw := p.HTTPS
	if raw == "" {
		raw = p.HTTP
	}
	if raw == "" {
		return nil, nil
	}
	// Use the vendored matcher for NO_PROXY and loopback. Give it a valid
	// placeholder because it silently ignores malformed proxy URLs. Parse the
	// effective URL ourselves after an exclusion has been ruled out.
	matcher := (&httpproxy.Config{HTTPSProxy: "http://proxy.invalid", NoProxy: p.NoProxy}).ProxyFunc()
	selected, err := matcher(&url.URL{Scheme: "https", Host: address})
	if err != nil {
		return nil, operationError("proxy routing", errors.New("could not evaluate exclusions"))
	}
	if selected == nil {
		return nil, nil
	}
	return parseProxyURL(raw)
}

func parseProxyURL(raw string) (*url.URL, error) {
	invalid := operationError("proxy configuration", ErrInvalidProxyURL)
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	proxy, err := url.Parse(raw)
	if err != nil || proxy.Host == "" || strings.HasSuffix(proxy.Host, ":") {
		return nil, invalid
	}
	if (proxy.Path != "" && proxy.Path != "/") || proxy.RawQuery != "" || proxy.ForceQuery || proxy.Fragment != "" {
		return nil, invalid
	}
	if strings.Contains(proxy.Hostname(), ":") && !strings.HasPrefix(proxy.Host, "[") {
		return nil, invalid
	}
	port := proxy.Port()
	switch proxy.Scheme {
	case "http":
		if port == "" {
			port = "3128"
		}
	case "https":
		if port == "" {
			port = "3129"
		}
	default:
		return nil, invalid
	}
	address, err := hostAddress(proxy.Hostname(), port)
	if err != nil {
		return nil, invalid
	}
	if proxy.User != nil {
		password, _ := proxy.User.Password()
		isControl := func(r rune) bool { return r < 32 || r == 127 }
		if !validEncodedUserinfo(raw) || strings.ContainsFunc(proxy.User.Username(), isControl) || strings.ContainsFunc(password, isControl) {
			return nil, invalid
		}
	}
	proxy.Host = address
	return proxy, nil
}

func validEncodedUserinfo(raw string) bool {
	_, authority, _ := strings.Cut(raw, "://")
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority = authority[:end]
	}
	userinfo := authority[:strings.LastIndexByte(authority, '@')]
	username, password, _ := strings.Cut(userinfo, ":")
	// url.Parse has already checked percent escapes. Only unreserved URL
	// characters are accepted literally within each userinfo component.
	reserved := func(r rune) bool {
		alphanumeric := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
		return !alphanumeric && !strings.ContainsRune("-._~%", r)
	}
	return !strings.ContainsFunc(username, reserved) && !strings.ContainsFunc(password, reserved)
}

// NormalizeTarget returns the SFTP host and port used for both dialing and egress rules.
func NormalizeTarget(input string) (string, error) {
	host, port, err := net.SplitHostPort(input)
	if err != nil {
		host, port = input, "22"
		if strings.HasPrefix(input, "[") && strings.HasSuffix(input, "]") {
			host = input[1 : len(input)-1]
		}
	}
	if strings.HasPrefix(input, "[") {
		if _, err := netip.ParseAddr(host); err != nil {
			return "", operationError("target configuration", errors.New("invalid bracketed address"))
		}
	}
	address, err := hostAddress(host, port)
	if err != nil {
		return "", operationError("target configuration", err)
	}
	return address, nil
}

func hostAddress(host, port string) (string, error) {
	if number, err := strconv.ParseUint(port, 10, 16); err != nil || number == 0 {
		return "", errors.New("invalid port")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return net.JoinHostPort(addr.String(), port), nil
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil || ascii == "" || ascii == "." || strings.ContainsAny(ascii, "/\\:@%[] ") {
		return "", errors.New("invalid host")
	}
	return net.JoinHostPort(ascii, port), nil
}

// ProxyRoots loads the configured CA bundle. A nil PEM slice selects system roots.
func ProxyRoots(pem []byte) (*x509.CertPool, error) {
	if pem == nil {
		return nil, nil // TLS uses system roots when no bundle was configured.
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("configured CA bundle is empty or unusable")
	}
	return roots, nil
}

const maxProxyResponseHeader = 64 << 10

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
	writer io.Writer
}

func (c *bufferedConn) Read(p []byte) (int, error)  { return c.reader.Read(p) }
func (c *bufferedConn) Write(p []byte) (int, error) { return c.writer.Write(p) }

func connectProxy(ctx context.Context, dial dialFunc, proxy *url.URL, target string, roots *x509.CertPool) (net.Conn, error) {
	var authorization string
	for {
		conn, err := dialTCP(ctx, dial, proxy.Host)
		if err != nil {
			return nil, err
		}
		stream := conn
		if proxy.Scheme == "https" {
			tlsConn := tls.Client(conn, &tls.Config{
				ServerName: proxy.Hostname(),
				RootCAs:    roots,
				MinVersion: tls.VersionTLS12,
			})
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				_ = conn.Close()
				return nil, phaseError(ctx, "proxy TLS", err)
			}
			stream = tlsConn
		}

		limits := &io.LimitedReader{R: stream, N: maxProxyResponseHeader}
		reader := bufio.NewReader(limits)
		response, err := requestTunnel(stream, reader, target, authorization)
		if err != nil {
			_ = conn.Close()
			return nil, phaseError(ctx, "proxy CONNECT", err)
		}
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			// Continue through the same reader so bytes received with the
			// response header remain available to the SSH handshake.
			limits.N = math.MaxInt64
			return &bufferedConn{Conn: conn, reader: reader, writer: stream}, nil
		}
		_ = conn.Close() // Do not wait on an untrusted rejection response body.
		if response.StatusCode != http.StatusProxyAuthRequired {
			return nil, operationError("proxy CONNECT", fmt.Errorf("HTTP status %d", response.StatusCode))
		}
		if authorization != "" || proxy.User == nil {
			return nil, operationError("proxy authentication", errors.New("credentials rejected or unavailable"))
		}
		authorization, err = proxyAuthorization(response.Header.Values("Proxy-Authenticate"), proxy.User, target)
		if err != nil {
			return nil, err
		}
		// Open a fresh connection for the one authenticated retry. Proxies
		// can close a challenge response or leave a response body unread.
	}
}

func requestTunnel(stream io.Writer, reader *bufio.Reader, target, authorization string) (*http.Response, error) {
	request := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: target},
		Host:   target,
		Header: make(http.Header),
	}
	if authorization != "" {
		request.Header.Set("Proxy-Authorization", authorization)
	}
	if err := request.Write(stream); err != nil {
		return nil, err
	}
	return http.ReadResponse(reader, request)
}
