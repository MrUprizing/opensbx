package database

import (
	"fmt"
	"opensbx/internal/testsupport"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"opensbx/internal/sandbox"
)

func BenchmarkSQLiteMixed(b *testing.B) {
	for _, workers := range []int{1, 4, 8, 16} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			repo := openBenchmarkRepository(b, filepath.Join(b.TempDir(), "mixed.db"))
			ids := make([]string, workers)
			for i := range workers {
				id := fmt.Sprintf("sandbox-%d", i)
				ids[i] = id
				if err := repo.CreateOwnership(Sandbox{NativeID: id, RuntimeKind: "docker", AttemptToken: id, Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: id, Name: id}); err != nil {
					b.Fatal(err)
				}
			}
			benchmarkMixed(b, repo, ids)
		})
	}
}

func benchmarkMixed(b *testing.B, repo *Repository, ids []string) {
	pool, err := repo.db.DB()
	if err != nil {
		b.Fatal(err)
	}
	before := pool.Stats().WaitDuration
	var wg sync.WaitGroup
	start := make(chan struct{})
	samples := make([]time.Duration, b.N)
	errs := make([]int, len(ids))
	for i, id := range ids {
		wg.Go(func() {
			<-start
			for j := i; j < b.N; j += len(ids) {
				t := time.Now()
				if (j/len(ids)+i)%4 == 0 {
					at := t.Add(time.Hour)
					if err := repo.SetDeadline(id, "docker", &at); err != nil {
						errs[i]++
					}
				} else if row, err := repo.FindByID(id); err != nil || row == nil || row.ID != id {
					errs[i]++
				}
				samples[j] = time.Since(t)
			}
		})
	}
	b.ReportAllocs()
	b.ResetTimer()
	close(start)
	wg.Wait()
	b.StopTimer()
	var failures int
	for _, n := range errs {
		failures += n
	}
	slices.Sort(samples)
	b.ReportMetric(float64(samples[(95*b.N-1)/100].Microseconds()), "p95-us")
	b.ReportMetric(float64(samples[(99*b.N-1)/100].Microseconds()), "p99-us")
	b.ReportMetric(float64(failures)/float64(b.N), "errors/op")
	b.ReportMetric((pool.Stats().WaitDuration-before).Seconds()*1e6/float64(b.N), "pool-wait-us/op")
}

