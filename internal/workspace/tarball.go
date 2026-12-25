package workspace

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"opensbx/internal/transfer"
)

// Archive exposes a verified, filtered tar for upload. The caller must defer Cleanup.
type Archive struct {
	io.Reader
	Commit  string
	Cleanup func()
}

// Tarball verifies SHA-256 over the downloaded bytes (including gzip framing)
// before returning the staged data to the caller.
func Tarball(ctx context.Context, raw, digest string) (*Archive, error) {
	ctx, cancel := context.WithTimeout(ctx, remoteTimeout)
	defer cancel()
	return tarball(ctx, remoteClient(), raw, digest)
}

func tarball(ctx context.Context, client *http.Client, raw, digest string) (*Archive, error) {
	var want [sha256.Size]byte
	if len(digest) != hex.EncodedLen(len(want)) {
		return nil, errors.New("workspace tarball requires a SHA-256 digest")
	}
	if _, err := hex.Decode(want[:], []byte(digest)); err != nil {
		return nil, errors.New("invalid workspace SHA-256 digest")
	}
	return importArchive(ctx, client, raw, want[:], "")
}

func importArchive(ctx context.Context, client *http.Client, raw string, digest []byte, commit string) (*Archive, error) {
	body, err := remoteGet(ctx, client, raw, maxDownloadBytes)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	// Stage a single private tar, never host paths derived from the archive.
	stage, cleanup, err := transfer.Stage("opensbx-workspace-*")
	if err != nil {
		return nil, err
	}
	if err := stageArchive(ctx, body, digest, commit, stage, maxDownloadBytes, transfer.MaxTransferBytes); err != nil {
		cleanup()
		return nil, err
	}
	return &Archive{Reader: io.NewSectionReader(stage, 0, transfer.MaxTransferBytes), Commit: commit, Cleanup: cleanup}, nil
}

func stageArchive(ctx context.Context, src io.Reader, digest []byte, commit string, dst io.Writer, download, expanded int64) error {
	raw := &io.LimitedReader{R: localReader{ctx, src}, N: download + 1}
	sum := sha256.New()
	buf := bufio.NewReader(io.TeeReader(raw, sum))
	var decoded io.Reader = buf
	if magic, _ := buf.Peek(2); bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		gz, err := gzip.NewReader(buf)
		if err != nil {
			return err
		}
		defer gz.Close()
		decoded = gz
	}
	input := &io.LimitedReader{R: localReader{ctx, decoded}, N: expanded + 1}
	err := filterArchive(ctx, input, commit, dst)
	if raw.N == 0 || input.N == 0 {
		return errors.New("workspace archive exceeds size limit")
	}
	if err != nil {
		return err
	}
	if commit == "" && !bytes.Equal(digest, sum.Sum(nil)) {
		return errors.New("workspace tarball SHA-256 mismatch")
	}
	return ctx.Err()
}

func filterArchive(ctx context.Context, src *io.LimitedReader, commit string, dst io.Writer) error {
	tr, tw := tar.NewReader(src), transfer.NewTarWriter(dst)
	var wrapper string
	var padding int64
	remaining := int64(transfer.MaxTransferBytes)
	for count := 0; ; count++ {
		before := src.N
		h, err := tr.Next()
		if err == io.EOF {
			// Next also returns EOF for a missing end marker. Require the
			// previous entry's padding and both 512-byte end blocks.
			if before-src.N != padding+1024 || commit != "" && wrapper == "" {
				return transfer.ErrInvalidArchive
			}
			if err := checkArchivePadding(src); err != nil {
				return err
			}
			return tw.Close()
		}
		if err != nil {
			return fmt.Errorf("%w: %w", transfer.ErrInvalidArchive, err)
		}
		if count >= transfer.MaxTarEntries || h.Size < 0 || h.Size > remaining {
			return fmt.Errorf("%w: archive exceeds workspace limits", transfer.ErrInvalidArchive)
		}
		remaining -= h.Size
		padding = (-h.Size) & 511
		// git archive can prepend a global PAX commit ID.
		if count == 0 && h.Typeflag == tar.TypeXGlobalHeader && len(h.PAXRecords) == 1 && h.PAXRecords["comment"] != "" {
			if commit != "" && h.PAXRecords["comment"] != commit {
				return errors.New("GitHub archive commit mismatch")
			}
			continue
		}
		name, err := archiveName(h, wrapper)
		if err != nil {
			return err
		}
		if commit != "" && wrapper == "" {
			if h.Typeflag != tar.TypeDir || strings.Contains(name, "/") || !strings.HasSuffix(name, "-"+commit) {
				return errors.New("invalid GitHub archive root")
			}
			wrapper = name + "/"
			continue
		}
		if name == "" {
			continue
		}
		content := localReader{ctx, tr}
		if Protected(name) {
			if _, err := io.CopyN(io.Discard, content, h.Size); err != nil {
				return err
			}
			continue
		}
		h.Mode &= 0777
		if err := tw.Add(name, h.FileInfo(), content); err != nil {
			return err
		}
	}
}

func archiveName(h *tar.Header, wrapper string) (string, error) {
	name := h.Name
	if !utf8.ValidString(name) {
		return "", transfer.ErrInvalidArchive
	}
	switch h.Typeflag {
	case tar.TypeDir:
		if h.Size != 0 {
			return "", transfer.ErrInvalidArchive
		}
		name = strings.TrimSuffix(name, "/")
		if name == "." && wrapper == "" {
			return "", nil
		}
	case tar.TypeReg:
	default:
		return "", fmt.Errorf("%w: links and special files are not allowed", transfer.ErrInvalidArchive)
	}
	if wrapper == "" {
		name = strings.TrimPrefix(name, "./")
	} else {
		var ok bool
		if name, ok = strings.CutPrefix(name, wrapper); !ok {
			return "", errors.New("unexpected GitHub archive root")
		}
	}
	return transfer.ValidateTarPath(name)
}

// Read all zero padding through EOF to verify the gzip trailer and hash the
// complete HTTP body. tar.Reader stops at the two end blocks.
func checkArchivePadding(src io.Reader) error {
	var block [512]byte
	for {
		_, err := io.ReadFull(src, block[:])
		if err == io.EOF {
			return nil
		}
		if err != nil || block != [512]byte{} {
			return transfer.ErrInvalidArchive
		}
	}
}
