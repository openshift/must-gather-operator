package sftptransport

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProxyPolicyForBothCallers(t *testing.T) {
	for _, tc := range []struct {
		name, target, https, http, exclude, scheme, proxy string
	}{
		{name: "direct", target: "sftp.example.test:22"},
		{name: "HTTPS first with URL scheme controlling the wire", target: "sftp.example.test:22", https: "http://proxy.test", http: "ignored.test", scheme: "http", proxy: "proxy.test:3128"},
		{name: "TLS URL with default port", target: "sftp.example.test:22", https: "https://proxy.test", scheme: "https", proxy: "proxy.test:3129"},
		{name: "HTTP fallback and explicit port", target: "sftp.example.test:22", http: "proxy.test:8080", scheme: "http", proxy: "proxy.test:8080"},
		{name: "specific port excluded via both candidates", target: "sftp.example.test:2222", https: "secure.test", http: "fallback.test", exclude: "sftp.example.test:2222"},
		{name: "different port remains proxied", target: "sftp.example.test:22", http: "proxy.test", exclude: "sftp.example.test:2222", scheme: "http", proxy: "proxy.test:3128"},
		{name: "IPv6 excluded", target: "[2001:db8::2]:22", http: "proxy.test", exclude: "2001:db8::/32"},
		{name: "implicit localhost", target: "localhost:22", http: "proxy.test"},
		{name: "implicit IPv4 loopback", target: "127.0.0.2:22", http: "proxy.test"},
		{name: "implicit IPv6 loopback", target: "[::1]:22", https: "proxy.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controllerEnv := map[string]string{
				"HTTPS_PROXY": tc.https, "HTTP_PROXY": tc.http, "NO_PROXY": tc.exclude,
			}
			// When both spellings are present the operator must project
			// the effective uppercase value into the lowercase Job input.
			if tc.https != "" {
				controllerEnv["https_proxy"] = "wrong.example.test"
			}
			if tc.http != "" {
				controllerEnv["http_proxy"] = "wrong.example.test"
			}
			if tc.exclude != "" {
				controllerEnv["no_proxy"] = "wrong.example.test"
			}
			controller := ProxySettingsFromEnv(func(key string) string { return controllerEnv[key] })
			uploadEnv := map[string]string{"https_proxy": controller.HTTPS, "http_proxy": controller.HTTP, "no_proxy": controller.NoProxy}
			job := ProxySettingsFromEnv(func(key string) string { return uploadEnv[key] })

			for _, settings := range []ProxySettings{controller, job} {
				proxy, err := settings.resolve(tc.target)
				if err != nil {
					t.Fatal(err)
				}
				if tc.proxy == "" {
					if proxy != nil {
						t.Fatalf("expected direct route, got %s", proxy.Redacted())
					}
				} else if proxy == nil || proxy.Host != tc.proxy || proxy.Scheme != tc.scheme {
					t.Fatalf("expected %s proxy at %s", tc.scheme, tc.proxy)
				}
			}
		})
	}
}

func TestProxyURLValidationAndRedaction(t *testing.T) {
	proxy, err := parseProxyURL("https://u%40example.test:p%40%3A%2520@[2001:db8::2]:8443")
	if err != nil {
		t.Fatal(err)
	}
	password, _ := proxy.User.Password()
	if proxy.Host != "[2001:db8::2]:8443" || proxy.User.Username() != "u@example.test" || password != "p@:%20" {
		t.Fatal("userinfo or IPv6 address not decoded as expected")
	}
	for _, raw := range []string{
		"socks5://u:private@proxy.test", "http://u:private%XX@proxy.test", "http://u:private%0a@proxy.test",
		"http://u:private:unescaped@proxy.test", "http://u:private@unescaped@proxy.test", "http://u:private!@proxy.test",
		"http://u:private@proxy.test:", "http://u:private@proxy.test:0", "http://u:private@proxy.test:65536",
		"http://u:private@proxy.test:port", "http://u:private@", "https://2001:db8::2:3129",
		"http://u:private@proxy.test/path", "http://u:private@proxy.test?option=value", "http://u:private@proxy.test#fragment",
	} {
		selected, err := (ProxySettings{HTTPS: raw, HTTP: "fallback.test"}).resolve("sftp.example.test:22")
		if err == nil || selected != nil || !strings.Contains(err.Error(), "invalid proxy URL") ||
			strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), raw) {
			t.Fatalf("malformed proxy must fail with a sanitized error, got %v", err)
		}
	}
}

