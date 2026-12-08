package sftptransport

import (
	"crypto/fips140"
	"os"
	"strings"
)

// fipsPolicyActive accounts for native Go FIPS and the Red Hat Go toolchain's
// OpenSSL mode, which uses GOLANG_FIPS or the Linux kernel FIPS flag.
func fipsPolicyActive() bool {
	if fips140.Enabled() || os.Getenv("GOLANG_FIPS") == "1" {
		return true
	}
	mode, err := os.ReadFile("/proc/sys/crypto/fips_enabled")
	if err != nil {
		// A missing flag is normal outside Linux FIPS hosts. If it exists but
		// cannot be read, retain the restricted policy.
		return !os.IsNotExist(err)
	}
	return strings.TrimSpace(string(mode)) == "1"
}
