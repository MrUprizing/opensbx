// Package transfer validates and safely handles bounded tar transfers.
package transfer

import (
	"archive/tar"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

const (
	MaxTransferBytes = 1 << 30
	MaxTarEntries    = 10000
	MaxTarEntryBytes = MaxTransferBytes
	maxTarDepth      = 64
	maxTarPathBytes  = 4096
	blockSize        = 512
)

var ErrInvalidArchive = errors.New("invalid transfer archive")

// ValidateTarPath accepts only clean, relative slash-separated tar names.
func ValidateTarPath(name string) (string, error) {
	if name == "" || len(name) > maxTarPathBytes || strings.ContainsRune(name, 0) ||
		strings.ContainsRune(name, '\\') || strings.HasPrefix(name, "/") ||
		(len(name) >= 2 && isASCIIAlpha(name[0]) && name[1] == ':') {
		return "", invalid("unsafe path")
	}
	clean := path.Clean(name)
	if clean != name || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", invalid("path is not clean and relative")
	}
	depth := 1
	for _, c := range name {
		if c == '/' {
			depth++
		}
	}
	if depth > maxTarDepth {
		return "", invalid("path is too deep")
	}
	return clean, nil
}

func isASCIIAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func invalid(message string) error { return fmt.Errorf("%w: %s", ErrInvalidArchive, message) }

func roundBlock(n int64) int64 {
	return (n + blockSize - 1) / blockSize * blockSize
}

type entryPolicy struct {
	seen     map[string]entryKind
	count    int
	expanded int64
	download *downloadRoot
}

// A guest download wraps the transferred contents in one basename. Check
// that component separately so it cannot consume the contents' path budget.
type downloadRoot struct {
	expected string
	original string
	safe     string
}

