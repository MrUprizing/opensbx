package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/gin-gonic/gin"
)

func snapshotDTO(s sandbox.Snapshot) models.Snapshot {
	resources := models.ResourceLimits{CPUs: s.Resources.CPUs, Memory: s.Resources.MemoryMB}
	policy := securityDTO(s.Security, &resources)
	platform := s.Platform.OS + "/" + s.Platform.Architecture
	if s.Platform.Variant != "" {
		platform += "/" + s.Platform.Variant
	}
	return models.Snapshot{ID: string(s.ID), Name: s.Name, SandboxID: string(s.SandboxID), Runtime: s.Runtime,
		Trigger: s.Trigger, ParentSnapshotID: string(s.ParentSnapshotID), ClonedFrom: string(s.ClonedFrom), SourceGeneration: s.SourceGeneration, ExpiresAt: s.ExpiresAt, KeepLast: s.KeepLast,
		Platform: platform, Digest: s.Digest, Size: s.Size, CreatedAt: s.CreatedAt, Security: policy, Resources: resources}
}

func (f *facade) snapshots() (sandbox.Snapshots, error) {
	app, ok := f.app.(sandbox.Snapshots)
	if !ok {
		return nil, sandbox.ErrUnsupported
	}
	return app, nil
}

func (f *facade) createSnapshot(ctx context.Context, id, name string) (models.Snapshot, error) {
	app, err := f.snapshots()
	if err != nil {
		return models.Snapshot{}, err
	}
	x, err := app.CreateSnapshot(ctx, sandbox.SandboxID(id), name)
	return snapshotDTO(x), err
}

func (f *facade) getSnapshot(ctx context.Context, ref string) (models.Snapshot, error) {
	app, err := f.snapshots()
	if err != nil {
		return models.Snapshot{}, err
	}
	x, err := app.GetSnapshot(ctx, ref)
	return snapshotDTO(x), err
}

func (f *facade) listSnapshots(ctx context.Context) ([]models.Snapshot, error) {
	app, err := f.snapshots()
	if err != nil {
		return nil, err
	}
	items, err := app.ListSnapshots(ctx)
	out := make([]models.Snapshot, 0, len(items))
	for _, item := range items {
		out = append(out, snapshotDTO(item))
	}
	return out, err
}

func (f *facade) deleteSnapshot(ctx context.Context, ref string) error {
	app, err := f.snapshots()
	if err != nil {
		return err
	}
	return app.DeleteSnapshot(ctx, ref)
}

func (f *facade) restore(ctx context.Context, id string, req models.RestoreRequest, clone bool) (models.CreateSandboxResponse, error) {
	if id == "" {
		return models.CreateSandboxResponse{}, fmt.Errorf("%w: source id is required", sandbox.ErrInvalidInput)
	}
	if violation := checkCreateLimits(req.Timeout, req.Resources); violation != nil {
		return models.CreateSandboxResponse{}, fmt.Errorf("%w: %s", sandbox.ErrInvalidInput, violation.rest)
	}
	opts, err := creationOptions(models.CreateSandboxRequest{
		Name: req.Name, Tags: req.Tags,
		SandboxOptions: models.SandboxOptions{SnapshotPolicy: req.SnapshotPolicy, Env: req.Env, Ports: req.Ports, Timeout: req.Timeout, Resources: req.Resources, Security: req.Security},
	})
	if err != nil {
		return models.CreateSandboxResponse{}, err
	}
	app, err := f.snapshots()
	if err != nil {
		return models.CreateSandboxResponse{}, err
	}
	var x sandbox.Created
	if clone {
		x, err = app.Clone(ctx, sandbox.SandboxID(id), opts)
	} else {
		if !req.Confirm {
			return models.CreateSandboxResponse{}, fmt.Errorf("%w: set confirm=true to restore into a new sandbox; files may contain secrets", sandbox.ErrInvalidInput)
		}
		x, err = app.RestoreSnapshot(ctx, id, opts)
	}
	return createdDTO(x, err)
}

