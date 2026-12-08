package sftptransport

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type testRemoteFile struct {
	write  func([]byte, int64) (int, error)
	close  func() error
	closed bool
}

func (f *testRemoteFile) WriteAt(p []byte, offset int64) (int, error) {
	if f.write != nil {
		return f.write(p, offset)
	}
	return len(p), nil
}

func (f *testRemoteFile) Close() error {
	f.closed = true
	if f.close != nil {
		return f.close()
	}
	return nil
}

type testReader func([]byte) (int, error)

func (r testReader) Read(p []byte) (int, error) { return r(p) }

func TestUploadRequiresExactAcknowledgementsAndClose(t *testing.T) {
	const message = "private exception detail"
	failure := errors.New(message)
	readFailure := testReader(func(p []byte) (int, error) { return copy(p, "data"), failure })
	writeFailure := func([]byte, int64) (int, error) { return 0, failure }
	closeFailure := func() error { return failure }
	tests := []struct {
		name    string
		size    int64
		source  io.Reader
		openErr error
		write   func([]byte, int64) (int, error)
		close   func() error
		want    string
	}{
		{name: "success", size: 4},
		{name: "empty file", want: "non-empty finalized archive"},
		{name: "open denied", size: 4, openErr: failure, want: "open remote file"},
		{name: "local read failure with bytes", size: 4, source: readFailure, want: "read archive"},
		{name: "remote write failure", size: 4, write: writeFailure, want: "write remote file"},
		{name: "short write", size: 4, write: func(p []byte, _ int64) (int, error) { return len(p) - 1, nil }, want: "short write"},
		{name: "local file shrank", size: 5, want: "unexpected EOF"},
		{name: "local file grew", size: 3, want: "larger than its finalized size"},
		{name: "close failed", size: 4, close: closeFailure, want: "close remote file"},
		{name: "both write and close failed", size: 4, write: writeFailure, close: closeFailure, want: "write remote file: operation failed\nSFTP close remote file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote := &testRemoteFile{write: tt.write, close: tt.close}
			src := tt.source
			if src == nil {
				src = strings.NewReader("data")
			}
			var opened bool
			err := upload(t.Context(), "case_run.tar.gz", src, tt.size, func(path string) (remoteFile, error) {
				opened = true
				if path != "case_run.tar.gz" {
					t.Errorf("unexpected remote path %q", path)
				}
				if tt.openErr != nil {
					return nil, tt.openErr
				}
				return remote, nil
			}, func() {})
			if tt.want == "" && err != nil {
				t.Fatalf("upload: %v", err)
			}
			if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), message)) {
				t.Errorf("want sanitized error containing %q, got %v", tt.want, err)
			}
			if opened != (tt.size > 0) || remote.closed != (opened && tt.openErr == nil) {
				t.Errorf("unexpected file lifecycle: opened %v, closed %v", opened, remote.closed)
			}
		})
	}
}

func TestUploadCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	remote := &testRemoteFile{write: func(p []byte, _ int64) (int, error) {
		cancel()
		return len(p), nil
	}}
	err := upload(ctx, "case_run.tar.gz", strings.NewReader("data"), 4, func(string) (remoteFile, error) {
		return remote, nil
	}, func() {})
	if !errors.Is(err, context.Canceled) || !remote.closed {
		t.Fatalf("expected cancellation and remote close, got %v, closed %v", err, remote.closed)
	}
}

func TestUploadAbortsBeforeClosingOnLocalFailure(t *testing.T) {
	tests := []struct {
		name string
		src  io.Reader
		size int64
		want string
	}{
		{"read failed", testReader(func([]byte) (int, error) { return 0, os.ErrPermission }), 4, "permission denied"},
		{"no progress", testReader(func([]byte) (int, error) { return 0, nil }), 4, io.ErrNoProgress.Error()},
		{"file shrank", strings.NewReader("data"), 5, io.ErrUnexpectedEOF.Error()},
		{"file grew", strings.NewReader("data"), 3, "archive is larger than its finalized size"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			disconnected := make(chan struct{})
			abort := sync.OnceFunc(func() { close(disconnected) })
			defer abort()
			remote := &testRemoteFile{close: func() error {
				<-disconnected
				return io.ErrClosedPipe
			}}
			done := make(chan error, 1)
			go func() {
				done <- upload(t.Context(), "case_run.tar.gz", tt.src, tt.size, func(string) (remoteFile, error) {
					return remote, nil
				}, abort)
			}()

			select {
			case err := <-done:
				want := "SFTP read archive: " + tt.want + "\nSFTP close remote file: "
				if err == nil || !strings.HasPrefix(err.Error(), want) {
					t.Fatalf("expected the read error first, followed by cleanup error, got %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("a pending close acknowledgment hid the local failure")
			}
		})
	}
}

func TestUploadAbortsOnFailedWriteWithPendingAcknowledgment(t *testing.T) {
	pending := make(chan struct{})
	disconnected := make(chan struct{})
	abort := sync.OnceFunc(func() { close(disconnected) })
	defer abort()

	remote := &testRemoteFile{write: func(_ []byte, offset int64) (int, error) {
		if offset == 0 {
			// Return a server rejection while the other write is pending.
			select {
			case <-pending:
				return 0, os.ErrPermission
			case <-disconnected:
				return 0, io.ErrClosedPipe
			}
		}
		close(pending)
		<-disconnected
		return 0, io.ErrClosedPipe
	}}
	data := strings.Repeat("x", 2*writePacketSize)
	done := make(chan error, 1)
	go func() {
		done <- upload(t.Context(), "case_run.tar.gz", strings.NewReader(data), int64(len(data)), func(string) (remoteFile, error) {
			return remote, nil
		}, abort)
	}()

	select {
	case err := <-done:
		if !errors.Is(err, os.ErrPermission) || !remote.closed {
			t.Fatalf("expected the initial permission failure and file cleanup, got %v, closed %v", err, remote.closed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a pending acknowledgment hid the failed write")
	}
}
