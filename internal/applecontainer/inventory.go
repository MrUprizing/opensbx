package applecontainer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

type containerConfiguration struct {
	ID              string
	Labels          map[string]string
	Networks        []json.RawMessage
	Mounts          []nativeMount
	ReadOnly        bool
	CapDrop, CapAdd []string
	Image           struct{ Reference string }
	InitProcess     struct{ Environment []string }
	Resources       struct {
		CPUs          float64
		MemoryInBytes int64
	}
	PublishedPorts []struct {
		HostPort      int
		ContainerPort int
		Proto         string
		Count         int
	}
}

type containerInfo struct {
	Configuration containerConfiguration
	Status        struct {
		State       string
		StartedDate json.RawMessage
	}
}

func (c *Client) owned(id string) (*database.Sandbox, error) {
	if !validID(id) {
		return nil, sandbox.ErrNotFound
	}
	// Keep the public primary key for durable volume attachments.
	sb, err := c.repo.FindByNativeID(id)
	if err != nil {
		return nil, err
	}
	if sb == nil {
		return nil, sandbox.ErrNotFound
	}
	if sb.RuntimeKind != "container" || sb.AttemptToken != id {
		return nil, sandbox.ErrNotFound
	}
	return sb, nil
}
func validID(id string) bool {
	if !strings.HasPrefix(id, "opensbx-") || len(id) != len("opensbx-")+32 {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(id, "opensbx-"))
	return err == nil
}
func randomID(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

func (c *Client) lookup(ctx context.Context, id string) (containerInfo, error) {
	return c.lookupOwned(ctx, id, true)
}

func (c *Client) lookupOwned(ctx context.Context, id string, enforce bool) (containerInfo, error) {
	row, err := c.owned(id)
	if err != nil {
		return containerInfo{}, err
	}
	info, err := c.inventoryEntry(ctx, id)
	if err == nil && enforce {
		err = c.verifyConfiguration(ctx, row.ID, info, *row.Security)
	}
	return info, err
}

func (c *Client) inventoryEntry(ctx context.Context, id string) (containerInfo, error) {
	inventory, err := c.inventory(ctx)
	if err != nil {
		return containerInfo{}, err
	}
	return ownedInventoryEntry(inventory, id)
}

func (c *Client) inventory(ctx context.Context) (map[string]containerInfo, error) {
	all, err := c.listContainers(ctx)
	if err != nil {
		return nil, err
	}
	return indexContainers(all)
}

var errInventoryUnavailable = errors.New("runtime: Apple inventory transport unavailable")

func (c *Client) listContainers(ctx context.Context) ([]containerInfo, error) {
	if reader, ok := c.runner.(interface {
		snapshots(context.Context) ([]containerInfo, error)
	}); ok {
		all, err := reader.snapshots(ctx)
		if !errors.Is(err, errInventoryUnavailable) || ctx.Err() != nil {
			return all, err
		}
	}
	// List is read-only and permits exact missing-resource detection without
	// guessing from localized stderr. Never mutate resources absent from the DB.
	b, err := c.run(ctx, nil, "list", "--all", "--format", "json")
	if err != nil {
		return nil, err
	}
	var all []containerInfo
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, fmt.Errorf("invalid container list JSON: %w", err)
	}
	if !utf8.Valid(b) {
		return nil, errors.New("invalid container list JSON")
	}
	return all, nil
}

