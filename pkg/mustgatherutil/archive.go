package mustgatherutil

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// createUploadArchive only publishes the named archive after tar, gzip and
// the local file have been closed successfully. A failed attempt leaves an
// earlier complete archive at the same path available for inspection.
func createUploadArchive(ctx context.Context, source, destination string, warnings io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		return fmt.Errorf("open archive input: %w", err)
	}
	defer root.Close()
	file, err := os.CreateTemp(filepath.Dir(destination), "."+filepath.Base(destination)+"-*")
	if err != nil {
		return fmt.Errorf("create local archive: %w", err)
	}
	defer os.Remove(file.Name())
	current, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("inspect temporary archive: %w", err)
	}
	// When the input and staging directories overlap, exclude the archive
	// itself, including the previously published file in a retried attempt.
	previous, err := os.Lstat(destination)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		_ = file.Close()
		return fmt.Errorf("inspect archive destination: %w", err)
	}
	writeErr := writeUploadTarball(ctx, file, root, archiveRootName(source), []fs.FileInfo{current, previous}, warnings)
	if err := errors.Join(writeErr, file.Close(), ctx.Err()); err != nil {
		return fmt.Errorf("finalize local archive: %w", err)
	}
	if err := os.Rename(file.Name(), destination); err != nil {
		return fmt.Errorf("publish local archive: %w", err)
	}
	return nil
}

func archiveRootName(source string) string {
	name := strings.TrimLeft(filepath.ToSlash(filepath.Clean(source)), "/")
	for strings.HasPrefix(name, "../") {
		name = strings.TrimPrefix(name, "../")
	}
	if name == "" || name == ".." {
		return "."
	}
	return name
}

func writeUploadTarball(ctx context.Context, output io.Writer, root *os.Root, base string, exclude []fs.FileInfo, warnings io.Writer) error {
	compressed := gzip.NewWriter(output)
	archive := tar.NewWriter(compressed)
	tree := archiveTree{
		ctx: ctx, root: root, base: base, archive: archive, warnings: warnings,
		exclude: exclude, links: make(map[archiveInode]string),
	}
	walkErr := tree.writeEntry(".")
	return errors.Join(walkErr, archive.Close(), compressed.Close())
}

type archiveInode struct {
	device uint64
	number uint64
}

type archiveTree struct {
	ctx      context.Context
	root     *os.Root
	base     string
	archive  *tar.Writer
	warnings io.Writer
	exclude  []fs.FileInfo
	links    map[archiveInode]string
}

func (a *archiveTree) writeEntry(name string) error {
	if err := a.ctx.Err(); err != nil {
		return err
	}
	info, err := a.root.Lstat(name)
	if err != nil {
		return a.inputError(name, err)
	}
	for _, excluded := range a.exclude {
		if excluded != nil && os.SameFile(info, excluded) {
			return nil
		}
	}
	if info.Mode()&fs.ModeSocket != 0 {
		fmt.Fprintf(a.warnings, "Archive skipped socket %q.\n", name)
		return nil
	}
	if info.Mode().IsRegular() {
		return a.writeRegularEntry(name, info)
	}
	if info.IsDir() {
		return a.writeDirectory(name, info)
	}
	var link string
	if info.Mode()&fs.ModeSymlink != 0 {
		link, err = a.root.Readlink(name)
		if err != nil {
			return a.inputError(name, err)
		}
	}
	return a.writeHeader(name, info, link)
}

func (a *archiveTree) writeDirectory(name string, info fs.FileInfo) error {
	if err := a.writeHeader(name, info, ""); err != nil {
		return err
	}
	// Linux filenames can contain arbitrary bytes. Read through os.Root
	// directly, since its io/fs adapter requires UTF-8 path names.
	dir, err := a.root.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return a.inputError(name, err)
	}
	names, err := dir.Readdirnames(-1)
	if err := errors.Join(err, dir.Close()); err != nil {
		return a.inputError(name, err)
	}
	slices.Sort(names)
	for _, child := range names {
		if err := a.writeEntry(filepath.Join(name, child)); err != nil {
			return err
		}
	}
	return nil
}

