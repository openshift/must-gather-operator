package sftptransport

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
)

const (
	// Split each buffer into single-packet WriteAt calls so the first failed
	// acknowledgement is visible while other writes are still pending.
	writePacketSize = 32 * 1024
	// Match OpenSSH's default request window while keeping the buffer bounded.
	maxConcurrentWrites = 64
	transferBufferSize  = maxConcurrentWrites * writePacketSize
)

// Upload transfers a finalized archive with known positive size. It succeeds
// only after all bytes are acknowledged and the remote file is closed. A
// transfer failure closes the connection to interrupt outstanding requests.
// The caller owns src and decides whether to delete the local archive. Use
// a local file reader, since cancellation cannot interrupt an arbitrary Read.
func (s *Session) Upload(remotePath string, src io.Reader, size int64) error {
	open := func(path string) (remoteFile, error) {
		return s.client.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	}
	return upload(s.ctx, remotePath, src, size, open, func() { _ = s.conn.Close() })
}

type remoteFile interface {
	io.WriterAt
	io.Closer
}

func upload(ctx context.Context, remotePath string, src io.Reader, size int64, open func(string) (remoteFile, error), abort func()) (err error) {
	if err := ctx.Err(); err != nil {
		return operationError("upload", err)
	}
	if size <= 0 || remotePath == "" || src == nil {
		return operationError("upload", errors.New("a destination and a non-empty finalized archive are required"))
	}
	remote, err := open(remotePath)
	if err != nil {
		return phaseError(ctx, "open remote file", err)
	}
	abort = sync.OnceFunc(abort)
	defer func() {
		// A failed transfer cannot wait for the peer to acknowledge CLOSE.
		if err != nil {
			abort()
		}
		if closeErr := remote.Close(); closeErr != nil {
			closeErr = phaseError(ctx, "close remote file", closeErr)
			if err == nil {
				err = closeErr
			} else {
				err = errors.Join(err, closeErr)
			}
		}
		if err == nil && ctx.Err() != nil {
			err = operationError("upload", ctx.Err())
		}
	}()

	// The adapters keep io.CopyBuffer from handing the whole archive to a
	// ReaderFrom or WriterTo implementation.
	reader := &archiveReader{ctx: ctx, source: src}
	writer := &archiveWriter{ctx: ctx, remote: remote, size: size, abort: abort}
	count, err := io.CopyBuffer(writer, reader, make([]byte, min(size, transferBufferSize)))
	if err != nil {
		return err
	}
	if count != size {
		return operationError("read archive", io.ErrUnexpectedEOF)
	}
	return nil
}

type archiveReader struct {
	ctx        context.Context
	source     io.Reader
	emptyReads int
}

func (r *archiveReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, operationError("read archive", err)
	}
	n, err := r.source.Read(p)
	if err != nil && err != io.EOF {
		return 0, phaseError(r.ctx, "read archive", err)
	}
	if n == 0 && err == nil {
		r.emptyReads++
		if r.emptyReads == 100 {
			return 0, operationError("read archive", io.ErrNoProgress)
		}
	} else {
		r.emptyReads = 0
	}
	return n, err
}

type archiveWriter struct {
	ctx    context.Context
	remote io.WriterAt
	size   int64
	offset int64
	abort  func()
}

func (w *archiveWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, operationError("write remote file", err)
	}
	if int64(len(p)) > w.size-w.offset {
		return 0, operationError("read archive", errors.New("archive is larger than its finalized size"))
	}
	packetCount := (len(p) + writePacketSize - 1) / writePacketSize
	results := make(chan error, packetCount)
	for start := 0; start < len(p); start += writePacketSize {
		packet := p[start:min(start+writePacketSize, len(p))]
		go func() {
			n, err := w.remote.WriteAt(packet, w.offset+int64(start))
			if err == nil && n != len(packet) {
				err = io.ErrShortWrite
			}
			results <- err
		}()
	}

	// Wait for all writers before allowing io.CopyBuffer to reuse p. Close
	// the wire as soon as one write fails so a missing reply cannot stall us.
	var firstErr error
	for range packetCount {
		if err := <-results; err != nil && firstErr == nil {
			firstErr = phaseError(w.ctx, "write remote file", err)
			w.abort()
		}
	}
	if firstErr != nil {
		return 0, firstErr
	}
	w.offset += int64(len(p))
	return len(p), nil
}