func TestProxyCONNECTAuthenticationAndBufferedBytes(t *testing.T) {
	for _, tc := range []struct{ name, challenge, auth string }{
		{"Basic", `Basic realm="test"`, "Basic " + base64.StdEncoding.EncodeToString([]byte("test-user:p@:%20"))},
		{"Digest", `Basic realm="test", Digest realm="test", nonce="nonce", algorithm=SHA-256, qop="auth"`, "Digest "},
		{"prohibited Digest", `Basic realm="test", Digest realm="test", nonce="nonce", algorithm=SHA-1`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodConnect || r.Host != "sftp.test:22" || r.RequestURI != "sftp.test:22" {
					t.Error("expected authority-form CONNECT")
				}
				if calls.Add(1) == 1 {
					if r.Header.Get("Proxy-Authorization") != "" {
						t.Error("sent credentials before negotiating proxy authentication")
					}
					w.Header().Set("Proxy-Authenticate", tc.challenge)
					w.WriteHeader(http.StatusProxyAuthRequired)
					return
				}
				if !strings.HasPrefix(r.Header.Get("Proxy-Authorization"), tc.auth) {
					t.Error("unexpected authorization")
				}
				writeTunnel(t, w)
			}))
			defer server.Close()
			proxy, err := parseProxyURL(strings.Replace(server.URL, "://", "://test-user:p%40%3A%2520@", 1))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			conn, err := connectProxy(ctx, (&net.Dialer{}).DialContext, proxy, "sftp.test:22", nil)
			if tc.auth == "" {
				if err == nil || conn != nil || calls.Load() != 1 || !strings.Contains(err.Error(), "no permitted Digest") {
					t.Fatalf("expected prohibited Digest to stop without retrying with Basic, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if data, err := io.ReadAll(conn); err != nil || string(data) != "test banner\r\n" || calls.Load() != 2 {
				t.Fatalf("failed to preserve CONNECT bytes: %q, %v", data, err)
			}
		})
	}
}

func writeTunnel(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	conn, buffer, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	defer conn.Close()
	if _, err := fmt.Fprint(buffer, "HTTP/1.1 200 Connection Established\r\n\r\ntest banner\r\n"); err != nil {
		t.Error(err)
	}
	if err := buffer.Flush(); err != nil {
		t.Error(err)
	}
}

func TestHTTPSProxyTrustAndHostname(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeTunnel(t, w) }))
	defer server.Close()
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	roots, err := proxyRoots(certificate)
	if err != nil {
		t.Fatal(err)
	}
	for _, pem := range [][]byte{{}, []byte("invalid cert material")} {
		if roots, err := proxyRoots(pem); roots != nil || err == nil || strings.Contains(err.Error(), string(pem)) && len(pem) > 0 {
			t.Fatal("configured invalid trust must fail without falling back or disclosing the bundle")
		}
	}
	proxy, err := parseProxyURL(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, err := connectProxy(ctx, (&net.Dialer{}).DialContext, proxy, "sftp.test:22", roots)
	if err != nil {
		t.Fatalf("configured proxy trust failed: %v", err)
	}
	defer conn.Close()
	if data, err := io.ReadAll(conn); err != nil || string(data) != "test banner\r\n" {
		t.Fatalf("unexpected TLS tunnel data: %q, %v", data, err)
	}
	if _, err := connectProxy(ctx, (&net.Dialer{}).DialContext, proxy, "sftp.test:22", nil); err == nil || !strings.Contains(err.Error(), "proxy TLS") {
		t.Fatal("untrusted certificate must fail in TLS")
	}
	wireAddress := proxy.Host
	proxy.Host = "wrong-proxy.test:" + proxy.Port()
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, wireAddress)
	}
	if _, err := connectProxy(ctx, dial, proxy, "sftp.test:22", roots); err == nil || !strings.Contains(err.Error(), "proxy TLS") {
		t.Fatal("hostname mismatch must fail in TLS")
	}
}

func TestCancelPendingProxyCONNECT(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()
	_ = peer.SetDeadline(time.Now().Add(3 * time.Second))
	proxy, err := parseProxyURL("proxy.test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dial := func(context.Context, string, string) (net.Conn, error) { return client, nil }
	done := make(chan error, 1)
	go func() {
		_, err := connectProxy(ctx, dial, proxy, "sftp.test:22", nil)
		done <- err
	}()
	if _, err := http.ReadRequest(bufio.NewReader(peer)); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected canceled CONNECT, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not interrupt CONNECT read")
	}
}
