package data

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	contestv1 "github.com/viggggil/go_oj_agent/api/contest/v1"
	"github.com/viggggil/go_oj_agent/services/contest/internal/biz"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
)

const (
	recoveryReadEvery = 100 * time.Millisecond
	recoveryOutage    = 2 * time.Second
	recoveryWrites    = 8
)

type recoveryWave struct {
	start, end time.Time
	samples    []time.Duration
	pages      [][]*contestv1.LeaderboardEntry
	errors     int
	firstError error
	hits       int64
	fallbacks  int64
}

type recoveryBuild struct {
	start, end time.Time
	duration   time.Duration
}

type recoveryQueue struct {
	pending, applied, dead, retries int
}

func TestLeaderboardRecoveryProfile(t *testing.T) {
	container := os.Getenv("CONTEST_TEST_REDIS_FAULT_CONTAINER")
	if container == "" || os.Getenv("CONTEST_TEST_MYSQL_DSN") == "" || os.Getenv("CONTEST_TEST_REDIS_ADDR") == "" {
		t.Skip("set CONTEST_TEST_REDIS_FAULT_CONTAINER, CONTEST_TEST_MYSQL_DSN and CONTEST_TEST_REDIS_ADDR")
	}
	// 进程故障只能注入显式标记的专用容器，且应用连接必须指向该容器。
	label, err := dockerRecovery(t.Context(), "inspect", "--format", `{{index .Config.Labels "oj.experiment"}}`, container)
	if err != nil || label != "leaderboard-c" {
		t.Fatalf("expected a dedicated Redis container with oj.experiment=leaderboard-c: %q, %v", label, err)
	}
	port, err := dockerRecovery(t.Context(), "port", container, "6379/tcp")
	if err != nil || port != os.Getenv("CONTEST_TEST_REDIS_ADDR") {
		t.Fatalf("Redis container port %q must match CONTEST_TEST_REDIS_ADDR: %v", port, err)
	}

	t.Logf("experiment=C go=%s env=%s/%s cpus=%d participants=%d problems=%d page_size=%d readers=%d read_every=%s writes=%d offline_hold=%s",
		runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), queryProfileParticipants, queryProfileProblems, queryProfilePageSize, queryProfileWorkers, recoveryReadEvery, recoveryWrites, recoveryOutage)
	for _, scenario := range []string{"disconnect", "keys"} {
		t.Run(scenario, func(t *testing.T) {
			for round := 1; round <= queryProfileRounds; round++ {
				t.Run(fmt.Sprintf("round-%d", round), func(t *testing.T) {
					runLeaderboardRecovery(t, container, scenario)
				})
			}
		})
	}
}

