package models

import "time"

type Mount struct {
	Volume      string `json:"volume" binding:"required"`
	Version     string `json:"version,omitempty"`
	Destination string `json:"destination" binding:"required"`
	ReadOnly    bool   `json:"read_only,omitempty"`
}

type CreateVolumeRequest struct {
	Name    string `json:"name" binding:"required"`
	SizeMiB *int64 `json:"size_mib,omitempty" minimum:"1"`
}

type CreateVolumeVersionRequest struct {
	Name string `json:"name" binding:"required"`
}

type Volume struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	ParentID    string    `json:"parent_id,omitempty"`
	Runtime     string    `json:"runtime"`
	SizeMiB     int64     `json:"size_mib"`     // Zero means no quota was requested.
	CapacityMiB int64     `json:"capacity_mib"` // Zero means no known fixed capacity.
	CreatedAt   time.Time `json:"created_at"`
	Attachments []string  `json:"attachments"`
}
