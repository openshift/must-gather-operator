package mustgatherutil

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestArchiveGNUParity(t *testing.T) {
	tarPath, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("GNU tar is unavailable for comparison")
	}
	if out, err := exec.CommandContext(t.Context(), tarPath, "--version").Output(); err != nil || !bytes.Contains(out, []byte("GNU tar")) {
		t.Skip("GNU tar is unavailable for comparison")
	}
	source := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(source, "subdir"), 0o750); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(source, "example")
	writeTestFile(t, file, "example contents")
	mtime := time.Unix(1_650_000_000, 750_000_000)
	if err := os.Chtimes(file, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(file, filepath.Join(source, "hardlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("example", filepath.Join(source, "symlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/outside-diagnostics", filepath.Join(source, "external-symlink")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(source, "pipe"), 0o640); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		unreadable := filepath.Join(source, "unreadable")
		if err := os.WriteFile(unreadable, []byte("unreadable fixture"), 0); err != nil {
			t.Fatal(err)
		}
	}
	socket, err := net.Listen("unix", filepath.Join(source, "socket"))
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	writeTestFile(t, filepath.Join(source, "subdir", "nested"), "nested bundle contents")
	writeNonUTF8ArchiveFixture(t, source)
	workspace := t.TempDir()
	var warnings bytes.Buffer
	goArchive, gnuArchive := filepath.Join(workspace, "go.tar.gz"), filepath.Join(workspace, "gnu.tar.gz")
	if err := createUploadArchive(t.Context(), source, goArchive, &warnings); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warnings.String(), "skipped socket") || os.Geteuid() != 0 && !strings.Contains(warnings.String(), "unreadable") {
		t.Fatalf("missing expected warnings: %s", warnings.String())
	}
	// Match the shell command's input and ignore policy. Sorting makes the
	// hard-link target entry deterministic for comparison with WalkDir.
	if out, err := exec.CommandContext(t.Context(), tarPath, "--sort=name", "--ignore-failed-read", "-caf", gnuArchive, source+"/").CombinedOutput(); err != nil {
		t.Fatalf("GNU tar fixture failed: %v\n%s", err, out)
	}
	read := func(path string) map[string]uploadArchiveEntry {
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		return readUploadArchive(t, file)
	}
	got, want := read(goArchive), read(gnuArchive)
	if len(got) != len(want) {
		t.Errorf("entry count differs: Go %d, GNU %d", len(got), len(want))
	}
	for name, ref := range want {
		actual, ok := got[name]
		if !ok {
			t.Errorf("missing entry %q", name)
			continue
		}
		a, b := actual.header, ref.header
		if a.Typeflag != b.Typeflag || a.Mode != b.Mode || a.Size != b.Size || a.Linkname != b.Linkname ||
			a.Uid != b.Uid || a.Gid != b.Gid || !a.ModTime.Equal(b.ModTime) || actual.contents != ref.contents {
			t.Errorf("different metadata or content for %q\nGo  %+v\nGNU %+v", name, a, b)
		}
	}
}

func TestArchivePreservesNonUTF8Paths(t *testing.T) {
	source := t.TempDir()
	writeNonUTF8ArchiveFixture(t, source)
	destination := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := createUploadArchive(t.Context(), source, destination, io.Discard); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	entries := readUploadArchive(t, file)
	base := archiveRootName(source)
	if len(entries) != 4 || entries[base+"/dir-\xff/child-\xfe"].contents != "arbitrary filename bytes" ||
		entries[base+"/link"].header.Linkname != "dir-\xff/child-\xfe" {
		t.Fatalf("expected the original directory, filename and link bytes, got %v", entries)
	}
}

func writeNonUTF8ArchiveFixture(t *testing.T, source string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(source, "dir-\xff"), 0o750); err != nil {
		t.Fatal(err)
	}
	const name = "dir-\xff/child-\xfe"
	writeTestFile(t, filepath.Join(source, name), "arbitrary filename bytes")
	if err := os.Symlink(name, filepath.Join(source, "link")); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveDoesNotIncludeItself(t *testing.T) {
	source := t.TempDir()
	writeTestFile(t, filepath.Join(source, "gather.log"), "diagnostic data")
	destination := filepath.Join(source, "new.tar.gz")
	writeTestFile(t, destination, "previous archive")
	if err := createUploadArchive(t.Context(), source, destination, io.Discard); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	entries := readUploadArchive(t, file)
	if len(entries) != 2 || entries[archiveRootName(source)+"/gather.log"].contents != "diagnostic data" {
		t.Fatalf("archive included an old or temporary output: %v", entries)
	}
}

func TestArchiveChangingInputAndCancellation(t *testing.T) {
	var output, warnings bytes.Buffer
	if err := writeArchiveFile(t.Context(), &output, strings.NewReader("abc"), 6, "changing", &warnings); err != nil {
		t.Fatal(err)
	}
	if output.String() != "abc\x00\x00\x00" || !strings.Contains(warnings.String(), "shrank") {
		t.Fatalf("wrong result for shrinking file: %q, %q", output.String(), warnings.String())
	}
	output.Reset()
	if err := writeArchiveFile(t.Context(), &output, strings.NewReader("abcdef"), 3, "changing", &warnings); err != nil || output.String() != "abc" {
		t.Fatalf("wrong result for growing file: %q, %v", output.String(), err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	input := archiveTestReader(func(p []byte) (int, error) {
		cancel()
		return copy(p, "abc"), nil
	})
	if err := writeArchiveFile(ctx, &output, input, 6, "cancel", &warnings); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel did not stop the copy: %v", err)
	}
}

func TestArchiveSourceAndSinkErrors(t *testing.T) {
	var output, warnings bytes.Buffer
	input := archiveTestReader(func(p []byte) (int, error) {
		return copy(p, "abc"), syscall.EIO
	})
	if err := writeArchiveFile(t.Context(), &output, input, 6, "unreadable", &warnings); err != nil {
		t.Fatal(err)
	}
	if output.String() != "abc\x00\x00\x00" || !strings.Contains(warnings.String(), "read failed") {
		t.Fatalf("expected a padded entry and read warning, got %q and %q", output.String(), warnings.String())
	}

	sink := archiveTestWriter(func(p []byte) (int, error) {
		return len(p), syscall.EIO
	})
	if err := writeArchiveFile(t.Context(), sink, input, 3, "unwritable", io.Discard); !errors.Is(err, syscall.EIO) {
		t.Fatalf("expected a fatal archive write error, got %v", err)
	}
}

type archiveTestReader func([]byte) (int, error)

func (read archiveTestReader) Read(p []byte) (int, error) { return read(p) }

type archiveTestWriter func([]byte) (int, error)

func (write archiveTestWriter) Write(p []byte) (int, error) { return write(p) }

type failAfterGzipHeader struct {
	written bool
}

var errArchiveSink = errors.New("fixture rejected archive data")

func (w *failAfterGzipHeader) Write(p []byte) (int, error) {
	if w.written {
		return 0, errArchiveSink
	}
	w.written = true
	return len(p), nil
}

func TestArchiveReportsGzipFinalizationFailure(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := writeUploadTarball(t.Context(), &failAfterGzipHeader{}, root, "tree", nil, io.Discard); !errors.Is(err, errArchiveSink) {
		t.Fatalf("expected gzip finalization error, got %v", err)
	}
}