func dockerRecovery(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

func runLeaderboardRecovery(t *testing.T, container, scenario string) {
	t.Helper()
	db, cache := freshnessDependencies(t)
	db.SetMaxOpenConns(queryProfileWorkers)
	db.SetMaxIdleConns(queryProfileWorkers)
	repo := NewCachedRepository(db, cache)
	id, contestStart := seedLeaderboardLoad(t, db, queryProfileParticipants, queryProfileProblems)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	contest, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.RebuildLeaderboard(ctx, id); err != nil {
		t.Fatal(err)
	}
	old, _, err := cache.pointers(ctx, id)
	if err != nil || old == "" {
		t.Fatalf("initial generation=%q err=%v", old, err)
	}

	workers, workCtx := errgroup.WithContext(ctx)
	defer func() {
		cancel()
		if err := workers.Wait(); err != nil {
			t.Error(err)
		}
	}()
	waves := make(chan recoveryWave, 1)
	var readLog []recoveryWave
	workers.Go(func() error {
		ticker := time.NewTicker(recoveryReadEvery)
		defer ticker.Stop()
		for workCtx.Err() == nil {
			wave := readRecoveryWave(workCtx, repo, contest)
			if workCtx.Err() != nil {
				return nil
			}
			readLog = append(readLog, wave)
			select {
			case waves <- wave:
			default:
			}
			select {
			case <-workCtx.Done():
			case <-ticker.C:
			}
		}
		return nil
	})
	warm := nextRecoveryWave(t, workCtx, waves)
	if warm.hits != queryProfileWorkers || warm.errors != 0 {
		t.Fatalf("initial Redis wave: hits=%d errors=%d first=%v", warm.hits, warm.errors, warm.firstError)
	}

	metricsBefore := CacheMetricsSnapshot()
	faultStart, faultReady := injectRecoveryFault(t, workCtx, cache, id, container, scenario)
	builds := make(chan recoveryBuild, 1)
	workers.Go(func() error {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-workCtx.Done():
				return nil
			case <-ticker.C:
				start := time.Now()
				repo.MaintainLeaderboards(workCtx)
				end := time.Now()
				metrics := CacheMetricsSnapshot()
				if metrics["rebuilds"] > metricsBefore["rebuilds"] {
					d := time.Duration(metrics["rebuild_microseconds_total"]-metricsBefore["rebuild_microseconds_total"]) * time.Microsecond
					// 用本轮维护调用区间及真实重建耗时定位重建起点。
					buildStart := end.Add(-d)
					if buildStart.Before(start) {
						buildStart = start
					}
					builds <- recoveryBuild{buildStart, end, d}
					return nil
				}
			}
		}
	})
	workers.Go(func() error {
		relay := biz.CacheRelay{Repository: repo, Sink: cache, Observe: RecordCacheRelayOutcome}
		for workCtx.Err() == nil {
			for range 32 {
				claimed, err := relay.RunOnce(workCtx)
				if workCtx.Err() != nil {
					return nil
				}
				if err != nil {
					return fmt.Errorf("relay: %w", err)
				}
				if !claimed {
					break
				}
			}
			select {
			case <-workCtx.Done():
			case <-time.After(time.Second):
			}
		}
		return nil
	})

	for i := range recoveryWrites {
		user := int64(4 + i*5)
		if err := repo.ApplyProjection(workCtx, freshnessEvent(id, user, contestStart)); err != nil {
			t.Fatalf("write while Redis board unavailable: user=%d err=%v", user, err)
		}
		if i+1 < recoveryWrites {
			select {
			case <-workCtx.Done():
				t.Fatal(workCtx.Err())
			case <-time.After(60 * time.Millisecond):
			}
		}
	}
	writesDone := time.Now()
	outageQueue, err := readRecoveryQueue(workCtx, repo, id)
	if err != nil || outageQueue.pending != recoveryWrites || outageQueue.dead != 0 {
		t.Fatalf("after writes: queue=%+v err=%v", outageQueue, err)
	}
	if scenario == "disconnect" {
		select {
		case <-workCtx.Done():
			t.Fatal(workCtx.Err())
		case <-time.After(time.Until(faultReady.Add(recoveryOutage))):
		}
		if output, err := dockerRecovery(workCtx, "start", container); err != nil {
			t.Fatalf("restart dedicated Redis: %v: %s", err, output)
		}
		waitRecovery(t, workCtx, func() bool { return cache.client.Ping(workCtx).Err() == nil })
	}
	redisReady := time.Now()
	if scenario == "keys" {
		// 删除榜单 key 的场景在注入完成时已独立确认 Redis PING。
		redisReady = faultReady
	}

	want := recoverySQLBoard(t, workCtx, repo, id)
	var build recoveryBuild
	select {
	case build = <-builds:
	case <-workCtx.Done():
		t.Fatal(workCtx.Err())
	}
	if !writesDone.Before(build.start) {
		t.Fatalf("write workload ran past rebuild start: writes_done=%s build_started=%s", writesDone.Sub(faultStart), build.start.Sub(faultStart))
	}
	metrics := CacheMetricsSnapshot()
	if metrics["rebuild_failures"] != metricsBefore["rebuild_failures"] {
		t.Fatal("maintenance rebuild failed")
	}
	active, building, err := cache.pointers(workCtx, id)
	if err != nil || active == "" || active == old || building != "" {
		t.Fatalf("generation did not switch: old=%q active=%q building=%q err=%v", old, active, building, err)
	}
	for i, expected := range want {
		page := int32(i + 1)
		got, total, err := cache.Read(workCtx, contest, page, queryProfilePageSize)
		if err != nil || total != queryProfileParticipants || !slices.EqualFunc(got, expected, equalRecoveryEntry) {
			t.Fatalf("recovered Redis page=%d total=%d rows=%d err=%v", page, total, len(got), err)
		}
	}
	activeAfter, _, err := cache.pointers(workCtx, id)
	if err != nil || activeAfter != active {
		t.Fatalf("generation changed during full comparison: %s -> %s: %v", active, activeAfter, err)
	}
	verified := time.Now()
	hot := warm
	for hot.start.Before(build.end) || hot.hits != queryProfileWorkers || hot.errors != 0 {
		hot = nextRecoveryWave(t, workCtx, waves)
	}
	recovered := verified
	if hot.end.After(recovered) {
		recovered = hot.end
	}
	var drained recoveryQueue
	waitRecovery(t, workCtx, func() bool {
		var err error
		drained, err = readRecoveryQueue(workCtx, repo, id)
		if err != nil || drained.dead != 0 {
			t.Fatalf("after recovery: queue=%+v err=%v", drained, err)
		}
		return drained.applied == recoveryWrites && drained.pending == 0
	})
	drainAt := time.Now()

	cancel()
	if err := workers.Wait(); err != nil {
		t.Fatal(err)
	}
	// 断连统计至 Redis 首次 PING 成功，丢键统计至新代次已发布和验证。
	// 只纳入完整落在窗口内的波次，避免将恢复后的缓存命中计入回源对照。
	faultEnd := redisReady
	if scenario == "keys" {
		faultEnd = build.end
	}
	assertRecoveryFallback(t, readLog, writesDone, faultEnd, want[0])
	logRecoveryRound(t, faultStart, faultReady, faultEnd, redisReady, recovered, writesDone, drainAt, build, readLog, outageQueue, drained, metricsBefore)
}