// Keep large file fixtures and journal comparisons out of the short CI suite.
func BenchmarkSQLiteScale(b *testing.B) {
	for _, size := range []int{1000, 100000} {
		b.Run(fmt.Sprintf("records=%d", size), func(b *testing.B) {
			repo := openBenchmarkRepository(b, filepath.Join(b.TempDir(), "scale.db")).NativeView()
			db := repo.db
			// Bulk seed outside the measurements, with sortable public IDs.
			const series = `WITH RECURSIVE seq(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM seq WHERE i+1 < ?) `
			if err := db.Exec(series+`INSERT INTO sandboxes (id, native_id, name, runtime_kind, isolation, attempt_token, security, warm, image_root, generation, recovery_error)
				SELECT printf('public-%06d', i), printf('native-%06d', i), printf('sandbox-%06d', i),
				'docker', 'default', printf('attempt-%06d', i), '{"Version":1,"Profile":"compatible","Network":"default"}', false, 'sha256:test', 0, '' FROM seq`, size).Error; err != nil {
				b.Fatal(err)
			}
			if err := db.Exec(series+`INSERT INTO commands (id, sandbox_id, name, args, started_at)
				SELECT printf('cmd-%06d', i), 'public-000000', 'node', '[]', i FROM seq`, size).Error; err != nil {
				b.Fatal(err)
			}
			last := fmt.Sprintf("native-%06d", size-1)
			for _, tc := range []struct {
				label, key, want string
				find             func(string) (*Sandbox, error)
			}{
				{"native-first", "native-000000", "native-000000", repo.FindByID},
				{"native-last", last, last, repo.FindByID},
				{"native-miss", "missing", "", repo.FindByID},
				{"name-last", fmt.Sprintf("sandbox-%06d", size-1), fmt.Sprintf("public-%06d", size-1), func(name string) (*Sandbox, error) {
					return repo.NamedOwner("docker", name)
				}},
			} {
				b.Run(tc.label, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						row, err := tc.find(tc.key)
						if err != nil || (row == nil) != (tc.want == "") || row != nil && row.ID != tc.want {
							b.Fatalf("lookup %s: row=%+v err=%v", tc.key, row, err)
						}
					}
				})
			}
			for _, tc := range []struct {
				label, target string
				want          int
			}{
				{"resolve-name", fmt.Sprintf("sandbox-%06d", size-1), 1},
				{"resolve-prefix", "public-", 2},
				{"resolve-miss", "missing", 0},
			} {
				b.Run(tc.label, func(b *testing.B) {
					for b.Loop() {
						matches, err := repo.ResolveTarget("docker", tc.target)
						if err != nil || len(matches) != tc.want {
							b.Fatalf("resolve %q: matches=%v err=%v", tc.target, matches, err)
						}
					}
				})
			}
			b.Run("history", func(b *testing.B) {
				page := sandbox.CommandPage{Limit: sandbox.DefaultCommandPageSize}
				b.ReportAllocs()
				for b.Loop() {
					rows, next, err := repo.FindCommandPage("native-000000", page)
					if err != nil || len(rows) != page.Limit || rows[0].SandboxID != "native-000000" || next == nil || next.ID != sandbox.CommandID(rows[page.Limit-1].ID) {
						b.Fatalf("first page: rows=%d next=%v err=%v", len(rows), next, err)
					}
				}
			})
			b.Run("history-page", func(b *testing.B) {
				// Seek near the end without reading the preceding pages.
				at := size - 101
				page := sandbox.CommandPage{Limit: 50, After: &sandbox.CommandCursor{
					StartedAt: int64(at), ID: sandbox.CommandID(fmt.Sprintf("cmd-%06d", at)),
				}}
				b.ReportAllocs()
				for b.Loop() {
					rows, next, err := repo.FindCommandPage("native-000000", page)
					if err != nil || len(rows) != 50 || rows[0].StartedAt != int64(at+1) || next == nil || next.ID != sandbox.CommandID(rows[49].ID) {
						b.Fatalf("history page: rows=%d next=%v err=%v", len(rows), next, err)
					}
				}
			})
			ids := make([]string, 16)
			for i := range ids {
				ids[i] = fmt.Sprintf("native-%06d", size-1-i)
			}
			for _, journal := range []string{"delete", "wal"} {
				b.Run("mixed-"+journal, func(b *testing.B) {
					var mode string
					if err := db.Raw("PRAGMA journal_mode=" + journal).Scan(&mode).Error; err != nil || mode != journal {
						b.Fatalf("journal_mode=%q err=%v", mode, err)
					}
					benchmarkMixed(b, repo, ids)
				})
			}
		})
	}
}

func BenchmarkSQLiteRepositoryFindAll(b *testing.B) {
	benchmarkSQLiteRepository(b, func(repo *Repository) error {
		_, err := repo.FindAll()
		return err
	})
}

func BenchmarkSQLiteListTagged(b *testing.B) {
	for _, size := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("records=%d", size), func(b *testing.B) {
			benchmarkListTagged(b, size)
		})
	}
}

func benchmarkListTagged(b *testing.B, size int) {
	repo := newPerformanceRepository(b, "memory", size)
	if err := repo.db.Exec(`INSERT INTO sandbox_tags(sandbox_id, key, value)
		SELECT id, 'team', substr(id, -2) FROM sandboxes
		UNION ALL SELECT id, 'env', 'test' FROM sandboxes`).Error; err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		filters map[string]string
		want    int
	}{
		{"all", nil, size},
		{"selective", map[string]string{"env": "test", "team": "42"}, size / 100},
		{"miss", map[string]string{"env": "prod"}, 0},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, rows, err := repo.ListTagged(b.Context(), "benchmark", tc.filters)
				if err != nil || len(rows) != tc.want {
					b.Fatalf("rows=%d err=%v", len(rows), err)
				}
			}
		})
	}
}

func BenchmarkSQLiteRepositoryLookup(b *testing.B) {
	benchmarkSQLiteRepository(b, func(repo *Repository) error {
		id := "public-000000"
		if repo.native {
			id = "native-000000"
		}
		row, err := repo.FindByID(id)
		if err == nil && row == nil {
			return fmt.Errorf("seeded sandbox was not found")
		}
		return err
	})
}

// Measure just the durable handoff. Each reserve is claimed exactly once;
// seeding and native sampling are outside the measurement.
func BenchmarkSQLiteRepositoryClaimWarm(b *testing.B) {
	benchmarkClaim(b, nil)
}