func snapshotBody[T any](c *gin.Context) (*T, bool) {
	var body *T
	if err := decodeSandboxJSON(c.Request.Body, &body); err == io.EOF {
		return new(T), true
	} else if err != nil {
		badRequest(c, "expected one JSON object with recognized snapshot options")
		return nil, false
	}
	return body, true
}

// Keep native diagnostics and staging paths private.
func snapshotResult(c *gin.Context, status int, data any, err error) {
	if err == nil {
		c.JSON(status, data)
		return
	}
	if errors.Is(err, sandbox.ErrSnapshotTooLarge) {
		c.JSON(http.StatusRequestEntityTooLarge, ErrorResponse{Code: "REQUEST_TOO_LARGE", Message: sandbox.ErrSnapshotTooLarge.Error()})
		return
	}
	for _, public := range []error{sandbox.ErrInvalidInput, sandbox.ErrUnsupported, sandbox.ErrNotFound, sandbox.ErrSnapshotNotFound,
		sandbox.ErrConflict, sandbox.ErrSnapshotConflict, sandbox.ErrSnapshotBusy, context.DeadlineExceeded} {
		if errors.Is(err, public) {
			// Cleanup errors can be joined with a public error. Never expose
			// the joined diagnostics (including private storage paths).
			if _, joined := err.(interface{ Unwrap() []error }); joined {
				err = public
			}
			internalError(c, err)
			return
		}
	}
	internalError(c, errors.New("snapshot operation failed"))
}

// @Summary Capture the root filesystem of a stopped sandbox
// @Tags snapshots
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Sandbox ID"
// @Param body body models.CreateSnapshotRequest false "Optional name"
// @Success 201 {object} models.Snapshot
// @Failure 400,404,409,413,503 {object} ErrorResponse
// @Router /sandboxes/{id}/snapshots [post]
func (h *Handler) createSnapshot(c *gin.Context) {
	if req, ok := snapshotBody[models.CreateSnapshotRequest](c); ok {
		result, err := h.app.createSnapshot(c.Request.Context(), c.Param("id"), req.Name)
		snapshotResult(c, http.StatusCreated, result, err)
	}
}

// @Summary List published snapshots
// @Description With view=tree, returns an object whose nodes array contains {snapshot, depth, missing_parent} in parent-first order.
// @Tags snapshots
// @Produce json
// @Security ApiKeyAuth
// @Param view query string false "Return the snapshot tree" Enums(tree)
// @Success 200 {array} models.Snapshot
// @Failure 400 {object} ErrorResponse
// @Router /snapshots [get]
func (h *Handler) listSnapshots(c *gin.Context) {
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil || len(query) != 0 && (len(query) != 1 || len(query["view"]) != 1 || query.Get("view") != "tree") {
		badRequest(c, "expected view=tree")
		return
	}
	if query.Has("view") {
		tree, err := h.app.snapshotTree(c.Request.Context())
		snapshotResult(c, http.StatusOK, tree, err)
		return
	}
	result, err := h.app.listSnapshots(c.Request.Context())
	snapshotResult(c, http.StatusOK, result, err)
}

func (f *facade) snapshotTree(ctx context.Context) (models.SnapshotTree, error) {
	app, err := f.snapshots()
	if err != nil {
		return models.SnapshotTree{}, err
	}
	nodes, err := app.SnapshotTree(ctx)
	tree := models.SnapshotTree{Nodes: make([]models.SnapshotNode, len(nodes))}
	for i, node := range nodes {
		tree.Nodes[i] = models.SnapshotNode{Snapshot: snapshotDTO(node.Snapshot), Depth: node.Depth, MissingParent: node.MissingParent}
	}
	return tree, err
}

