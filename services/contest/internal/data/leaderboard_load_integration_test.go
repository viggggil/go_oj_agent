package data

import (
	"fmt"
	"os"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/viggggil/go_oj_agent/pkg/mq"
	"github.com/viggggil/go_oj_agent/services/contest/internal/biz"
	"google.golang.org/protobuf/proto"
)

const (
	leaderboardLoadParticipants = 1000
	leaderboardLoadProblems     = 10
	leaderboardLoadPageSize     = 20
	leaderboardLoadWorkers      = 8
	leaderboardLoadRequests     = 50
	leaderboardLoadRounds       = 3
)

// 可重复的千人并发负载；日志输出同负载下 MySQL 与 Redis 的 QPS、P95/P99、命中率及回源。
// 不把本机结果当成生产容量目标，CI 只要求正确性和最终收敛。
func TestLeaderboardLoadAndRecoveryProfile(t *testing.T) {
	address := os.Getenv("CONTEST_TEST_REDIS_ADDR")
	if address == "" {
		t.Skip("set CONTEST_TEST_REDIS_ADDR and CONTEST_TEST_MYSQL_DSN")
	}
	db := testContestDatabase(t)
	cache := testRedisCache(t, address)
	repo := NewCachedRepository(db, cache)
	ctx := t.Context()
	start := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
	result, err := db.Exec(`INSERT INTO contests(title,status,start_at,end_at,created_by,created_at,updated_at) VALUES ('load','draft',?,?,9,?,?)`, start, start.Add(2*time.Hour), start, start)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result.LastInsertId()
	for p := int64(1); p <= leaderboardLoadProblems; p++ {
		if _, err := db.Exec(`INSERT INTO contest_problems VALUES (?,?,?,100)`, id, p, p); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for user := int64(1); user <= leaderboardLoadParticipants; user++ {
		if _, err := tx.Exec(`INSERT INTO contest_participants VALUES (?,?,?)`, id, user, start); err != nil {
			t.Fatal(err)
		}
		for p := int64(1); p <= leaderboardLoadProblems; p++ {
			solved := p <= user%5
			var accepted any
			penalty := int64(0)
			if solved {
				accepted = start.Add(600 * time.Second)
				penalty = 600
				if _, err := tx.Exec(`INSERT INTO contest_submission_results VALUES (?,?,?,?,'AC',?,?,FALSE,UTC_TIMESTAMP(6))`, user*100+p, id, user, p, accepted, start.Add(601*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := tx.Exec(`INSERT INTO contest_problem_results (contest_id,user_id,problem_id,solved,wrong_attempts,accepted_at,penalty_seconds,updated_at) VALUES (?,?,?,?,0,?,?,UTC_TIMESTAMP(6))`, id, user, p, solved, accepted, penalty); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := tx.Exec(`INSERT INTO contest_user_results SELECT contest_id,user_id,SUM(solved),SUM(penalty_seconds),1,UTC_TIMESTAMP(6) FROM contest_problem_results WHERE contest_id=? GROUP BY contest_id,user_id`, id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	contest, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	rebuildStarted := time.Now()
	if err := repo.RebuildLeaderboard(ctx, id); err != nil {
		t.Fatal(err)
	}
	rebuildDuration := time.Since(rebuildStarted)

	// A 的对照组和实验组使用完全相同的并发模型、请求数量和分页参数。
	sqlTimes, sqlDuration := runConcurrentLeaderboardReads(t, "mysql", leaderboardLoadWorkers, leaderboardLoadRequests, func() error {
		_, _, err := repo.Leaderboard(ctx, id, 1, leaderboardLoadPageSize)
		return err
	})
	before := CacheMetricsSnapshot()
	cacheTimes, cacheDuration := runConcurrentLeaderboardReads(t, "redis", leaderboardLoadWorkers, leaderboardLoadRequests, func() error {
		_, total, err := repo.CachedLeaderboard(ctx, contest, 1, leaderboardLoadPageSize)
		if err == nil && total != leaderboardLoadParticipants {
			return fmt.Errorf("cache read total=%d, want %d", total, leaderboardLoadParticipants)
		}
		return err
	})
	after := CacheMetricsSnapshot()

	// 后续混合读写负载仍用于验证投影更新路径，不计入 A 的查询对照数据。
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for range 8 {
		wg.Go(func() {
			for range 50 {
				_, total, err := repo.CachedLeaderboard(ctx, contest, 1, leaderboardLoadPageSize)
				if err != nil || total != leaderboardLoadParticipants {
					errs <- fmt.Errorf("cache read total=%d: %w", total, err)
					return
				}
			}
		})
	}
	for worker := int64(0); worker < 4; worker++ {
		wg.Go(func() {
			for j := int64(1); j <= 5; j++ {
				user := worker*5 + j
				f := mq.SubmissionJudged{SubmissionID: 100000 + user, ContestID: id, UserID: user, ProblemID: 10, Verdict: "AC", SubmittedAt: start.Add(20 * time.Minute), JudgedAt: time.Now().UTC()}
				if err := repo.ApplyProjection(ctx, biz.ProjectionEvent{EventID: uuid.NewString(), Fact: biz.SubmissionFact{SubmissionJudged: f}}); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	relayStarted := time.Now()
	relay := &biz.CacheRelay{Repository: repo, Sink: cache, Observe: RecordCacheRelayOutcome}
	for range 25 {
		claimed, err := relay.RunOnce(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !claimed {
			break
		}
	}
	relayDuration := time.Since(relayStarted)
	var applied int
	if err := db.QueryRow(`SELECT COUNT(*) FROM contest_cache_outbox WHERE contest_id=? AND status='applied'`, id).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != 20 {
		rows, err := db.Query(`SELECT id,status,retry_count,COALESCE(last_error,''),next_retry_at FROM contest_cache_outbox WHERE contest_id=? AND status!='applied'`, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var eventID int64
			var state, reason string
			var retries int
			var next time.Time
			if err := rows.Scan(&eventID, &state, &retries, &reason, &next); err != nil {
				t.Fatal(err)
			}
			t.Logf("unapplied event=%d state=%s retries=%d error=%s next=%s", eventID, state, retries, reason, next)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		t.Fatalf("relay applied %d/20 events", applied)
	}
	assertSame := func() {
		t.Helper()
		for page := int32(1); page <= (leaderboardLoadParticipants+leaderboardLoadPageSize-1)/leaderboardLoadPageSize; page++ {
			sqlRows, sqlTotal, err := repo.Leaderboard(ctx, id, page, leaderboardLoadPageSize)
			if err != nil {
				t.Fatal(err)
			}
			cached, cachedTotal, err := cache.Read(ctx, contest, page, leaderboardLoadPageSize)
			if err != nil || sqlTotal != cachedTotal || len(sqlRows) != len(cached) {
				t.Fatalf("page=%d total=%d/%d err=%v", page, sqlTotal, cachedTotal, err)
			}
			for i := range sqlRows {
				if !proto.Equal(sqlRows[i], cached[i]) {
					t.Fatalf("page=%d row=%d mismatch SQL=%s cache=%s", page, i, sqlRows[i], cached[i])
				}
			}
		}
	}
	assertSame()
	// 清掉本测试 namespace 的榜单，完全从 SQL 重建，不依赖 applied Outbox。
	keys, err := cache.client.Keys(ctx, cache.namespace+":*").Result()
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.client.Del(ctx, keys...).Err(); err != nil {
		t.Fatal(err)
	}
	recoverStarted := time.Now()
	if err := repo.RebuildLeaderboard(ctx, id); err != nil {
		t.Fatal(err)
	}
	recovery := time.Since(recoverStarted)
	assertSame()
	hits := after["cache_hits"] - before["cache_hits"]
	misses := after["cache_misses"] - before["cache_misses"]
	sqlP95, cacheP95 := percentile(sqlTimes, 95), percentile(cacheTimes, 95)
	p95Reduction := 0.0
	if sqlP95 > 0 {
		p95Reduction = float64(sqlP95-cacheP95) / float64(sqlP95) * 100
	}
	t.Logf("env=%s/%s cpu=%d participants=%d problems=%d page=%d workers=%d requests_per_worker=%d rounds=%d cache_QPS=%.1f hit_rate=%.3f SQL_fallbacks=%d cache_P95=%s cache_P99=%s SQL_QPS=%.1f SQL_P95=%s SQL_P99=%s P95_reduction=%.1f%% result_writes_per_sec=%.1f relay_20_events=%s rebuild=%s loss_recovery=%s", runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), leaderboardLoadParticipants, leaderboardLoadProblems, leaderboardLoadPageSize, leaderboardLoadWorkers, leaderboardLoadRequests, leaderboardLoadRounds, float64(len(cacheTimes))/cacheDuration.Seconds(), float64(hits)/float64(hits+misses), after["sql_fallbacks"]-before["sql_fallbacks"], cacheP95, percentile(cacheTimes, 99), float64(len(sqlTimes))/sqlDuration.Seconds(), sqlP95, percentile(sqlTimes, 99), p95Reduction, 20/cacheDuration.Seconds(), relayDuration, rebuildDuration, recovery)
}

func runConcurrentLeaderboardReads(t *testing.T, label string, workers, requests int, read func() error) ([]time.Duration, time.Duration) {
	t.Helper()
	times := make([]time.Duration, 0, workers*requests*leaderboardLoadRounds)
	var wg sync.WaitGroup
	var mu sync.Mutex
	started := time.Now()
	for round := 0; round < leaderboardLoadRounds; round++ {
		roundStarted := time.Now()
		roundTimes := make([]time.Duration, 0, workers*requests)
		for range workers {
			wg.Go(func() {
				for range requests {
					at := time.Now()
					if err := read(); err != nil {
						t.Errorf("leaderboard read failed: %v", err)
						return
					}
					mu.Lock()
					times = append(times, time.Since(at))
					roundTimes = append(roundTimes, time.Since(at))
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		t.Logf("experiment=A path=%s round=%d requests=%d qps=%.1f P50=%s P95=%s P99=%s", label, round+1, len(roundTimes), float64(len(roundTimes))/time.Since(roundStarted).Seconds(), percentile(roundTimes, 50), percentile(roundTimes, 95), percentile(roundTimes, 99))
	}
	return times, time.Since(started)
}

func percentile(samples []time.Duration, p int) time.Duration {
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	return samples[(len(samples)-1)*p/100]
}
