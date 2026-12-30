package models

// CapabilitiesResponse is the public, non-secret runtime diagnostics contract.
type CapabilitiesResponse struct {
	Recovery     *RecoverySummary       `json:"recovery,omitempty"`
	Runtime      string                 `json:"runtime"`
	Isolation    string                 `json:"isolation"`
	Version      string                 `json:"version"`
	Platform     CapabilityPlatform     `json:"platform"`
	Profile      string                 `json:"profile"`
	Security     CapabilitySecurity     `json:"security"`
	Availability CapabilityAvailability `json:"availability"`
}

type RecoverySummary struct {
	Pending          int   `json:"pending"`
	Retrying         int   `json:"retrying"`
	OldestAgeSeconds int64 `json:"oldest_age_seconds"`
}

type CapabilityPlatform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Variant      string `json:"variant,omitempty"`
}

type CapabilitySecurity struct {
	NetworkNone         bool `json:"network_none"`
	ReadOnly            bool `json:"read_only"`
	DropAllCapabilities bool `json:"drop_all_capabilities"`
	NoNewPrivileges     bool `json:"no_new_privileges"`
	PIDs                bool `json:"pids"`
	Storage             bool `json:"storage"`
	BoundedTmp          bool `json:"bounded_tmp"`
}

type CapabilityAvailability struct {
	Volumes        bool `json:"volumes"`
	VolumeQuota    bool `json:"volume_quota"`
	VolumeVersions bool `json:"volume_versions"`
	Workspace      bool `json:"workspace"`
	Snapshots      bool `json:"snapshots"`
	Pause          bool `json:"pause"`
	FractionalCPU  bool `json:"fractional_cpu"`
}
