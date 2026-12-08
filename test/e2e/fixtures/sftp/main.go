// The retaining SFTP endpoint is used only by the MG-396 verification tests.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const maxArchiveBytes = 1 << 20

func main() {
	username, password := os.Getenv("SFTP_USERNAME"), os.Getenv("SFTP_PASSWORD")
	if username == "" || username == "." || username == ".." || path.Base(username) != username || password == "" {
		log.Fatal("fixture credentials are invalid")
	}
	mode := os.Getenv("SFTP_FIXTURE_MODE")
	switch mode {
	case "", "retry", "stale", "corrupt", "partial":
	default:
		log.Fatal("unknown fixture mode")
	}

	handlers := sftp.InMemHandler()
	if err := handlers.FileCmd.Filecmd(sftp.NewRequest("Mkdir", "/"+username)); err != nil {
		log.Fatal(err)
	}
	handlers.FilePut = &fileWriter{storage: handlers.FilePut, mode: mode}
	handlers.FileCmd = boundedFileCommands{handlers.FileCmd.(fixtureFileCommands)}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		log.Fatal(err)
	}
	config := &ssh.ServerConfig{
		Config: ssh.Config{
			KeyExchanges: []string{ssh.KeyExchangeECDHP256},
			Ciphers:      []string{ssh.CipherAES128CTR, ssh.CipherAES256CTR},
			MACs:         []string{ssh.HMACSHA256ETM, ssh.HMACSHA256},
		},
		PasswordCallback: func(meta ssh.ConnMetadata, provided []byte) (*ssh.Permissions, error) {
			if meta.User() != username || subtle.ConstantTimeCompare(provided, []byte(password)) != 1 {
				return nil, errors.New("fixture authentication failed")
			}
			return nil, nil
		},
	}
	config.AddHostKey(signer)
	address := os.Getenv("SFTP_FIXTURE_ADDR")
	if address == "" {
		address = ":2222"
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		log.Fatal(err)
	}
	defer listener.Close()
	log.Printf("SFTP fixture ready on %s", listener.Addr())
	for {
		conn, err := listener.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go serve(conn, config, handlers)
	}
}

func serve(conn net.Conn, config *ssh.ServerConfig, handlers sftp.Handlers) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	server, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return // A TCP readiness probe may connect without starting SSH.
	}
	defer server.Close()
	go ssh.DiscardRequests(requests)
	for next := range channels {
		if next.ChannelType() != "session" {
			_ = next.Reject(ssh.UnknownChannelType, "expected an SSH session")
			continue
		}
		channel, requests, err := next.Accept()
		if err != nil {
			return
		}
		for request := range requests {
			var subsys struct{ Name string }
			isSFTP := request.Type == "subsystem" &&
				ssh.Unmarshal(request.Payload, &subsys) == nil && subsys.Name == "sftp"
			if err := request.Reply(isSFTP, nil); err != nil {
				break
			}
			if isSFTP {
				handler := sftp.NewRequestServer(channel, handlers)
				_ = handler.Serve()
				_ = handler.Close()
				break
			}
		}
		_ = channel.Close()
	}
}

// Preserve the in-memory handler's SFTP extensions while bounding size changes.
type fixtureFileCommands interface {
	sftp.PosixRenameFileCmder
	sftp.StatVFSFileCmder
}

type boundedFileCommands struct{ fixtureFileCommands }

func (c boundedFileCommands) Filecmd(request *sftp.Request) error {
	if request.Method == "Setstat" && request.AttrFlags().Size && !validArchiveSize(request.Attributes()) {
		return os.ErrInvalid
	}
	return c.fixtureFileCommands.Filecmd(request)
}

func validArchiveSize(attrs *sftp.FileStat) bool {
	return attrs != nil && attrs.Size <= maxArchiveBytes
}

type fileWriter struct {
	storage sftp.FileWriter
	mode    string
	writes  atomic.Int64
}

func (w *fileWriter) Filewrite(request *sftp.Request) (io.WriterAt, error) {
	if !strings.HasSuffix(request.Filepath, ".tar.gz") {
		return nil, os.ErrPermission
	}
	generation := w.writes.Add(1)
	if w.mode == "retry" && generation == 1 {
		log.Printf("rejected generation %d for %q", generation, request.Filepath)
		return nil, os.ErrPermission
	}
	out, err := w.storage.Filewrite(request)
	if err != nil {
		return nil, err
	}
	return &recordedFile{out: out, generation: generation, name: request.Filepath, mode: w.mode}, nil
}

type recordedFile struct {
	out         io.WriterAt
	generation  int64
	name        string
	mode        string
	interrupted atomic.Bool
}

func (f *recordedFile) WriteAt(p []byte, offset int64) (int, error) {
	if offset < 0 || offset > maxArchiveBytes-int64(len(p)) {
		f.interrupted.Store(true)
		return 0, os.ErrInvalid
	}
	if f.mode == "stale" {
		return len(p), nil
	}
	if offset == 0 && len(p) > 0 && f.mode == "corrupt" {
		p = append([]byte(nil), p...)
		p[0] ^= 0xff
	}
	if f.mode == "partial" {
		// A fixture can acknowledge transfer while retaining only a prefix.
		// The independent archive check must catch this.
		if offset == 0 {
			_, err := f.out.WriteAt(p[:min(len(p), 8)], offset)
			return len(p), err
		}
		return len(p), nil
	}
	n, err := f.out.WriteAt(p, offset)
	if err != nil {
		f.interrupted.Store(true)
	}
	return n, err
}

func (f *recordedFile) TransferError(error) {
	f.interrupted.Store(true)
}

func (f *recordedFile) Close() error {
	if f.mode == "stale" && !f.interrupted.Load() {
		published, err := staleArchive()
		if err != nil {
			return err
		}
		if _, err := f.out.WriteAt(published, 0); err != nil {
			return err
		}
	}
	if closer, ok := f.out.(io.Closer); ok {
		if err := closer.Close(); err != nil {
			return err
		}
	}
	if !f.interrupted.Load() {
		log.Printf("completed generation %d for %q", f.generation, f.name)
	}
	return nil
}

func staleArchive() ([]byte, error) {
	var archive bytes.Buffer
	compressed := gzip.NewWriter(&archive)
	files := tar.NewWriter(compressed)
	marker := []byte("earlier-pod\n")
	if err := files.WriteHeader(&tar.Header{
		Name: "must-gather/b02-attempt", Mode: 0o644, Size: int64(len(marker)),
	}); err != nil {
		return nil, err
	}
	if _, err := files.Write(marker); err != nil {
		return nil, err
	}
	if err := files.Close(); err != nil {
		return nil, err
	}
	if err := compressed.Close(); err != nil {
		return nil, err
	}
	return archive.Bytes(), nil
}
