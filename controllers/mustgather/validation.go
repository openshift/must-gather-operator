package mustgather

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/go-logr/logr"
	"github.com/openshift/must-gather-operator/pkg/sftptransport"
)

const (
	sftpTCPDialTimeout       = 5 * time.Second
	sftpDependencyRetryDelay = 5 * time.Second
	trustedCAInjectionLabel  = "config.openshift.io/inject-trusted-cabundle"
)

// sftpDialFunc is the preflight connection seam for reconciliation tests.
var sftpDialFunc = checkSFTPConnection

// IsTransientError reports whether an SFTP attempt failed with a timeout.
func IsTransientError(err error) bool {
	var timeout net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout()
}

// validateSFTPWithRetry retries only timeouts while the reconcile is active.
func validateSFTPWithRetry(ctx context.Context, reqLogger logr.Logger, cfg sftptransport.Config) error {
	var lastErr error
	for attempt := 1; attempt <= MaxSFTPValidationRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		lastErr = sftpDialFunc(ctx, cfg)
		if err := ctx.Err(); err != nil {
			return err
		}
		if !IsTransientError(lastErr) {
			return lastErr
		}
		if attempt < MaxSFTPValidationRetries {
			reqLogger.Info("SFTP validation timed out, retrying", "attempt", attempt, "maxAttempts", MaxSFTPValidationRetries)
		}
	}
	return fmt.Errorf("validation timed out after %d attempts: %w", MaxSFTPValidationRetries, lastErr)
}

// checkSFTPConnection authenticates and opens the SFTP subsystem. Successful
// setup is enough for preflight, which does no remote file operations.
func checkSFTPConnection(ctx context.Context, cfg sftptransport.Config) error {
	cfg.TCPDialTimeout = sftpTCPDialTimeout
	session, err := sftptransport.Connect(ctx, cfg)
	if err != nil {
		return err
	}
	_ = session.Close()
	return ctx.Err()
}
