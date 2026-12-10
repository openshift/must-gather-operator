package mustgatherutil

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"

	"github.com/openshift/must-gather-operator/pkg/sftptransport"
)

type uploadSession interface {
	Upload(remotePath string, src io.Reader, size int64) error
	Close() error
}

type uploadDependencies struct {
	connect   func(context.Context, sftptransport.Config) (uploadSession, error)
	obfuscate func(context.Context, []string, io.Writer) (int, error)
}

const (
	cleanedDirName     = "cleaned"
	obfuscationLogName = "obfuscation.log"
)

// RunUpload executes the standalone upload subcommand and returns its exit code.
func RunUpload(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runUpload(ctx, args, os.Getenv, os.Stdout, os.Stderr, uploadDependencies{
		connect: func(ctx context.Context, cfg sftptransport.Config) (uploadSession, error) {
			return sftptransport.Connect(ctx, cfg)
		},
		obfuscate: runObfuscateChild,
	})
}

func runUpload(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, deps uploadDependencies) int {
	flags := flag.NewFlagSet("upload", flag.ContinueOnError)
	flags.SetOutput(stderr)
	caPath := flags.String("trusted-ca-bundle", "", "path to the configured CA bundle for HTTPS proxy trust")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "upload does not accept positional arguments")
		return 2
	}
	var configuredTrust bool
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "trusted-ca-bundle" {
			configuredTrust = true
		}
	})

	source := cmp.Or(getenv("must_gather_output"), "/must-gather-output")
	workspace := cmp.Or(getenv("must_gather_upload"), "/must-gather-upload")
	obfuscate := getenv("obfuscate") == "true"
	if obfuscate {
		code, err := obfuscateForUpload(ctx, source, workspace, getenv("obfuscate_config"), stdout, deps.obfuscate)
		if err != nil {
			fmt.Fprintf(stderr, "Obfuscation failed: %v\n", err)
			return code
		}
		source = filepath.Join(workspace, cleanedDirName)
		fmt.Fprintln(stdout, "Obfuscation complete.")
	}

	caseID, username, password := getenv("caseid"), getenv("username"), getenv("password")
	if obfuscate && caseID == "" && username == "" && password == "" {
		fmt.Fprintln(stdout, "SFTP credentials not provided. Skipping upload.")
		return 0
	}
	if caseID == "" || username == "" || password == "" {
		fmt.Fprintln(stderr, "Upload requires caseid, username and password.")
		return 1
	}
	prefix := getenv("FILENAME_PREFIX")
	internalUser := getenv("internal_user") == "true"
	if !validArchiveNamePart(prefix) || !validArchiveNamePart(caseID) || internalUser && !validArchiveNamePart(username) {
		fmt.Fprintln(stderr, "Upload has an invalid archive filename or destination component.")
		return 1
	}

	filename := prefix + ".tar.gz"
	archivePath := filepath.Join(workspace, filename)
	if err := createUploadArchive(ctx, source, archivePath, stderr); err != nil {
		fmt.Fprintf(stderr, "Archive creation failed: %v\n", err)
		return 1
	}
	remotePath := caseID + "_" + filename
	if internalUser {
		remotePath = username + "/" + remotePath
	}
	cfg := sftptransport.Config{
		Target:   cmp.Or(getenv("host"), sftptransport.DefaultHost),
		Username: username,
		Password: password,
		Proxy:    sftptransport.ProxySettingsFromEnv(getenv),
	}
	if configuredTrust {
		pem, err := os.ReadFile(*caPath)
		if err != nil {
			fmt.Fprintln(stderr, "Upload could not read the configured proxy CA bundle.")
			return 1
		}
		// A configured empty bundle must still be conveyed to the transport.
		cfg.ProxyCAPEM = pem
		if cfg.ProxyCAPEM == nil {
			cfg.ProxyCAPEM = []byte{}
		}
	}
	if err := uploadFinalizedArchive(ctx, cfg, archivePath, remotePath, deps.connect, stderr); err != nil {
		fmt.Fprintf(stderr, "Upload failed: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "Successfully uploaded %q for case %s.\n", filename, caseID)
	if err := os.Remove(archivePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stderr, "Could not remove the uploaded local archive: %v\n", err)
	}
	return 0
}

func validArchiveNamePart(value string) bool {
	return value != "" && value != "." && value != ".." && !strings.ContainsAny(value, `/\`) &&
		!strings.ContainsFunc(value, unicode.IsControl)
}

func uploadFinalizedArchive(ctx context.Context, cfg sftptransport.Config, file, remotePath string,
	connect func(context.Context, sftptransport.Config) (uploadSession, error), stderr io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	archive, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open local archive: %w", err)
	}
	defer archive.Close()
	info, err := archive.Stat()
	if err != nil {
		return fmt.Errorf("inspect local archive: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return errors.New("local archive is not a non-empty regular file")
	}
	session, err := connect(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() {
		if err := session.Close(); err != nil {
			fmt.Fprintf(stderr, "SFTP session cleanup failed: %v\n", err)
		}
	}()
	if err := session.Upload(remotePath, archive, info.Size()); err != nil {
		return err
	}
	return ctx.Err()
}

func obfuscateForUpload(ctx context.Context, source, workspace, config string, stdout io.Writer,
	run func(context.Context, []string, io.Writer) (int, error)) (int, error) {
	cleaned := filepath.Join(workspace, cleanedDirName)
	if err := os.MkdirAll(cleaned, 0o755); err != nil {
		return 1, fmt.Errorf("prepare cleaned workspace: %w", err)
	}
	logPath := filepath.Join(workspace, obfuscationLogName)
	file, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return 1, fmt.Errorf("open obfuscation log: %w", err)
	}
	args := []string{"obfuscate", "--input", source, "--output", cleaned}
	if config != "" {
		args = append(args, "--config", config)
	}
	args = append(args, "-v=3")
	code, childErr := run(ctx, args, io.MultiWriter(file, stdout))
	logErr := file.Close()
	copyErr := copyObfuscationLog(logPath, filepath.Join(cleaned, obfuscationLogName))
	if code != 0 {
		return code, errors.Join(fmt.Errorf("child exited with code %d", code), childErr, logErr, copyErr)
	}
	if err := errors.Join(childErr, logErr, copyErr, ctx.Err()); err != nil {
		return 1, err
	}
	return 0, nil
}

func copyObfuscationLog(source, destination string) error {
	in, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("read obfuscation log: %w", err)
	}
	defer in.Close()
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("persist obfuscation log: %w", err)
	}
	_, err = io.Copy(out, in)
	if err := errors.Join(err, out.Close()); err != nil {
		return fmt.Errorf("persist obfuscation log: %w", err)
	}
	return nil
}

func runObfuscateChild(ctx context.Context, args []string, out io.Writer) (int, error) {
	executable, err := os.Executable()
	if err != nil {
		return 1, err
	}
	// The executable is this operator and argv is constructed by obfuscateForUpload.
	cmd := exec.CommandContext(ctx, executable, args...) // #nosec G204
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() > 0 {
			return exitErr.ExitCode(), nil
		}
		return 1, cmp.Or(ctx.Err(), err)
	}
	return 0, nil
}