func injectRecoveryFault(t *testing.T, ctx context.Context, cache *LeaderboardRedis, id int64, container, scenario string) (start, ready time.Time) {
	t.Helper()
	if scenario == "disconnect" {
		t.Cleanup(func() {
			if output, err := dockerRecovery(context.Background(), "start", container); err != nil {
				t.Errorf("ensure dedicated Redis is running after round: %v: %s", err, output)
			}
		})
		start = time.Now()
		if output, err := dockerRecovery(ctx, "kill", container); err != nil {
			t.Fatalf("stop dedicated Redis: %v: %s", err, output)
		}
		probe, cancel := context.WithTimeout(ctx, cache.timeout)
		defer cancel()
		if err := cache.client.Ping(probe).Err(); err == nil {
			t.Fatal("Redis still responds after process stop")
		}
		return start, time.Now()
	}

	keys, err := cache.client.Keys(ctx, cache.base(id)+"*").Result()
	if err != nil || len(keys) == 0 {
		t.Fatalf("list leaderboard namespace keys: count=%d err=%v", len(keys), err)
	}
	start = time.Now()
	if n, err := cache.client.Del(ctx, keys...).Result(); err != nil || n != int64(len(keys)) {
		t.Fatalf("delete leaderboard namespace: deleted=%d expected=%d err=%v", n, len(keys), err)
	}
	if err := cache.client.Ping(ctx).Err(); err != nil {
		t.Fatalf("Redis became unavailable after deleting leaderboard keys: %v", err)
	}
	return start, time.Now()
}

func readRecoveryWave(ctx context.Context, repo *Repository, contest biz.Contest) recoveryWave {
	results := make([]leaderboardQueryResult, queryProfileWorkers)
	var ready, done sync.WaitGroup
	ready.Add(len(results))
	start := make(chan struct{})
	for i := range results {
		done.Go(func() {
			ready.Done()
			<-start
			at := time.Now()
			entries, total, err := repo.CachedLeaderboard(ctx, contest, 1, queryProfilePageSize)
			results[i] = leaderboardQueryResult{entries: entries, total: total, elapsed: time.Since(at), err: err}
		})
	}
	ready.Wait()
	before := CacheMetricsSnapshot()
	wave := recoveryWave{start: time.Now(), samples: make([]time.Duration, 0, len(results))}
	close(start)
	done.Wait()
	wave.end = time.Now()
	after := CacheMetricsSnapshot()
	wave.hits = after["cache_hits"] - before["cache_hits"]
	wave.fallbacks = after["sql_fallbacks"] - before["sql_fallbacks"]
	for _, result := range results {
		wave.samples = append(wave.samples, result.elapsed)
		wave.pages = append(wave.pages, result.entries)
		if result.err == nil && result.total == queryProfileParticipants && len(result.entries) == queryProfilePageSize {
			continue
		}
		wave.errors++
		if wave.firstError == nil {
			wave.firstError = fmt.Errorf("read total=%d entries=%d err=%v", result.total, len(result.entries), result.err)
		}
	}
	return wave
}

func nextRecoveryWave(t *testing.T, ctx context.Context, waves <-chan recoveryWave) recoveryWave {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return recoveryWave{}
	case wave := <-waves:
		return wave
	}
}

