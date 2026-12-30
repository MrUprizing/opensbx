package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"opensbx/internal/client"
	"opensbx/internal/transfer"
	"opensbx/internal/workspace"
	"opensbx/models"
)

type workspaceOptions struct {
	dir, git, ref, tarball, sha256, destination string
	dryRun                                      bool
}

func (w *workspaceOptions) bind(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.StringVar(&w.dir, "copy", "", "Copy the contents of local `DIR` into the sandbox (IMAGE only)")
	_ = cmd.MarkFlagDirname("copy")
	fs.BoolVar(&w.dryRun, "dry-run", false, "Preview --copy offline without creating a sandbox")
	fs.StringVar(&w.git, "git", "", "Import a public GitHub repository from its HTTPS `URL` (IMAGE only)")
	fs.StringVar(&w.ref, "ref", "", "Git `REF` to import with --git")
	fs.StringVar(&w.tarball, "tarball", "", "Import a tar or tar.gz from a public HTTPS `URL` with --sha256 (IMAGE only)")
	fs.StringVar(&w.sha256, "sha256", "", "Expected hexadecimal `SHA256` digest for --tarball")
	fs.StringVar(&w.destination, "destination", "/workspace", "Absolute guest `PATH` for --copy, --git or --tarball")
	cmd.MarkFlagsMutuallyExclusive("template", "snapshot", "copy", "git", "tarball")
	cmd.MarkFlagsRequiredTogether("tarball", "sha256")
}

func (w workspaceOptions) enabled() bool {
	return w.dir != "" || w.git != "" || w.tarball != ""
}

func (w workspaceOptions) validate(cmd *cobra.Command, args []string) error {
	fs := cmd.Flags()
	for _, name := range []string{"copy", "git", "ref", "tarball", "sha256"} {
		if fs.Changed(name) && strings.TrimSpace(fs.Lookup(name).Value.String()) == "" {
			return fmt.Errorf("--%s requires a nonempty value", name)
		}
	}
	if w.dryRun && w.dir == "" {
		return errors.New("--dry-run requires --copy DIR")
	}
	if w.ref != "" && w.git == "" {
		return errors.New("--ref requires --git URL")
	}
	if !w.enabled() {
		if fs.Changed("destination") {
			return errors.New("--destination requires --copy, --git or --tarball")
		}
		return nil
	}
	if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
		return errors.New("workspace import requires an IMAGE")
	}
	if !transfer.ValidDestination(w.destination) {
		return errors.New("--destination requires a clean absolute guest path below /")
	}
	return nil
}

func (w workspaceOptions) preview(ctx context.Context, out io.Writer, asJSON bool, mounts []models.Mount) error {
	report, err := workspace.Local(ctx, w.dir, nil)
	if err != nil {
		return err
	}
	return output(out, struct {
		workspace.Report
		Destination string         `json:"destination"`
		Mounts      []models.Mount `json:"mounts,omitempty"`
	}{report, w.destination, mounts}, asJSON)
}

func (w workspaceOptions) create(ctx context.Context, c *client.Client, create models.CreateSandboxRequest) (models.CreateSandboxResponse, error) {
	req := models.CreateWorkspaceRequest{CreateSandboxRequest: create, Destination: w.destination}
	if w.dir != "" {
		file, cleanup, err := transfer.Stage("opensbx-workspace-*.tar")
		if err != nil {
			return models.CreateSandboxResponse{}, err
		}
		defer cleanup()
		if _, err := workspace.Local(ctx, w.dir, file); err != nil {
			return models.CreateSandboxResponse{}, err
		}
		return c.CreateWorkspace(ctx, req, io.NewSectionReader(file, 0, transfer.MaxTransferBytes))
	}
	var archive *workspace.Archive
	var err error
	if w.git != "" {
		archive, err = workspace.Git(ctx, w.git, w.ref)
	} else {
		archive, err = workspace.Tarball(ctx, w.tarball, w.sha256)
	}
	if err != nil {
		return models.CreateSandboxResponse{}, err
	}
	defer archive.Cleanup()
	req.Commit = archive.Commit
	return c.CreateWorkspace(ctx, req, archive)
}
