package sandbox

type PruneItem struct {
	ID        SnapshotID
	SandboxID SandboxID
	Size      int64
	Reason    string
}

// PruneReport counts only automatic snapshots. ReclaimableBytes describes
// verified OCI content, not filesystem allocation or native image caches.
type PruneReport struct {
	DryRun           bool
	BudgetBytes      int64
	UsedBytes        int64
	ReclaimableBytes int64
	OverBudgetBytes  int64
	Candidates       []PruneItem
	Protected        []PruneItem
	Deferred         []SnapshotID
}
