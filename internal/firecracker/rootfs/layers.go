//go:build linux

package rootfs

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"slices"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/klauspost/compress/zstd"

	"opensbx/internal/images"
	"opensbx/internal/sandbox"
)

const (
	maxMetadata = 16 << 20
	maxEntries  = 300_000
	maxNames    = 64 << 20
)

type source struct {
	content v1.Image
	layers  []v1.Descriptor
	config  v1.ConfigFile
	raw     []byte
	key     string
}

func variant(arch, value string) string {
	if arch == "arm64" && value == "v8" || arch == "amd64" && value == "v1" {
		return ""
	}
	return value
}

func validate(ctx context.Context, img sandbox.Image) (*source, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if img.Content == nil || img.Validate == nil {
		return nil, errors.New("missing pinned OCI source")
	}
	if err := img.Validate(ctx); err != nil {
		return nil, err
	}
	if _, err := v1.NewHash(img.RootDigest); err != nil {
		return nil, errors.New("invalid OCI root digest")
	}
	raw, err := img.Content.RawManifest()
	if err != nil {
		return nil, err
	}
	var m v1.Manifest
	if len(raw) > maxMetadata || digest(raw) != img.ManifestDigest || json.Unmarshal(raw, &m) != nil ||
		m.SchemaVersion != 2 || m.Config.Digest.String() != img.ConfigDigest || len(m.Layers) > 1024 {
		return nil, errors.New("invalid OCI manifest or config identity")
	}
	raw, err = img.Content.RawConfigFile()
	if err != nil {
		return nil, err
	}
	var cfg v1.ConfigFile
	if len(raw) > maxMetadata || int64(len(raw)) != m.Config.Size || digest(raw) != img.ConfigDigest ||
		json.Unmarshal(raw, &cfg) != nil || cfg.RootFS.Type != "layers" || len(cfg.RootFS.DiffIDs) != len(m.Layers) {
		return nil, errors.New("invalid OCI configuration or diff IDs")
	}
	p := img.Platform
	if cfg.OS != "linux" || p.OS != cfg.OS || p.Architecture != cfg.Architecture ||
		(p.Architecture != "arm64" && p.Architecture != "amd64") ||
		variant(cfg.Architecture, cfg.Variant) != variant(p.Architecture, p.Variant) {
		return nil, fmt.Errorf("%w: Firecracker image platform", sandbox.ErrUnsupported)
	}
	key := sha256.Sum256(fmt.Appendf(nil, "rootfs-v2:%s:%s:%s:%q", img.RootDigest, img.ManifestDigest, img.ConfigDigest, p))
	return &source{img.Content, m.Layers, cfg, raw, fmt.Sprintf("%x", key)}, ctx.Err()
}