func BenchmarkSQLiteAutomaticClaim(b *testing.B) {
	benchmarkClaim(b, &sandbox.WarmImage{Ref: "app", Root: "root", Manifest: "manifest"})
}

func benchmarkClaim(b *testing.B, image *sandbox.WarmImage) {
	r := openBenchmarkRepository(b, filepath.Join(b.TempDir(), "claim.db"))
	now := time.Now().UTC()
	idle := now.Add(time.Hour)
	ttl := 15 * time.Minute
	rows := make([]Sandbox, b.N)
	for i := range rows {
		id := fmt.Sprintf("test-%06d", i)
		rows[i] = Sandbox{ID: id, Name: id, NativeID: "native-" + id, AttemptToken: id, RuntimeKind: "docker",
			ImageRoot: "root", ImageManifest: "manifest", Isolation: "default", Security: testsupport.CompatiblePolicy(),
			Warm: true, Ephemeral: true, ExpiresAt: &idle}
		if err := r.CreateOwnership(rows[i]); err != nil {
			b.Fatal(err)
		}
		rows[i].Publication = &sandbox.Publication{Started: now, Resources: sandbox.ResourceLimits{CPUs: 1, MemoryMB: 1024}, TTL: ttl, HistoryImage: image}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for _, row := range rows {
		if err := r.ClaimWarm(row, false, now, now.Add(ttl)); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	metrics, err := r.ImageMetrics("docker")
	if err != nil || len(metrics) != 1 || metrics[0].WarmHits != int64(b.N) {
		b.Fatal(metrics, err)
	}
}

func BenchmarkSQLiteInspection(b *testing.B) {
	repo := openBenchmarkRepository(b, filepath.Join(b.TempDir(), "inspection.db"))
	const id = "public-000000"
	now := time.Now()
	row := Sandbox{ID: id, Publication: &sandbox.Publication{Started: now}}
	if err := publishMetadata(repo.db, row, false, now); err != nil {
		b.Fatal(err)
	}
	if err := repo.db.Exec(`WITH RECURSIVE nums(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM nums WHERE n<1000)
		INSERT INTO commands(id,sandbox_id,started_at) SELECT 'cmd-'||n,?,n FROM nums`, id).Error; err != nil {
		b.Fatal(err)
	}
	if err := repo.db.Exec("UPDATE commands SET exit_code = (started_at % 10 = 0)").Error; err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		m, err := repo.Metadata(id)
		if err != nil || m.Activity.Commands != 1000 || m.Activity.FailedCommands != 100 {
			b.Fatalf("activity = %+v, err = %v", m.Activity, err)
		}
	}
}

func BenchmarkSQLiteSessionUsage(b *testing.B) {
	r := openBenchmarkRepository(b, filepath.Join(b.TempDir(), "sessions.db"))
	now := time.Now()
	row := Sandbox{ID: "example", Publication: &sandbox.Publication{Started: now}}
	if err := publishMetadata(r.db, row, false, now); err != nil {
		b.Fatal(err)
	}
	s := UsageSample{SessionID: 1, At: now, Stats: sandbox.Stats{Memory: sandbox.MemoryUsage{Usage: 1024, Limit: 2048},
		Counters: sandbox.Counters{CPUNS: new(uint64(42)), RXBytes: new(uint64(23)), TXBytes: new(uint64(0))}}}
	for i := range 127 {
		if err := recordTransition(r.db, Operation{PublicID: row.ID, Kind: "restart", FinalSample: &s}, now.Add(time.Duration(i)*time.Second), true, false); err != nil {
			b.Fatal(err)
		}
		s.SessionID++
	}
	b.Run("observe", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			id, err := r.ActiveSession(row.ID)
			if err != nil || id != 128 {
				b.Fatal(id, err)
			}
			s.At = time.Now()
			*s.Stats.Counters.CPUNS += 1000
			if err := r.ObserveUsage(row.ID, s); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("history-128", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			rows, err := readSessions(r.db, row.ID)
			if err != nil || len(rows) != 128 || rows[0].CPUNS == nil {
				b.Fatal(len(rows), err)
			}
		}
	})
}

