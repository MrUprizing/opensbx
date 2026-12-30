package models

import "time"

type ImageMetrics struct {
	Runtime    string    `json:"runtime"`
	Image      string    `json:"image"`
	Creations  int64     `json:"creations"`
	AverageMS  float64   `json:"average_provisioning_ms"`
	WarmHits   int64     `json:"warm_hits"`
	WarmMisses int64     `json:"warm_misses"`
	LastUsed   time.Time `json:"last_used"`
}

type WarmRequest struct {
	Security *SecurityOptions `json:"security,omitempty"`
	Image    string           `json:"image"`
	Count    int              `json:"count"`
}

type RemoveWarmRequest struct {
	Image string `json:"image,omitempty"`
	All   bool   `json:"all,omitempty"`
}

type WarmStatus struct {
	Image    string     `json:"image"`
	Network  string     `json:"network,omitempty"`
	Mode     string     `json:"mode"`
	Paused   bool       `json:"paused,omitempty"` // Automatic warming suspended by host memory pressure.
	Ready    int        `json:"ready"`
	Target   int        `json:"target"`
	LastUsed *time.Time `json:"last_used,omitempty"`
}

type WarmHistoryEntry struct {
	Image    string    `json:"image"`
	LastUsed time.Time `json:"last_used"`
}

type WarmHistory struct {
	Enabled bool               `json:"enabled"`
	Images  []WarmHistoryEntry `json:"images"`
}
