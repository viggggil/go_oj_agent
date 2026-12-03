package data

import (
	"os"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	contestv1 "github.com/viggggil/go_oj_agent/api/contest/v1"
	"google.golang.org/protobuf/proto"
)

const (
	queryProfileParticipants = 1000
	queryProfileProblems     = 10
	queryProfilePageSize     = 20
	queryProfilePages        = queryProfileParticipants / queryProfilePageSize
	queryProfileWorkers      = 8
	queryProfileReads        = 50
	queryProfileRounds       = 3
)

type leaderboardQueryResult struct {
	entries []*contestv1.LeaderboardEntry
	total   int64
	elapsed time.Duration
	err     error
}

type leaderboardQueryProfile struct {
	samples  []time.Duration
	elapsed  time.Duration
	hits     int64
	misses   int64
	fallback int64
}

func TestLeaderboardQueryProfile(t *testing.T) {
	address := os.Getenv("CONTEST_TEST_REDIS_ADDR")
	if address == "" {
		t.Skip("set CONTEST_TEST_REDIS_ADDR and CONTEST_TEST_MYSQL_DSN")
	}
	db := testContestDatabase(t)
	cache := testRedisCache(t, address)
	db.SetMaxOpenConns(queryProfileWorkers)
	db.SetMaxIdleConns(queryProfileWorkers)
	id, _ := seedLeaderboardLoad(t, db, queryProfileParticipants, queryProfileProblems)
	ctx := t.Context()
	sqlRepo := NewRepository(db)
	contest, err := sqlRepo.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	readSQL := func(page int32) ([]*contestv1.LeaderboardEntry, int64, error) {
		return sqlRepo.CachedLeaderboard(ctx, contest, page, queryProfilePageSize)
	}
	expected := make([][]*contestv1.LeaderboardEntry, queryProfilePages)
	for i := range expected {
		entries, total, err := readSQL(int32(i + 1))
		if err != nil || total != queryProfileParticipants || len(entries) != queryProfilePageSize {
			t.Fatalf("prepare SQL reference page=%d total=%d entries=%d err=%v", i+1, total, len(entries), err)
		}
		expected[i] = entries
	}
	readCache := func(repo *Repository) func(int32) ([]*contestv1.LeaderboardEntry, int64, error) {
		return func(page int32) ([]*contestv1.LeaderboardEntry, int64, error) {
			return repo.CachedLeaderboard(ctx, contest, page, queryProfilePageSize)
		}
	}
	headPage := func(int) int32 { return 1 }
	requestPage := func(request int) int32 { return int32(request%queryProfilePages + 1) }

	t.Logf("experiment=A go=%s env=%s/%s cpu=%d gomaxprocs=%d participants=%d problems=%d page_size=%d pages=%d workers=%d requests_per_worker=%d rounds=%d",
		runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.GOMAXPROCS(0), queryProfileParticipants,
		queryProfileProblems, queryProfilePageSize, queryProfilePages, queryProfileWorkers, queryProfileReads, queryProfileRounds)
	for round := 1; round <= queryProfileRounds; round++ {
		// 每轮用新 Repository，在 Redis 尚未构建榜单时并发请求首页。
		cold := sampleLeaderboardQueries(t, 1, headPage, expected, readCache(NewCachedRepository(db, cache)))
		if cold.hits != 0 || cold.misses != queryProfileWorkers || cold.fallback < 1 || cold.fallback > cold.misses {
			t.Fatalf("round %d: unexpected cold read metrics: hits=%d misses=%d SQL_fallbacks=%d", round, cold.hits, cold.misses, cold.fallback)
		}
		cold.log(t, "redis_cold", round)
	}

	cacheRepo := NewCachedRepository(db, cache)
	if err := cacheRepo.RebuildLeaderboard(ctx, id); err != nil {
		t.Fatal(err)
	}
	active, _, err := cache.pointers(ctx, id)
	if err != nil || active == "" {
		t.Fatalf("read active leaderboard generation: active=%q err=%v", active, err)
	}
	paths := []struct {
		name string
		read func(int32) ([]*contestv1.LeaderboardEntry, int64, error)
	}{
		{name: "mysql", read: readSQL},
		{name: "redis_hot", read: readCache(cacheRepo)},
	}
	var totals [2]leaderboardQueryProfile
	for round := 1; round <= queryProfileRounds; round++ {
		for i := range paths {
			// 交替执行顺序，并将连接预热与新鲜度检查移出计时窗口。
			pathIndex := (i + round - 1) % len(paths)
			path := paths[pathIndex]
			if path.name == "redis_hot" {
				if err := cacheRepo.verifyLeaderboard(ctx, contest, active); err != nil {
					t.Fatal(err)
				}
			}
			sampleLeaderboardQueries(t, 5, requestPage, expected, path.read)
			profile := sampleLeaderboardQueries(t, queryProfileReads, requestPage, expected, path.read)
			profile.log(t, path.name, round)
			if path.name == "redis_hot" && (profile.hits != int64(len(profile.samples)) || profile.misses != 0 || profile.fallback != 0) {
				t.Fatalf("round %d: Redis hot sample contains a miss or fallback", round)
			}
			total := &totals[pathIndex]
			total.samples = append(total.samples, profile.samples...)
			total.elapsed += profile.elapsed
			total.hits += profile.hits
			total.misses += profile.misses
			total.fallback += profile.fallback
		}
	}
	for i, path := range paths {
		totals[i].log(t, path.name, 0)
	}
	mysqlP95, redisP95 := totals[0].percentile(95), totals[1].percentile(95)
	t.Logf("experiment=A P95_reduction_pct=%.2f", 100*float64(mysqlP95-redisP95)/float64(mysqlP95))
}