func (d *downloadRoot) validate(name string) (string, error) {
	base, rel, nested := strings.Cut(name, "/")
	if d.original == "" {
		// A Linux basename such as "a:b" or "x\y" is opaque only when it
		// matches the requested guest path. Never use it as a local path.
		d.safe = base
		if base == d.expected && len(base) <= maxTarPathBytes && strings.ContainsAny(base, `:\`) {
			d.safe = "payload"
		}
		if _, err := ValidateTarPath(d.safe); err != nil {
			return "", err
		}
		d.original = base
	} else if base != d.original {
		return "", invalid("transfer must contain one top-level path")
	}
	if !nested {
		return d.safe, nil
	}
	if _, err := ValidateTarPath(rel); err != nil {
		return "", err
	}
	return d.safe + "/" + rel, nil
}

type entryKind uint8

const (
	implicitDir entryKind = iota + 1
	explicitDir
	regularFile
)

func (p *entryPolicy) accept(h *tar.Header) (string, fs.FileMode, error) {
	name := h.Name
	if h.Typeflag == tar.TypeDir {
		name = strings.TrimSuffix(name, "/")
	}
	validate := ValidateTarPath
	if p.download != nil {
		validate = p.download.validate
	}
	clean, err := validate(name)
	if err != nil {
		return "", 0, err
	}
	if h.Size < 0 || h.Size > MaxTarEntryBytes || p.expanded > MaxTransferBytes-h.Size {
		return "", 0, invalid("expanded content exceeds size limit")
	}
	var kind entryKind
	switch h.Typeflag {
	case tar.TypeDir:
		if h.Size != 0 {
			return "", 0, invalid("directory has content")
		}
		kind = explicitDir
	case tar.TypeReg:
		kind = regularFile
	default:
		return "", 0, invalid("links and special files are not allowed")
	}
	wrapper := p.download != nil && kind == explicitDir && clean == p.download.safe
	if !wrapper && p.count >= MaxTarEntries {
		return "", 0, invalid("too many entries")
	}
	if prior, ok := p.seen[clean]; ok {
		if kind != explicitDir || prior != implicitDir {
			return "", 0, invalid("duplicate or conflicting path")
		}
	}
	for parent := path.Dir(clean); parent != "."; parent = path.Dir(parent) {
		if p.seen[parent] == regularFile {
			return "", 0, invalid("path conflicts with file")
		}
		if _, ok := p.seen[parent]; !ok {
			p.seen[parent] = implicitDir
		}
	}
	p.seen[clean] = kind
	if !wrapper {
		p.count++
	}
	p.expanded += h.Size
	return clean, safeMode(h.Mode), nil
}

func safeMode(mode int64) fs.FileMode {
	return fs.FileMode(mode) & 0777
}

// countedReader bounds actual input bytes and records how far the tar parser
// consumed, allowing strict end-marker and trailing-data validation.
type countedReader struct {
	r    io.Reader
	n    int64
	tail [2 * blockSize]byte
}

func (r *countedReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	// Only the final two blocks matter, even for multi-megabyte files.
	end := r.n + int64(n)
	data := p[max(0, n-len(r.tail)):n]
	pos := (end - int64(len(data))) % int64(len(r.tail))
	copied := copy(r.tail[pos:], data)
	copy(r.tail[:], data[copied:])
	r.n = end
	if r.n > MaxTransferBytes {
		return n, invalid("actual input exceeds size limit")
	}
	return n, err
}

func checkTarEnd(r *countedReader, markerStart int64) error {
	zeros := make([]byte, 32*1024)
	for {
		n, err := r.Read(zeros)
		for _, b := range zeros[:n] {
			if b != 0 {
				return invalid("nonzero data after tar end marker")
			}
		}
		if err == io.EOF {
			break
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return invalid("truncated archive stream")
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	if markerStart < 0 || markerStart%blockSize != 0 || r.n-markerStart < 2*blockSize {
		return invalid("missing complete tar end marker")
	}
	if r.n%blockSize != 0 {
		return invalid("trailing data is not block aligned")
	}
	for i := range r.tail {
		if r.tail[i] != 0 {
			return invalid("missing complete tar end marker")
		}
	}
	return nil
}

func normalizedHeader(h *tar.Header, name string, mode fs.FileMode) *tar.Header {
	out := &tar.Header{Name: name, Mode: int64(mode), ModTime: h.ModTime}
	if h.Typeflag == tar.TypeDir {
		out.Typeflag = tar.TypeDir
		out.Name += "/"
	} else {
		out.Typeflag = tar.TypeReg
		out.Size = h.Size
	}
	return out
}

type boundedWriter struct {
	w io.Writer
	n int64
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > MaxTransferBytes-w.n {
		return 0, invalid("actual output exceeds size limit")
	}
	n, err := w.w.Write(p)
	w.n += int64(n)
	return n, err
}

// NormalizeTar validates and repacks a complete tar archive containing only
// regular files and directories. Output contains no unsafe metadata or links.
func NormalizeTar(src io.Reader, dst io.Writer) error {
	return normalizeTar(src, dst, nil, nil)
}

// NormalizeUpload checks source-specific exclusions before staging each entry.
func NormalizeUpload(src io.Reader, dst io.Writer, excluded func(string) bool) error {
	return normalizeTar(src, dst, nil, excluded)
}

// NormalizeDownload validates a single guest tree before returning it via MCP.
func NormalizeDownload(src io.Reader, dst io.Writer, guest string) error {
	return normalizeTar(src, dst, &downloadRoot{expected: path.Base(guest)}, nil)
}

func normalizeTar(src io.Reader, dst io.Writer, download *downloadRoot, excluded func(string) bool) error {
	input := &countedReader{r: src}
	tr := tar.NewReader(input)
	tw := tar.NewWriter(&boundedWriter{w: dst})
	policy := entryPolicy{seen: make(map[string]entryKind), download: download}
	markerStart := int64(0)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			if err := checkTarEnd(input, markerStart); err != nil {
				return err
			}
			if download != nil && download.original == "" {
				return invalid("missing transfer root")
			}
			return tw.Close()
		}
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidArchive, err)
		}
		name, mode, err := policy.accept(h)
		if err != nil {
			return err
		}
		if excluded != nil && excluded(name) {
			return invalid("protected entry")
		}
		if err := tw.WriteHeader(normalizedHeader(h, name, mode)); err != nil {
			return err
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := io.CopyN(tw, tr, h.Size); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					return invalid("truncated file content")
				}
				return err
			}
		}
		markerStart = roundBlock(input.n)
	}
}

// Create each spelling exactly once, including implicit parents. An existing
// directory with a different spelling is a collision on this filesystem.
func ensureDirectory(root *os.Root, created map[string]bool, name string, mode fs.FileMode) error {
	if name == "." || created[name] {
		return nil
	}
	if err := ensureDirectory(root, created, path.Dir(name), mode); err != nil {
		return err
	}
	if err := root.Mkdir(name, mode); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%w: conflicting directory: %w", ErrInvalidArchive, err)
		}
		return err
	}
	created[name] = true
	return nil
}

func extractInto(src io.Reader, root *os.Root, download *downloadRoot) error {
	input := &countedReader{r: src}
	tr := tar.NewReader(input)
	policy := entryPolicy{seen: make(map[string]entryKind), download: download}
	created := make(map[string]bool)
	markerStart := int64(0)
	var directories []struct {
		name string
		mode fs.FileMode
	}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			if err := checkTarEnd(input, markerStart); err != nil {
				return err
			}
			sort.Slice(directories, func(i, j int) bool {
				return strings.Count(directories[i].name, "/") > strings.Count(directories[j].name, "/")
			})
			for _, dir := range directories {
				if err := root.Chmod(dir.name, dir.mode.Perm()); err != nil {
					return err
				}
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidArchive, err)
		}
		name, mode, err := policy.accept(h)
		if err != nil {
			return err
		}
		if h.Typeflag == tar.TypeDir {
			if err := ensureDirectory(root, created, name, 0700); err != nil {
				return err
			}
			directories = append(directories, struct {
				name string
				mode fs.FileMode
			}{name, mode})
			markerStart = roundBlock(input.n)
			continue
		}
		if err := ensureDirectory(root, created, path.Dir(name), 0755); err != nil {
			return err
		}
		f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode.Perm())
		if err != nil {
			return err
		}
		_, copyErr := io.CopyN(f, tr, h.Size)
		if err := cmp.Or(copyErr, f.Close()); err != nil {
			if errors.Is(copyErr, io.EOF) || errors.Is(copyErr, io.ErrUnexpectedEOF) {
				return invalid("truncated file content")
			}
			return err
		}
		markerStart = roundBlock(input.n)
	}
}

func extractStage(src io.Reader, stage string, download *downloadRoot) error {
	root, err := os.OpenRoot(stage)
	if err != nil {
		return err
	}
	return cmp.Or(extractInto(src, root, download), root.Close())
}

// ExtractDownload publishes one tree, treating only the requested guest
// basename as a transport label when it is not portable.
func ExtractDownload(srcPath, destination, guest string) error {
	stage, err := os.MkdirTemp(filepath.Dir(destination), ".opensbx-transfer-stage-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	if err := cmp.Or(extractStage(f, stage, &downloadRoot{expected: path.Base(guest)}), f.Close()); err != nil {
		return err
	}
	return publishExact(stage, destination)
}

func publishExact(stage, destination string) error {
	items, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	if len(items) != 1 {
		return invalid("transfer must contain one top-level path")
	}
	return publishEntry(filepath.Join(stage, items[0].Name()), destination)
}

func publishEntry(source, destination string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("destination %q already exists", destination)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if info.IsDir() {
		return os.Rename(source, destination)
	}
	if !info.Mode().IsRegular() {
		return invalid("unexpected top-level entry")
	}
	return os.Link(source, destination)
}

// TarWriter applies the same path, metadata and size policy to selected local
// entries as CreateTarContents. The caller supplies already opened file data.
type TarWriter struct {
	out    *boundedWriter
	tw     *tar.Writer
	policy entryPolicy
	dryRun bool
}

// NewTarWriter accepts a nil destination to validate and measure the archive
// without reading file bodies.
func NewTarWriter(dst io.Writer) *TarWriter {
	w := &TarWriter{dryRun: dst == nil}
	if w.dryRun {
		dst = io.Discard
	}
	w.out = &boundedWriter{w: dst}
	w.tw = tar.NewWriter(w.out)
	w.policy.seen = make(map[string]entryKind)
	return w
}

func (w *TarWriter) header(name string, info os.FileInfo) error {
	h := &tar.Header{Name: name, Mode: int64(info.Mode().Perm()), ModTime: info.ModTime()}
	switch {
	case info.IsDir():
		h.Typeflag = tar.TypeDir
	case info.Mode().IsRegular():
		h.Typeflag, h.Size = tar.TypeReg, info.Size()
	default:
		return invalid("links and special files are not allowed")
	}
	clean, mode, err := w.policy.accept(h)
	if err != nil {
		return err
	}
	if err := w.tw.WriteHeader(normalizedHeader(h, clean, mode)); err != nil {
		return err
	}
	// Reserve the body, padding and two end blocks before reading a large file.
	body := roundBlock(h.Size)
	if w.out.n+body+2*blockSize > MaxTransferBytes {
		return invalid("actual output exceeds size limit")
	}
	if w.dryRun && h.Size != 0 {
		// Keep the exact header cost (including PAX) and skip the body.
		w.out.n += body
		w.tw = tar.NewWriter(w.out)
	}
	return nil
}

// Add writes one directory or regular file. src is unused for directories and
// dry runs. On error the caller must discard the archive.
func (w *TarWriter) Add(name string, info os.FileInfo, src io.Reader) error {
	if err := w.header(name, info); err != nil || info.IsDir() || w.dryRun {
		return err
	}
	if src == nil && info.Size() != 0 {
		return invalid("missing file content")
	}
	_, err := io.CopyN(w.tw, src, info.Size())
	return err
}

func (w *TarWriter) Close() error { return w.tw.Close() }

// OpenTarSource pins a single regular file for selective archiving. Check the
// handle, not just its name: a link can replace a file after directory lookup.
func OpenTarSource(dir *os.Root, name string, expected os.FileInfo) (*os.File, error) {
	if !expected.Mode().IsRegular() {
		return nil, invalid("links and special files are not allowed")
	}
	f, err := dir.OpenFile(name, tarReadFlags, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || !os.SameFile(info, expected) || info.Size() != expected.Size()) {
		err = invalid("source changed during selection")
	}
	if err == nil {
		err = checkTarLinks(f, expected, info)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// CreateTarContents writes a bounded archive of a regular file or a directory's
// contents. It rejects symlinks and special files, including a symlink root.
func CreateTarContents(srcPath string, dst io.Writer) error {
	rootInfo, err := os.Lstat(srcPath)
	if err != nil {
		return err
	}
	if !rootInfo.Mode().IsRegular() && !rootInfo.IsDir() {
		return fmt.Errorf("unsupported source %q", srcPath)
	}
	w := NewTarWriter(dst)
	add := func(file, name string, info os.FileInfo) error {
		if info.Mode()&os.ModeSymlink != 0 || (!info.Mode().IsRegular() && !info.IsDir()) {
			return fmt.Errorf("unsupported source entry %q", file)
		}
		if err := w.header(name, info); err != nil || info.IsDir() {
			return err
		}
		f, err := os.Open(file)
		if err != nil {
			return err
		}
		_, copyErr := io.CopyN(w.tw, f, info.Size())
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	if rootInfo.IsDir() {
		// TMPDIR may be inside the source. Exclude only the archive being
		// written, including when the paths use different spellings.
		var archive os.FileInfo
		if f, ok := dst.(*os.File); ok {
			archive, err = f.Stat()
			if err != nil {
				return err
			}
		}
		err = filepath.WalkDir(srcPath, func(file string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if file == srcPath {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if archive != nil && os.SameFile(archive, info) {
				return nil
			}
			rel, err := filepath.Rel(srcPath, file)
			if err != nil {
				return err
			}
			return add(file, filepath.ToSlash(rel), info)
		})
	} else {
		name := filepath.Base(srcPath)
		if name == "." || name == string(filepath.Separator) {
			err = fmt.Errorf("cannot archive filesystem root")
		} else {
			err = add(srcPath, name, rootInfo)
		}
	}
	if err != nil {
		return err
	}
	return w.Close()
}