func digest(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// A guest inode never becomes a host path. Keep file bytes in one private
// spool and share inode pointers for hard links, even across replacements.
type inode struct {
	header tar.Header
	offset int64
	links  int
	kids   map[string]*inode
}

type tree struct {
	root        inode
	entries     int
	names, size int64
	compressed  int64
	expanded    int64
}

func (s *source) unpack(ctx context.Context, spool io.Writer) (*tree, error) {
	t := &tree{root: inode{header: tar.Header{Typeflag: tar.TypeDir, Mode: 0755}, kids: make(map[string]*inode)}}
	for i, d := range s.layers {
		if err := t.layer(ctx, s.content, d, s.config.RootFS.DiffIDs[i], spool); err != nil {
			return nil, fmt.Errorf("OCI layer %d: %w", i, err)
		}
	}
	return t, ctx.Err()
}

func (t *tree) layer(ctx context.Context, img v1.Image, d v1.Descriptor, diff v1.Hash, spool io.Writer) error {
	if d.Size < 0 || d.Size > images.MaxArchiveBytes-t.compressed {
		return errors.New("compressed rootfs exceeds limit")
	}
	t.compressed += d.Size
	layer, err := img.LayerByDigest(d.Digest)
	if err != nil {
		return err
	}
	rc, err := layer.Compressed()
	if err != nil {
		return err
	}
	defer rc.Close()
	compressed, expanded := sha256.New(), sha256.New()
	input := &io.LimitedReader{R: contextReader{ctx, rc}, N: d.Size + 1}
	raw := io.TeeReader(input, compressed)
	var decoded io.Reader
	switch mt := string(d.MediaType); {
	case strings.HasSuffix(mt, ".gzip"), strings.HasSuffix(mt, "+gzip"):
		gz, err := gzip.NewReader(raw)
		if err != nil {
			return err
		}
		defer gz.Close()
		decoded = gz
	case strings.HasSuffix(mt, "+zstd"):
		z, err := zstd.NewReader(raw, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(128<<20))
		if err != nil {
			return err
		}
		defer z.Close()
		decoded = z
	case strings.HasSuffix(mt, ".tar"):
		decoded = raw
	default:
		return errors.New("unsupported OCI layer encoding")
	}
	limit := &io.LimitedReader{R: contextReader{ctx, decoded}, N: images.MaxArchiveBytes - t.expanded + 1}
	r := io.TeeReader(limit, expanded)
	if err := t.apply(tar.NewReader(r), spool); err != nil {
		return err
	}
	// Include tar padding and the compression trailer in the proofs.
	var padding [32 << 10]byte
	for {
		n, err := r.Read(padding[:])
		for _, b := range padding[:n] {
			if b != 0 {
				return errors.New("unexpected data after OCI tar")
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	t.expanded = images.MaxArchiveBytes + 1 - limit.N
	if limit.N == 0 || input.N != 1 || fmt.Sprintf("%x", compressed.Sum(nil)) != d.Digest.Hex ||
		fmt.Sprintf("%x", expanded.Sum(nil)) != diff.Hex {
		return errors.New("OCI layer size, digest or diff ID mismatch")
	}
	return nil
}

func clean(name string) (string, error) {
	if name == "" || len(name) >= 4096 || path.IsAbs(name) || strings.ContainsAny(name, "\\\x00") {
		return "", errors.New("invalid OCI path")
	}
	nameParts := strings.Split(name, "/")
	if len(nameParts) > 128 {
		return "", errors.New("OCI path too deep")
	}
	for i, part := range nameParts {
		if part == ".." || len(part) > 255 || (strings.HasPrefix(part, ".wh.") && i != len(nameParts)-1) {
			return "", errors.New("invalid OCI path component")
		}
	}
	// A PAX value can be a substring of a much larger header.
	return strings.Clone(path.Clean(name)), nil
}

// Never traverse symlinks, including links from lower layers. Implicit
// directories count against the inode budget just like explicit headers.
func (t *tree) directory(name string, create bool) (*inode, error) {
	cur := &t.root
	if name == "." {
		return cur, nil
	}
	for part := range strings.SplitSeq(name, "/") {
		next := cur.kids[part]
		if next == nil {
			if !create {
				return nil, nil
			}
			t.entries++
			if t.entries > maxEntries {
				return nil, errors.New("too many OCI entries")
			}
			next = &inode{header: tar.Header{Typeflag: tar.TypeDir, Mode: 0755}, kids: make(map[string]*inode)}
			cur.kids[part] = next
		}
		if next.kids == nil {
			return nil, errors.New("non-directory OCI path ancestor")
		}
		cur = next
	}
	return cur, nil
}

func (t *tree) whiteout(name string, h *tar.Header) error {
	target := strings.TrimPrefix(path.Base(name), ".wh.")
	if h.Typeflag != tar.TypeReg || h.Size != 0 || target == "" || target == "." || target == ".." {
		return errors.New("invalid OCI whiteout")
	}
	dir, err := t.directory(path.Dir(name), false)
	if err != nil || dir == nil {
		return err
	}
	if target == ".wh..opq" {
		dir.kids = make(map[string]*inode)
	} else {
		delete(dir.kids, target)
	}
	return nil
}

func (t *tree) apply(tr *tar.Reader, spool io.Writer) error {
	// Whiteouts affect only lower layers, irrespective of archive order.
	var pending []*inode
	buf := make([]byte, 64<<10)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		t.entries++
		t.names += int64(len(h.Name) + len(h.Linkname))
		if t.entries > maxEntries || t.names > maxNames || h.Size < 0 || h.Size > images.MaxArchiveBytes-t.size {
			return errors.New("OCI rootfs exceeds limits")
		}
		for key := range h.PAXRecords {
			if strings.HasPrefix(key, "GNU.sparse.") {
				return errors.New("unsupported sparse OCI entry")
			}
		}
		name, err := clean(h.Name)
		if err != nil {
			return err
		}
		if strings.HasPrefix(path.Base(name), ".wh.") {
			if err := t.whiteout(name, h); err != nil {
				return err
			}
			continue
		}
		if h.Uid < 0 || h.Gid < 0 || int64(h.Uid) >= math.MaxUint32 || int64(h.Gid) >= math.MaxUint32 ||
			h.Typeflag != tar.TypeReg && h.Size != 0 || name == "." && h.Typeflag != tar.TypeDir {
			return errors.New("invalid OCI entry metadata")
		}
		// Re-encode only known metadata; never forward arbitrary PAX controls.
		n := &inode{offset: t.size, header: tar.Header{Name: name, Typeflag: h.Typeflag, Mode: h.Mode & 07777,
			Uid: h.Uid, Gid: h.Gid, ModTime: h.ModTime, Size: h.Size, Format: tar.FormatPAX}}
		switch h.Typeflag {
		case tar.TypeReg:
			const capability = "SCHILY.xattr.security.capability"
			if value, ok := h.PAXRecords[capability]; ok {
				if len(value) > 24 {
					return errors.New("invalid OCI file capabilities")
				}
				n.header.PAXRecords = map[string]string{capability: strings.Clone(value)}
			}
			if _, err := io.CopyBuffer(spool, tr, buf); err != nil {
				return err
			}
			t.size += h.Size
		case tar.TypeDir:
			n.kids = make(map[string]*inode)
		case tar.TypeSymlink:
			if h.Linkname == "" || len(h.Linkname) >= 4096 || strings.ContainsRune(h.Linkname, 0) {
				return errors.New("invalid OCI symlink")
			}
			n.header.Linkname = strings.Clone(h.Linkname)
		case tar.TypeLink:
			n.header.Linkname, err = clean(h.Linkname)
			if err != nil {
				return err
			}
		default:
			return errors.New("unsupported OCI entry type")
		}
		pending = append(pending, n)
	}
	for _, n := range pending {
		if err := t.insert(n); err != nil {
			return err
		}
	}
	return nil
}

func (t *tree) insert(n *inode) error {
	name := n.header.Name
	if name == "." {
		t.root.header = n.header
		return nil
	}
	dir, err := t.directory(path.Dir(name), true)
	if err != nil {
		return err
	}
	base := path.Base(name)
	if n.header.Typeflag == tar.TypeLink {
		target := n.header.Linkname
		parent, err := t.directory(path.Dir(target), false)
		if err != nil || parent == nil {
			return errors.New("invalid OCI hardlink parent")
		}
		n = parent.kids[path.Base(target)]
		if n == nil || n.header.Typeflag != tar.TypeReg || n.links >= 64999 {
			return errors.New("invalid OCI hardlink target")
		}
		n.links++
	}
	if old := dir.kids[base]; old != nil && old.kids != nil && n.kids != nil {
		n.kids = old.kids
	}
	dir.kids[base] = n
	return nil
}

func (t *tree) archive(ctx context.Context, spool io.ReaderAt, out io.Writer) error {
	tw := tar.NewWriter(out)
	seen := make(map[*inode]string)
	buf := make([]byte, 64<<10)
	var emit func(string, *inode) error
	emit = func(name string, n *inode) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		h := n.header
		h.Name = name
		if n.links != 0 {
			if first, ok := seen[n]; ok {
				h.Typeflag, h.Linkname, h.Size, h.PAXRecords = tar.TypeLink, first, 0, nil
			} else {
				seen[n] = name
			}
		}
		if err := tw.WriteHeader(&h); err != nil {
			return err
		}
		if h.Size != 0 {
			src := io.NewSectionReader(spool, n.offset, h.Size)
			if _, err := io.CopyBuffer(tw, contextReader{ctx, src}, buf); err != nil {
				return err
			}
		}
		names := make([]string, 0, len(n.kids))
		for child := range n.kids {
			names = append(names, child)
		}
		slices.Sort(names)
		for _, child := range names {
			if err := emit(path.Join(name, child), n.kids[child]); err != nil {
				return err
			}
		}
		return nil
	}
	if err := emit(".", &t.root); err != nil {
		return err
	}
	return tw.Close()
}
