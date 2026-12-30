package runtimeio

import (
	"context"
	"time"

	"opensbx/internal/database"
)

// The caller has verified ownership under the lifecycle lock. Bound optional
// telemetry and leave short cleanup deadlines entirely to the native operation.
type Sampler func(context.Context, string) (SandboxStats, error)

func (sample Sampler) read(ctx context.Context, id, runtime string) *database.UsageSample {
	budget := 400 * time.Millisecond
	// Apple 1.7.1 measures utilization for two seconds even in no-stream mode.
	if runtime == "container" {
		budget = 3 * time.Second
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 2*budget {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	stats, err := sample(ctx, id)
	if err != nil || stats.Memory.Limit == 0 || stats.Memory.Usage > stats.Memory.Limit {
		return nil
	}
	return &database.UsageSample{Stats: stats, At: time.Now()}
}

// The final sample commits with the transition. No SQLite transaction spans
// the native read, and recovery can still close a session without a sample.
func SampleFinal(ctx context.Context, repo *database.Repository, op *database.Operation, sample Sampler) {
	session, err := repo.WithContext(ctx).ActiveSession(op.PublicID)
	if err != nil || session == 0 {
		return
	}
	if s := sample.read(ctx, op.NativeID, op.RuntimeKind); s != nil {
		s.SessionID = session
		op.FinalSample = s
	}
}

func (a *WarmAction) SampleBaseline(ctx context.Context, row *database.Sandbox, sample Sampler) {
	if a.Claim && !a.Ephemeral && !a.ProvisioningStarted.IsZero() {
		if s := sample.read(ctx, row.NativeID, row.RuntimeKind); s != nil {
			a.baseline = s.Stats.Counters
		}
	}
}