func indexContainers(all []containerInfo) (map[string]containerInfo, error) {
	if all == nil {
		return nil, errors.New("invalid container list JSON")
	}
	inventory := make(map[string]containerInfo, len(all))
	for _, info := range all {
		// Foreign containers need not use OpenSBX names, but every entry must
		// be identifiable before absence of an owned ID can be trusted.
		id := info.Configuration.ID
		if id == "" || strings.ContainsAny(id, `/\`) ||
			strings.IndexFunc(id, unicode.IsSpace) >= 0 || strings.IndexFunc(id, unicode.IsControl) >= 0 {
			return nil, errors.New("invalid container list identity")
		}
		if token := info.Configuration.Labels[ownerLabel]; validID(token) && token != id {
			return nil, errors.New("container ownership label mismatch")
		}
		if _, exists := inventory[id]; exists {
			return nil, errors.New("duplicate container list identity")
		}
		inventory[id] = info
	}
	return inventory, nil
}

// Only look up IDs from the selected repository or a local create attempt.
func ownedInventoryEntry(inventory map[string]containerInfo, id string) (containerInfo, error) {
	if !validID(id) {
		return containerInfo{}, errors.New("invalid Apple container ownership identity")
	}
	info, found := inventory[id]
	if !found {
		return containerInfo{}, sandbox.ErrNotFound
	}
	if info.Configuration.Labels[ownerLabel] != id {
		return containerInfo{}, errors.New("container ownership label mismatch")
	}
	if info.Configuration.Resources.CPUs <= 0 || info.Configuration.Resources.MemoryInBytes <= 0 {
		return containerInfo{}, errors.New("incomplete Apple container resource JSON")
	}
	switch info.Status.State {
	case "running", "stopped", "stopping", "unknown":
	default:
		return containerInfo{}, errors.New("unsupported container state in JSON")
	}
	return info, nil
}

func dateString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var seconds float64
	if len(raw) > 0 && string(raw) != "null" && json.Unmarshal(raw, &seconds) == nil {
		// Foundation's default Date encoding is seconds since 2001-01-01.
		return time.Unix(978307200+int64(seconds), int64((seconds-math.Floor(seconds))*1e9)).UTC().Format(time.RFC3339Nano)
	}
	return ""
}

type sandboxTiming struct {
	expiresAt  *time.Time
	finishedAt string
}

func (c *Client) timingLocked(id string) sandboxTiming {
	timing := sandboxTiming{finishedAt: c.finished[id]}
	if e := c.timers[id]; e != nil {
		at := e.at
		timing.expiresAt = &at
	}
	return timing
}

func sandboxDetail(sb database.Sandbox, info containerInfo, timing sandboxTiming) (runtimeio.SandboxDetail, error) {
	ports, err := networkPorts(info)
	if err != nil {
		return runtimeio.SandboxDetail{}, err
	}
	d := runtimeio.SandboxDetail{ID: sb.NativeID, Name: sb.Name, Image: sb.ImageRoot, Status: info.Status.State, Running: info.Status.State == "running", Ports: keys(ports), Resources: runtimeio.ResourceLimits{CPUs: info.Configuration.Resources.CPUs, Memory: info.Configuration.Resources.MemoryInBytes / (1024 * 1024)}, StartedAt: dateString(info.Status.StartedDate), FinishedAt: timing.finishedAt, ExpiresAt: timing.expiresAt}
	return d, nil
}

func (c *Client) detailLocked(ctx context.Context, id string) (runtimeio.SandboxDetail, error) {
	info, err := c.lookup(ctx, id)
	if err != nil {
		return runtimeio.SandboxDetail{}, err
	}
	sb, err := c.owned(id)
	if err != nil {
		return runtimeio.SandboxDetail{}, err
	}
	c.mu.Lock()
	timing := c.timingLocked(id)
	c.mu.Unlock()
	return sandboxDetail(*sb, info, timing)
}
func (c *Client) Inspect(ctx context.Context, id string) (runtimeio.SandboxDetail, error) {
	unlock, lockErr := c.lifecycle.Lock(ctx, id)
	if lockErr != nil {
		return runtimeio.SandboxDetail{}, lockErr
	}
	defer unlock()
	return c.detailLocked(ctx, id)
}
func (c *Client) List(ctx context.Context) ([]runtimeio.SandboxSummary, error) {
	_, rows, err := c.repo.ListInventory(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]runtimeio.SandboxSummary, 0, len(rows))
	if len(rows) == 0 {
		return result, nil
	}
	for _, row := range rows {
		if row.RuntimeKind != "container" || !validID(row.NativeID) || row.AttemptToken != row.NativeID {
			return nil, errors.New("invalid Apple container ownership identity")
		}
	}
	inventory, err := c.inventory(ctx)
	if err != nil {
		return nil, err
	}
	// Snapshot only process-local timing under the map mutex. Neither
	// the CLI inventory nor reconciliation should block Stop or TTL callbacks.
	timings := make(map[string]sandboxTiming, len(rows))
	c.mu.Lock()
	for _, row := range rows {
		timings[row.NativeID] = c.timingLocked(row.NativeID)
	}
	c.mu.Unlock()
	for _, row := range rows {
		row.ID = row.NativeID
		info, err := ownedInventoryEntry(inventory, row.ID)
		if errors.Is(err, sandbox.ErrNotFound) {
			result = append(result, runtimeio.SandboxSummary{ID: row.ID, Name: row.Name, Image: row.ImageRoot, Status: "removed", State: "removed", Ports: keys(row.Ports)})
			continue
		}
		if err != nil {
			return nil, err
		}
		d, err := sandboxDetail(row, info, timings[row.ID])
		if err != nil {
			return nil, err
		}
		result = append(result, runtimeio.SandboxSummary{ID: d.ID, Name: d.Name, Image: d.Image, Status: d.Status, State: d.Status, Ports: d.Ports, ExpiresAt: d.ExpiresAt})
	}
	return result, nil
}
