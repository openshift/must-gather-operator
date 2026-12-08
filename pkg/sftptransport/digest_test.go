package sftptransport

import (
	"crypto/fips140"
	"encoding/base64"
	"net/url"
	"strings"
	"testing"
)

func TestProxyAuthorization(t *testing.T) {
	user := url.UserPassword("test-user", "example@:%")
	const basic = `Basic realm="test"`
	tests := []struct {
		name    string
		headers []string
		prefix  string
		value   string
	}{
		{"basic", []string{basic}, "Basic ", base64.StdEncoding.EncodeToString([]byte("test-user:example@:%"))},
		{"SHA-256 preferred over Basic", []string{basic, `Digest realm="a,b", nonce="n", algorithm=SHA-256, qop="auth,auth-int"`}, "Digest ", `algorithm=SHA-256`},
		{"stronger challenge on same line", []string{`Digest realm="basic", nonce="n", algorithm=SHA-256, Digest realm="strong", nonce="n", algorithm=SHA-512-256-sess, qop="auth-int"`}, "Digest ", `algorithm=SHA-512-256-sess`},
		{"skip prohibited beside permitted", []string{`Digest realm="old", nonce="n", algorithm=SHA-1, Digest realm="new", nonce="n", algorithm=SHA-256`}, "Digest ", `realm="new"`},
		{"prefer SHA-256 to legacy Digest", []string{`Digest realm="old", nonce="n", algorithm=MD5, Digest realm="new", nonce="n", algorithm=SHA-256`}, "Digest ", `realm="new"`},
		{"prohibited with Basic", []string{basic + `, Digest realm="test", nonce="n", algorithm=SHA-1`}, "", "no permitted Digest"},
		{"malformed Digest cannot downgrade", []string{basic, `Digest realm="test", nonce="n", nonce="other", algorithm=SHA-256`}, "", "no permitted Digest"},
		{"unsupported scheme", []string{`Bearer realm="test"`}, "", "no usable authentication"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			auth, err := proxyAuthorization(tt.headers, user, "sftp.example.test:22")
			if tt.prefix == "" {
				if err == nil || !strings.Contains(err.Error(), tt.value) || auth != "" {
					t.Fatalf("expected sanitized authentication failure, got %v", err)
				}
				if strings.Contains(err.Error(), "example@:%") {
					t.Fatal("error included password")
				}
				return
			}
			if err != nil || !strings.HasPrefix(auth, tt.prefix) || !strings.Contains(auth, tt.value) {
				t.Fatalf("unexpected authentication choice: %v", err)
			}
		})
	}
}

func TestLegacyDigestCryptoPolicy(t *testing.T) {
	for _, algorithm := range []string{"", ", algorithm=MD5", ", algorithm=MD5-sess"} {
		challenge := `Digest realm="test", nonce="n"` + algorithm
		user := url.UserPassword("test-user", "fixture-password")
		auth, err := proxyAuthorization([]string{`Basic realm="test"`, challenge}, user, "sftp.example.test:22")
		if fipsBuild || fips140.Enabled() {
			if err == nil || auth != "" || !strings.Contains(err.Error(), "no permitted Digest") {
				t.Fatalf("FIPS must refuse legacy Digest even when Basic is offered: %v", err)
			}
		} else if err != nil || !strings.HasPrefix(auth, "Digest ") || !strings.Contains(auth, "algorithm=MD5") {
			t.Fatalf("non-FIPS builds can negotiate legacy Digest: %v", err)
		}
	}
}

func TestDigestResponseForCONNECT(t *testing.T) {
	challenge := parseChallenges(`Digest realm="proxy, realm", nonce="server-nonce", opaque="a\"b", algorithm=SHA-256, qop="auth-int,auth"`)
	if len(challenge) != 1 {
		t.Fatalf("expected one challenge, got %d", len(challenge))
	}
	digest := selectDigest(challenge[0])
	if digest.strength == 0 {
		t.Fatal("expected a usable Digest challenge")
	}
	// The expected response is based on RFC 7616's HA1, HA2 and response
	// formula with the authority-form CONNECT request target.
	auth := digest.authorization(url.UserPassword("test-user", "example@:%"), "example.test:22", "client-nonce")
	for _, field := range []string{
		`uri="example.test:22"`, `opaque="a\"b"`, `qop=auth`, `nc=00000001`,
		`response="c0cf55a9cc7c39a3446040adb007ffd9d1d83fd5e23127bc6a5976deb7a65eb2"`,
	} {
		if !strings.Contains(auth, field) {
			t.Errorf("expected field %q in Digest response", field)
		}
	}
	if strings.Contains(auth, "example@:%") {
		t.Fatal("Digest response included clear-text password")
	}
}