func (a *archiveTree) inputError(name string, err error) error {
	if name != "." && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ELOOP)) {
		fmt.Fprintf(a.warnings, "Archive skipped input %q: %v\n", name, err)
		return nil
	}
	return fmt.Errorf("read archive input %q: %w", name, err)
}

func (a *archiveTree) writeRegularEntry(name string, original fs.FileInfo) error {
	// Do not follow a symlink or block on a FIFO if the file changed after
	// the directory walk. Root also confines path resolution to the input.
	file, err := a.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return a.inputError(name, err)
	}
	defer file.Close()
	snapshot, err := file.Stat()
	if err != nil {
		return a.inputError(name, err)
	}
	if !snapshot.Mode().IsRegular() || !os.SameFile(original, snapshot) {
		fmt.Fprintf(a.warnings, "Archive skipped input %q after it changed.\n", name)
		return nil
	}
	if a.hardlinkTarget(snapshot) != "" {
		return a.writeHeader(name, snapshot, "")
	}
	if err := a.writeHeader(name, snapshot, ""); err != nil {
		return err
	}
	if err := writeArchiveFile(a.ctx, a.archive, file, snapshot.Size(), name, a.warnings); err != nil {
		return err
	}
	if after, err := file.Stat(); err == nil && (after.Size() != snapshot.Size() || !after.ModTime().Equal(snapshot.ModTime())) {
		fmt.Fprintf(a.warnings, "Archive input %q changed during read.\n", name)
	}
	return nil
}

func (a *archiveTree) writeHeader(name string, info fs.FileInfo, link string) error {
	hdr, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return err
	}
	hdr.Name = a.base
	if name != "." {
		hdr.Name += "/" + name
	}
	if info.IsDir() {
		hdr.Name += "/"
	}
	// GNU tar's default archive format records whole seconds.
	hdr.ModTime = hdr.ModTime.Truncate(time.Second)
	if inode, ok := entryInode(info); ok {
		if target, exists := a.links[inode]; exists {
			hdr.Typeflag, hdr.Size, hdr.Linkname = tar.TypeLink, 0, target
		} else {
			a.links[inode] = hdr.Name
		}
	}
	if !utf8.ValidString(hdr.Name) || !utf8.ValidString(hdr.Linkname) {
		hdr.Format = tar.FormatGNU
	}
	return a.archive.WriteHeader(hdr)
}

func (a *archiveTree) hardlinkTarget(info fs.FileInfo) string {
	if inode, ok := entryInode(info); ok {
		return a.links[inode]
	}
	return ""
}

func entryInode(info fs.FileInfo) (archiveInode, bool) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && !info.IsDir() && stat.Nlink > 1 {
		return archiveInode{device: uint64(stat.Dev), number: stat.Ino}, true
	}
	return archiveInode{}, false
}

func writeArchiveFile(ctx context.Context, output io.Writer, input io.Reader, size int64, name string, warnings io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	count, err := io.Copy(output, io.LimitReader(archiveContextReader{ctx: ctx, reader: input}, size))
	if err != nil {
		if _, ok := errors.AsType[archiveReadError](err); !ok || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("archive input %q: %w", name, err)
		}
		fmt.Fprintf(warnings, "Archive input %q read failed: %v. Padding the remaining bytes.\n", name, err)
	} else if count < size {
		fmt.Fprintf(warnings, "Archive input %q shrank during read. Padding the remaining bytes.\n", name)
	}
	if count < size {
		// GNU tar pads unread bytes to preserve the size in the entry header.
		padding := archiveContextReader{ctx: ctx, reader: archiveZeros{}}
		if _, err := io.Copy(output, io.LimitReader(padding, size-count)); err != nil {
			return fmt.Errorf("pad archive input %q: %w", name, err)
		}
	}
	return ctx.Err()
}

type archiveReadError struct{ error }

func (e archiveReadError) Unwrap() error { return e.error }

type archiveContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r archiveContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.reader.Read(p)
	if err != nil && err != io.EOF {
		err = archiveReadError{err}
	}
	return n, err
}

type archiveZeros struct{}

func (archiveZeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
