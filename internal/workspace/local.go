// Package workspace prepares project contents for transfer to a sandbox.
package workspace

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"

	"opensbx/internal/transfer"
)

// Report describes the selected entries in archive order. Bytes counts file
// contents only. An excluded subtree counts once, without inspecting children.
type Report struct {
	Files       int      `json:"files"`
	Directories int      `json:"directories"`
	Bytes       int64    `json:"bytes"`
	Excluded    int      `json:"excluded"`
	Paths       []string `json:"paths"`
}

type localProject struct {
	archive os.FileInfo
	writer  *transfer.TarWriter
	report  Report
}

// Local archives the contents of root, or performs the same selection and
// budget checks without reading file bodies (except .gitignore) if dst is nil.
// Discard any partial output on error.
func Local(ctx context.Context, root string, dst io.Writer) (Report, error) {
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	if root == "" {
		return Report{}, errors.New("missing workspace directory")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return Report{}, err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return Report{}, err
	}
	if !info.IsDir() || filepath.Dir(root) == root || Protected(filepath.Base(root)) {
		return Report{}, errors.New("expected an unprotected workspace directory")
	}
	// Resolve the final component as a directory even if it is replaced
	// between Lstat and OpenRoot (in particular, never open a FIFO).
	dir, err := os.OpenRoot(root + string(os.PathSeparator) + ".")
	if err != nil {
		return Report{}, err
	}
	defer dir.Close()

	p := localProject{writer: transfer.NewTarWriter(dst), report: Report{Paths: []string{}}}
	if file, ok := dst.(*os.File); ok {
		p.archive, err = file.Stat()
		if err != nil {
			return Report{}, err
		}
	}
	if err := p.walk(ctx, dir, info, "", 0, nil); err != nil {
		return Report{}, err
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	if err := p.writer.Close(); err != nil {
		return Report{}, err
	}
	return p.report, nil
}

// Pin each directory separately. Opening a full relative path from the top
// could follow a replaced parent into an excluded sibling inside the root.
func (p *localProject) walk(ctx context.Context, dir *os.Root, expected os.FileInfo, prefix string, depth int, rules []ignoreRule) error {
	opened, err := dir.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(expected, opened) {
		return errors.New("workspace directory changed during selection")
	}
	rules, err = readIgnore(dir, depth, rules)
	if err != nil {
		return fmt.Errorf("%s.gitignore: %w", prefix, err)
	}
	entries, err := p.selectEntries(ctx, dir, prefix, rules)
	if err != nil {
		return err
	}
	for _, info := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := prefix + info.Name()
		if info.IsDir() {
			child, err := dir.OpenRoot(info.Name() + "/.")
			if err != nil {
				return err
			}
			err = p.writer.Add(name, info, nil)
			if err == nil {
				p.report.Paths = append(p.report.Paths, name)
				err = p.walk(ctx, child, info, name+"/", depth+1, rules)
			}
			child.Close()
			if err != nil {
				return err
			}
			continue
		}
		f, err := transfer.OpenTarSource(dir, info.Name(), info)
		if err != nil {
			return fmt.Errorf("%q: %w", name, err)
		}
		if err := cmp.Or(p.writer.Add(name, info, localReader{ctx, f}), f.Close()); err != nil {
			return err
		}
		p.report.Paths = append(p.report.Paths, name)
	}
	return nil
}

// Read in batches and retain only selected entries, bounding the sort even
// when a project contains many ignored files.
func (p *localProject) selectEntries(ctx context.Context, dir *os.Root, prefix string, rules []ignoreRule) ([]os.FileInfo, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var selected []os.FileInfo
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		names, err := f.Readdirnames(256)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		for _, base := range names {
			name := prefix + base
			if Protected(name) {
				p.report.Excluded++
				continue
			}
			info, err := dir.Lstat(base)
			if err != nil {
				return nil, err
			}
			if p.archive != nil && os.SameFile(p.archive, info) {
				continue
			}
			if ignored(rules, name, info.IsDir()) {
				p.report.Excluded++
				continue
			}
			if _, err := transfer.ValidateTarPath(name); err != nil {
				return nil, err
			}
			if !utf8.ValidString(name) || (!info.IsDir() && !info.Mode().IsRegular()) {
				return nil, fmt.Errorf("unsupported workspace entry %q", name)
			}
			if info.IsDir() {
				p.report.Directories++
			} else {
				p.report.Files++
				if info.Size() > transfer.MaxTransferBytes-p.report.Bytes {
					return nil, fmt.Errorf("%w: workspace exceeds size limit", transfer.ErrInvalidArchive)
				}
				p.report.Bytes += info.Size()
			}
			if p.report.Files+p.report.Directories > transfer.MaxTarEntries {
				return nil, fmt.Errorf("%w: too many workspace entries", transfer.ErrInvalidArchive)
			}
			selected = append(selected, info)
		}
	}
	slices.SortFunc(selected, func(a, b os.FileInfo) int { return cmp.Compare(a.Name(), b.Name()) })
	return selected, nil
}

type localReader struct {
	ctx context.Context
	src io.Reader
}

func (r localReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(b)
}