func BenchmarkSQLiteRepositoryCommandHistory(b *testing.B) {
	benchmarkSQLiteRepository(b, func(repo *Repository) error {
		sandboxID := "public-000000"
		if repo.native {
			sandboxID = "native-000000"
		}
		_, _, err := repo.FindCommandPage(sandboxID, sandbox.CommandPage{Limit: sandbox.DefaultCommandPageSize})
		return err
	})
}

func benchmarkSQLiteRepository(b *testing.B, run func(*Repository) error) {
	b.Helper()
	for _, mode := range []string{"memory", "file"} {
		for _, size := range []int{1, 100, 1000} {
			for _, view := range []string{"public", "native"} {
				name := fmt.Sprintf("sqlite_%s/records_%d/%s", mode, size, view)
				b.Run(name, func(b *testing.B) {
					repo := newPerformanceRepository(b, mode, size)
					if view == "native" {
						repo = repo.NativeView()
					}
					validatePerformanceRepository(b, repo, size)
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						if err := run(repo); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}

func newPerformanceRepository(b *testing.B, mode string, size int) *Repository {
	b.Helper()
	path := ":memory:"
	if mode == "file" {
		path = filepath.Join(b.TempDir(), "repository.db")
	}
	repo := openBenchmarkRepository(b, path)
	for i := 0; i < size; i++ {
		publicID := fmt.Sprintf("public-%06d", i)
		nativeID := fmt.Sprintf("native-%06d", i)
		if err := repo.CreateOwnership(Sandbox{AttemptToken: nativeID, Security: testsupport.CompatiblePolicy(), ID: publicID, NativeID: nativeID, RuntimeKind: "benchmark", Name: fmt.Sprintf("sandbox-%06d", i), ImageRoot: "node:25-alpine"}); err != nil {
			b.Fatalf("seed sandbox %d: %v", i, err)
		}
	}
	for i := 0; i < size; i++ {
		if err := repo.SaveCommand(Command{ID: fmt.Sprintf("cmd-%06d", i), SandboxID: "public-000000", Name: "node", Args: "[]", StartedAt: int64(i + 1)}); err != nil {
			b.Fatalf("seed command %d: %v", i, err)
		}
	}
	return repo
}

func openBenchmarkRepository(b *testing.B, path string) *Repository {
	b.Helper()
	repo := NewRepository(New(path))
	pool, err := repo.db.DB()
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := pool.Close(); err != nil {
			b.Errorf("close benchmark SQLite database: %v", err)
		}
	})
	return repo
}

// Validate seeded sizes and view-specific identity translation before timing.
func validatePerformanceRepository(b *testing.B, repo *Repository, size int) {
	b.Helper()
	rows, err := repo.FindAll()
	if err != nil {
		b.Fatal(err)
	}
	if len(rows) != size {
		b.Fatalf("FindAll fixture rows=%d, want=%d", len(rows), size)
	}
	ids := make(map[string]bool, len(rows))
	for _, item := range rows {
		ids[item.ID] = true
	}
	for i := 0; i < size; i++ {
		want := fmt.Sprintf("public-%06d", i)
		if repo.native {
			want = fmt.Sprintf("native-%06d", i)
		}
		if !ids[want] {
			b.Fatalf("FindAll view omitted translated ID %q", want)
		}
	}
	publicID, lookupID := "public-000000", "public-000000"
	if repo.native {
		lookupID = "native-000000"
	}
	row, err := repo.FindByID(lookupID)
	if err != nil || row == nil {
		b.Fatalf("view lookup %q: row=%+v err=%v", lookupID, row, err)
	}
	if repo.native {
		publicID = "native-000000"
	}
	if row.ID != publicID {
		b.Fatalf("view lookup ID=%q, want=%q", row.ID, publicID)
	}
	page := sandbox.CommandPage{Limit: sandbox.DefaultCommandPageSize}
	commands, next, err := repo.FindCommandPage(lookupID, page)
	if err != nil {
		b.Fatal(err)
	}
	if len(commands) != min(size, page.Limit) || (next != nil) != (size > page.Limit) {
		b.Fatalf("command-history fixture rows=%d, next=%v, size=%d", len(commands), next, size)
	}
	for i, command := range commands {
		wantCommandID := fmt.Sprintf("cmd-%06d", i)
		if command.ID != wantCommandID || command.SandboxID != publicID {
			b.Fatalf("command-history view item %d = %+v, want id=%q sandbox=%q", i, command, wantCommandID, publicID)
		}
	}
}