func recoverySQLBoard(t *testing.T, ctx context.Context, repo *Repository, id int64) [][]*contestv1.LeaderboardEntry {
	t.Helper()
	want := make([][]*contestv1.LeaderboardEntry, queryProfilePages)
	group, run := errgroup.WithContext(ctx)
	group.SetLimit(queryProfileWorkers)
	for i := range want {
		group.Go(func() error {
			got, total, err := repo.Leaderboard(run, id, int32(i+1), queryProfilePageSize)
			if err != nil || total != queryProfileParticipants || len(got) != queryProfilePageSize {
				return fmt.Errorf("SQL page=%d total=%d rows=%d err=%v", i+1, total, len(got), err)
			}
			want[i] = got
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		t.Fatal(err)
	}
	for i, entry := range want[0][:recoveryWrites] {
		if entry.GetUserId() != int64(4+i*5) || entry.GetSolvedCount() != 5 || !entry.GetProblems()[queryProfileProblems-1].GetSolved() {
			t.Fatalf("during-fault write missing in SQL: rank=%d entry=%v", i+1, entry)
		}
	}
	return want
}

func equalRecoveryEntry(a, b *contestv1.LeaderboardEntry) bool { return proto.Equal(a, b) }

func assertRecoveryFallback(t *testing.T, waves []recoveryWave, writesDone, faultEnd time.Time, expected []*contestv1.LeaderboardEntry) {
	t.Helper()
	// Redis 断连时允许复用 250ms 内的 SQL 页，跳过这段存量查询的有效期。
	stableSince := writesDone.Add(250 * time.Millisecond)
	var checked int
	for _, wave := range waves {
		if wave.start.Before(stableSince) || wave.end.After(faultEnd) || wave.hits != 0 {
			continue
		}
		for _, page := range wave.pages {
			if !slices.EqualFunc(page, expected, equalRecoveryEntry) {
				t.Fatal("SQL fallback page differs from the updated MySQL board")
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no outage fallback pages observed after writes and SQL page expiry")
	}
	t.Logf("experiment=C updated_fallback_pages_checked=%d", checked)
}

func readRecoveryQueue(ctx context.Context, repo *Repository, id int64) (recoveryQueue, error) {
	var q recoveryQueue
	err := repo.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(status='pending'),0),
		COALESCE(SUM(status='applied'),0), COALESCE(SUM(status='dead'),0),
		COALESCE(SUM(retry_count),0) FROM contest_cache_outbox WHERE contest_id=?`, id).
		Scan(&q.pending, &q.applied, &q.dead, &q.retries)
	return q, err
}

func waitRecovery(t *testing.T, ctx context.Context, ready func() bool) {
	t.Helper()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
}

func logRecoveryRound(t *testing.T, start, faultReady, faultEnd, redisReady, recovered, writesDone, drainAt time.Time,
	build recoveryBuild, waves []recoveryWave, queued, drained recoveryQueue, before map[string]int64,
) {
	t.Helper()
	var samples []time.Duration
	var first recoveryWave
	var fallbacks int64
	var failures int
	var firstError error
	for _, wave := range waves {
		if wave.start.Before(faultReady) || wave.end.After(faultEnd) {
			continue
		}
		if first.fallbacks == 0 && wave.fallbacks > 0 && wave.hits == 0 {
			first = wave
		}
		samples = append(samples, wave.samples...)
		fallbacks += wave.fallbacks
		failures += wave.errors
		if firstError == nil {
			firstError = wave.firstError
		}
	}
	if len(samples) == 0 || len(first.samples) == 0 {
		t.Fatal("no complete outage waves or no all-miss wave with SQL fallback")
	}
	after := CacheMetricsSnapshot()
	t.Logf("experiment=C requests=%d successes=%d errors=%d %s SQL_fallbacks=%d first_wave=%d first_wave_SQL=%d first_wave_saved_pct=%.2f window_saved_pct=%.2f",
		len(samples), len(samples)-failures, failures, freshnessPercentiles(samples),
		fallbacks, len(first.samples), first.fallbacks, 100*(1-float64(first.fallbacks)/float64(len(first.samples))),
		100*(1-float64(fallbacks)/float64(len(samples))))
	t.Logf("experiment=C fault_confirmed=%s redis_ready=%s rebuild_start=%s rebuild_done=%s rebuild_duration=%s board_ready=%s redis_to_board=%s writes=%d writes_done=%s pending_after_writes=%d retries=%d pending_final=%d dead_final=%d drain_at=%s rebuilds=%d rebuild_failures=%d",
		faultReady.Sub(start), redisReady.Sub(start), build.start.Sub(start), build.end.Sub(start), build.duration,
		recovered.Sub(start), recovered.Sub(redisReady), recoveryWrites, writesDone.Sub(start), queued.pending,
		drained.retries, drained.pending, drained.dead, drainAt.Sub(start), after["rebuilds"]-before["rebuilds"], after["rebuild_failures"]-before["rebuild_failures"])
	if failures != 0 || fallbacks < 1 || first.fallbacks >= queryProfileWorkers || after["rebuilds"]-before["rebuilds"] != 1 {
		t.Fatalf("unexpected outage/rebuild behavior: first_fallbacks=%d failures=%d first_error=%v", first.fallbacks, failures, firstError)
	}
}