func (f *facade) pruneSnapshots(ctx context.Context, req models.PruneRequest) (models.PruneReport, error) {
	if req.DryRun == req.Confirm {
		return models.PruneReport{}, fmt.Errorf("%w: choose either dry_run=true or confirm=true", sandbox.ErrInvalidInput)
	}
	app, err := f.snapshots()
	if err != nil {
		return models.PruneReport{}, err
	}
	report, err := app.PruneSnapshots(ctx, req.DryRun)
	items := func(rows []sandbox.PruneItem) []models.PruneItem {
		out := make([]models.PruneItem, len(rows))
		for i, row := range rows {
			out[i] = models.PruneItem{ID: string(row.ID), SandboxID: string(row.SandboxID), Size: row.Size, Reason: row.Reason}
		}
		return out
	}
	result := models.PruneReport{DryRun: report.DryRun, BudgetBytes: report.BudgetBytes, UsedBytes: report.UsedBytes,
		ReclaimableBytes: report.ReclaimableBytes, OverBudgetBytes: report.OverBudgetBytes, Candidates: items(report.Candidates),
		Protected: items(report.Protected), Deferred: make([]string, len(report.Deferred))}
	for i, id := range report.Deferred {
		result.Deferred[i] = string(id)
	}
	return result, err
}

// @Summary Preview or apply automatic snapshot retention
// @Tags snapshots
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param body body models.PruneRequest true "Set dry_run or confirm, exclusively"
// @Success 200 {object} models.PruneReport
// @Failure 400,500 {object} ErrorResponse
// @Router /snapshots/prune [post]
func (h *Handler) pruneSnapshots(c *gin.Context) {
	if c.Request.URL.RawQuery != "" {
		badRequest(c, "specify retention options in the JSON body")
		return
	}
	if req, ok := snapshotBody[models.PruneRequest](c); ok {
		report, err := h.app.pruneSnapshots(c.Request.Context(), *req)
		snapshotResult(c, http.StatusOK, report, err)
	}
}

// @Summary Inspect a snapshot
// @Tags snapshots
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Snapshot ID or name"
// @Success 200 {object} models.Snapshot
// @Failure 404 {object} ErrorResponse
// @Router /snapshots/{id} [get]
func (h *Handler) getSnapshot(c *gin.Context) {
	result, err := h.app.getSnapshot(c.Request.Context(), c.Param("id"))
	snapshotResult(c, http.StatusOK, result, err)
}

// @Summary Delete a snapshot without changing existing sandboxes
// @Tags snapshots
// @Security ApiKeyAuth
// @Param id path string true "Snapshot ID or name"
// @Success 204
// @Failure 404,409 {object} ErrorResponse
// @Router /snapshots/{id} [delete]
func (h *Handler) deleteSnapshot(c *gin.Context) {
	snapshotResult(c, http.StatusNoContent, nil, h.app.deleteSnapshot(c.Request.Context(), c.Param("id")))
}

// @Summary Create a sandbox from a snapshot
// @Tags snapshots
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Snapshot ID or name"
// @Param body body models.RestoreRequest true "Set confirm=true. Restored files may contain secrets."
// @Success 201 {object} models.CreateSandboxResponse
// @Failure 400,404,409,413 {object} ErrorResponse
// @Router /snapshots/{id}/restore [post]
func (h *Handler) restoreSnapshot(c *gin.Context) {
	if req, ok := snapshotBody[models.RestoreRequest](c); ok {
		result, err := h.app.restore(c.Request.Context(), c.Param("id"), *req, false)
		snapshotResult(c, http.StatusCreated, result, err)
	}
}

// @Summary Clone a stopped sandbox using a temporary filesystem capture
// @Tags snapshots
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Sandbox ID"
// @Param body body models.RestoreRequest false "Overrides"
// @Success 201 {object} models.CreateSandboxResponse
// @Failure 400,404,409,413,503 {object} ErrorResponse
// @Router /sandboxes/{id}/clone [post]
func (h *Handler) cloneSandbox(c *gin.Context) {
	if req, ok := snapshotBody[models.RestoreRequest](c); ok {
		result, err := h.app.restore(c.Request.Context(), c.Param("id"), *req, true)
		snapshotResult(c, http.StatusCreated, result, err)
	}
}