func sampleLeaderboardQueries(t *testing.T, reads int, pageFor func(int) int32, expected [][]*contestv1.LeaderboardEntry,
	read func(int32) ([]*contestv1.LeaderboardEntry, int64, error),
) leaderboardQueryProfile {
	t.Helper()
	results := make([]leaderboardQueryResult, queryProfileWorkers*reads)
	var ready, complete sync.WaitGroup
	ready.Add(queryProfileWorkers)
	start := make(chan struct{})
	for worker := range queryProfileWorkers {
		complete.Go(func() {
			ready.Done()
			<-start
			for request := range reads {
				index := worker*reads + request
				page := pageFor(index)
				started := time.Now()
				entries, total, err := read(page)
				results[index] = leaderboardQueryResult{entries, total, time.Since(started), err}
			}
		})
	}
	ready.Wait()
	before := CacheMetricsSnapshot()
	started := time.Now()
	close(start)
	complete.Wait()
	elapsed := time.Since(started)
	after := CacheMetricsSnapshot()

	profile := leaderboardQueryProfile{
		samples:  make([]time.Duration, len(results)),
		elapsed:  elapsed,
		hits:     after["cache_hits"] - before["cache_hits"],
		misses:   after["cache_misses"] - before["cache_misses"],
		fallback: after["sql_fallbacks"] - before["sql_fallbacks"],
	}
	for i, result := range results {
		page := pageFor(i)
		if result.err != nil || result.total != queryProfileParticipants {
			t.Fatalf("request %d page %d: total=%d err=%v", i, page, result.total, result.err)
		}
		if !slices.EqualFunc(result.entries, expected[page-1], func(a, b *contestv1.LeaderboardEntry) bool {
			return proto.Equal(a, b)
		}) {
			t.Fatalf("request %d page %d differs from the reference MySQL page", i, page)
		}
		profile.samples[i] = result.elapsed
	}
	return profile
}

func (p leaderboardQueryProfile) log(t *testing.T, path string, round int) {
	t.Helper()
	slices.Sort(p.samples)
	t.Logf("experiment=A path=%s round=%d requests=%d wall=%s qps=%.2f P50=%s P95=%s P99=%s hits=%d misses=%d SQL_fallbacks=%d",
		path, round, len(p.samples), p.elapsed, float64(len(p.samples))/p.elapsed.Seconds(),
		p.percentile(50), p.percentile(95), p.percentile(99), p.hits, p.misses, p.fallback)
}

// 使用最近秩法计算已排序样本的百分位。
func (p leaderboardQueryProfile) percentile(percent int) time.Duration {
	return p.samples[(len(p.samples)*percent+99)/100-1]
}
