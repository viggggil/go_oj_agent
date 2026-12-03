package data

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	contestv1 "github.com/viggggil/go_oj_agent/api/contest/v1"
	"github.com/viggggil/go_oj_agent/pkg/mq"
	"github.com/viggggil/go_oj_agent/services/contest/internal/biz"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
)

const (
	freshnessParticipants = 1000
	freshnessProblems     = 10
	freshnessPageSize     = 20
	freshnessUpdates      = 96
	freshnessWriters      = 4
	freshnessRounds       = 3
	freshnessWriteEvery   = 200 * time.Millisecond
	freshnessPollEvery    = 20 * time.Millisecond
	freshnessQueueEvery   = 50 * time.Millisecond
)

type freshnessRound struct {
	samples          []time.Duration
	pending          int
	oldest           time.Duration
	drain            time.Duration
	probeGap         time.Duration
	written, applied time.Duration
	relayErrors      int
	staleProbes      int
}

func TestLeaderboardFreshnessProfile(t *testing.T) {
	t.Logf("experiment=B go=%s os=%s/%s cpus=%d participants=%d problems=%d rounds=%d updates=%d writers=%d write_every=%s poll_every=%s queue_every=%s",
		runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), freshnessParticipants, freshnessProblems,
		freshnessRounds, freshnessUpdates, freshnessWriters, freshnessWriteEvery, freshnessPollEvery, freshnessQueueEvery)
	for _, scenario := range []struct {
		name  string
		pause time.Duration
	}{
		{name: "steady"},
		{name: "backlog", pause: 2 * time.Second},
	} {
		var all []time.Duration
		t.Run(scenario.name, func(t *testing.T) {
			for round := 1; round <= freshnessRounds; round++ {
				if !t.Run(fmt.Sprintf("round-%d", round), func(t *testing.T) {
					db, cache := freshnessDependencies(t)
					db.SetMaxOpenConns(8)
					db.SetMaxIdleConns(8)
					result := measureFreshnessRound(t, NewCachedRepository(db, cache), cache, scenario.pause)
					t.Logf("experiment=B round=%d samples=%d write_per_sec=%.2f applied_per_sec=%.2f peak_pending=%d oldest=%s drain=%s max_probe_gap=%s relay_errors=%d stale_probes=%d %s",
						round, len(result.samples), freshnessUpdates/result.written.Seconds(), freshnessUpdates/result.applied.Seconds(),
						result.pending, result.oldest, result.drain, result.probeGap, result.relayErrors, result.staleProbes, freshnessPercentiles(result.samples))
					all = append(all, result.samples...)
				}) {
					return
				}
			}
			if len(all) > 0 {
				t.Logf("experiment=B summary samples=%d %s", len(all), freshnessPercentiles(all))
			}
		})
	}
}

func freshnessDependencies(t *testing.T) (*sql.DB, *LeaderboardRedis) {
	t.Helper()
	address := os.Getenv("CONTEST_TEST_REDIS_ADDR")
	if address == "" {
		t.Skip("set CONTEST_TEST_REDIS_ADDR and CONTEST_TEST_MYSQL_DSN")
	}
	return testContestDatabase(t), testRedisCache(t, address)
}

func measureFreshnessRound(t *testing.T, repo *Repository, cache *LeaderboardRedis, pause time.Duration) freshnessRound {
	t.Helper()
	id, contestStart := seedLeaderboardLoad(t, repo.db, freshnessParticipants, freshnessProblems)
	contest, err := repo.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.RebuildLeaderboard(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	offset, uncertainty := mysqlFreshnessClock(t, repo.db)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	group, ctx := errgroup.WithContext(ctx)
	written := make(chan time.Time, 1)
	begin := time.Now()
	group.Go(func() error {
		ticker := time.NewTicker(freshnessWriteEvery)
		defer ticker.Stop()
		for first := 0; first < freshnessUpdates; first += freshnessWriters {
			var writers errgroup.Group
			for index := first; index < first+freshnessWriters; index++ {
				writers.Go(func() error {
					// 这些用户初始解出 4 题，第 10 题 AC 后进入榜单前 96 名。
					return repo.ApplyProjection(ctx, freshnessEvent(id, int64(4+5*index), contestStart))
				})
			}
			if err := writers.Wait(); err != nil {
				return err
			}
			if first+freshnessWriters == freshnessUpdates {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
		}
		written <- time.Now()
		return nil
	})
	var relayErrors int
	group.Go(func() error {
		relay := biz.CacheRelay{Repository: repo, Sink: cache, Observe: RecordCacheRelayOutcome}
		if pause > 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(pause):
			}
		}
		for ctx.Err() == nil {
			// 与 CacheRelayServer 相同，每轮最多领取 32 条，随后等 1 秒。
			for range 32 {
				claimed, err := relay.RunOnce(ctx)
				if err != nil && ctx.Err() == nil {
					relayErrors++
					t.Logf("experiment=B relay round interrupted: %v", err)
					break
				}
				if !claimed || ctx.Err() != nil {
					break
				}
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
		return nil
	})

	var observed [freshnessUpdates]time.Time
	result, observeErr := observeFreshness(ctx, repo, cache, contest, begin, written, &observed)
	cancel()
	if err := group.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if observeErr != nil {
		t.Fatal(observeErr)
	}
	result.relayErrors = relayErrors

	endOffset, endUncertainty := mysqlFreshnessClock(t, repo.db)
	clockChange := (endOffset - offset).Abs()
	t.Logf("experiment=B clock_offset_start=%s clock_offset_end=%s clock_half_rtt_max=%s", offset, endOffset, max(uncertainty, endUncertainty))
	if clockChange > uncertainty+endUncertainty+time.Millisecond {
		t.Fatalf("MySQL/Go clock offset shifted by %s during measurement", clockChange)
	}

	rows, err := repo.db.QueryContext(t.Context(), `SELECT user_id,result_version,created_at,status FROM contest_cache_outbox WHERE contest_id=? ORDER BY user_id`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var user, version int64
		var created time.Time
		var status string
		if err := rows.Scan(&user, &version, &created, &status); err != nil {
			t.Fatal(err)
		}
		index := len(result.samples)
		if index >= freshnessUpdates || user != int64(4+5*index) || version != 2 || status != "applied" {
			t.Fatalf("unexpected outbox row index=%d user=%d version=%d status=%s", index, user, version, status)
		}
		latency := observed[index].Add(offset).Sub(created)
		if observed[index].IsZero() || latency < 0 {
			t.Fatalf("invalid visibility sample user=%d latency=%s", user, latency)
		}
		result.samples = append(result.samples, latency)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(result.samples) != freshnessUpdates {
		t.Fatalf("got %d samples, want %d", len(result.samples), freshnessUpdates)
	}
	if pause > 0 && result.pending <= 32 {
		t.Fatalf("paused relay did not accumulate more than one batch: peak pending=%d", result.pending)
	}
	checkFreshnessBoard(t, repo, cache, contest, freshnessParticipants)
	return result
}

func observeFreshness(ctx context.Context, repo *Repository, cache *LeaderboardRedis, contest biz.Contest,
	begin time.Time, written <-chan time.Time, observed *[freshnessUpdates]time.Time,
) (freshnessRound, error) {
	var result freshnessRound
	var lastWrite time.Time
	var lastProbe [(freshnessUpdates + freshnessPageSize - 1) / freshnessPageSize]time.Time
	var repairAfter time.Time
	seen := 0
	poll := time.NewTicker(freshnessPollEvery)
	defer poll.Stop()
	queue := time.NewTicker(freshnessQueueEvery)
	defer queue.Stop()
	for {
		select {
		case <-ctx.Done():
			return result, fmt.Errorf("freshness observation stopped: seen=%d/%d peak_pending=%d: %w", seen, freshnessUpdates, result.pending, ctx.Err())
		case lastWrite = <-written:
			result.written = lastWrite.Sub(begin)
			written = nil
		case <-poll.C:
			for i := range lastProbe {
				entries, total, err := cache.Read(ctx, contest, int32(i+1), freshnessPageSize)
				at := time.Now()
				if errors.Is(err, ErrCacheStale) {
					result.staleProbes++
					if !at.Before(repairAfter) {
						repairAfter = at.Add(time.Second)
						if err := verifyFreshnessGeneration(ctx, repo, cache, contest); err != nil {
							return result, err
						}
					}
					continue
				}
				if err != nil || total != freshnessParticipants || len(entries) != freshnessPageSize {
					return result, fmt.Errorf("Redis probe page=%d total=%d entries=%d err=%v", i+1, total, len(entries), err)
				}
				if !lastProbe[i].IsZero() {
					result.probeGap = max(result.probeGap, at.Sub(lastProbe[i]))
				}
				lastProbe[i] = at
				for _, entry := range entries {
					user := entry.GetUserId()
					if user < 4 || user%5 != 4 || (user-4)/5 >= freshnessUpdates {
						continue
					}
					index := (user - 4) / 5
					if entry.GetSolvedCount() == 5 && entry.GetProblems()[freshnessProblems-1].GetSolved() && observed[index].IsZero() {
						observed[index] = at
						seen++
					}
				}
			}
		case <-queue.C:
			var pending, applied, dead int
			var oldestMicros int64
			err := repo.db.QueryRowContext(ctx, `SELECT
				COALESCE(SUM(status='pending'),0), COALESCE(SUM(status='applied'),0), COALESCE(SUM(status='dead'),0),
				COALESCE(MAX(CASE WHEN status='pending' THEN TIMESTAMPDIFF(MICROSECOND,created_at,UTC_TIMESTAMP(6)) END),0)
				FROM contest_cache_outbox WHERE contest_id=?`, contest.ID).Scan(&pending, &applied, &dead, &oldestMicros)
			at := time.Now()
			if err != nil || dead != 0 {
				return result, fmt.Errorf("sample outbox: dead=%d err=%v", dead, err)
			}
			result.pending = max(result.pending, pending)
			result.oldest = max(result.oldest, time.Duration(oldestMicros)*time.Microsecond)
			if applied == freshnessUpdates && pending == 0 && result.applied == 0 {
				result.applied = at.Sub(begin)
			}
		}
		if seen == freshnessUpdates && result.applied > 0 && !lastWrite.IsZero() {
			result.drain = max(0, begin.Add(result.applied).Sub(lastWrite))
			return result, nil
		}
	}
}

func mysqlFreshnessClock(t *testing.T, db *sql.DB) (offset, uncertainty time.Duration) {
	t.Helper()
	for i := range 7 {
		before := time.Now()
		var now time.Time
		if err := db.QueryRowContext(t.Context(), `SELECT UTC_TIMESTAMP(6)`).Scan(&now); err != nil {
			t.Fatal(err)
		}
		halfRTT := time.Since(before) / 2
		if i == 0 || halfRTT < uncertainty {
			offset, uncertainty = now.Sub(before.Add(halfRTT)), halfRTT
		}
	}
	return offset, uncertainty
}

func freshnessEvent(contestID, user int64, start time.Time) biz.ProjectionEvent {
	return biz.ProjectionEvent{EventID: uuid.NewString(), Fact: biz.SubmissionFact{SubmissionJudged: mq.SubmissionJudged{
		SubmissionID: 200000 + user, ContestID: contestID, UserID: user, ProblemID: freshnessProblems, Verdict: "AC",
		SubmittedAt: start.Add(20 * time.Minute), JudgedAt: start.Add(21 * time.Minute),
	}}}
}

func freshnessPercentiles(samples []time.Duration) string {
	slices.Sort(samples)
	at := func(p int) time.Duration { return samples[(len(samples)*p+99)/100-1] }
	return fmt.Sprintf("P50=%s P95=%s P99=%s", at(50), at(95), at(99))
}

func checkFreshnessBoard(t *testing.T, repo *Repository, cache *LeaderboardRedis, contest biz.Contest, participants int) {
	t.Helper()
	ctx := t.Context()
	if err := verifyFreshnessGeneration(ctx, repo, cache, contest); err != nil {
		t.Fatal(err)
	}
	for offset := 0; offset < participants; offset += freshnessPageSize {
		page := int32(offset/freshnessPageSize + 1)
		want, sqlTotal, err := repo.Leaderboard(t.Context(), contest.ID, page, freshnessPageSize)
		if err != nil || sqlTotal != int64(participants) {
			t.Fatalf("SQL page=%d total=%d err=%v", page, sqlTotal, err)
		}
		got, cacheTotal, err := cache.Read(t.Context(), contest, page, freshnessPageSize)
		if errors.Is(err, ErrCacheStale) {
			if err := verifyFreshnessGeneration(ctx, repo, cache, contest); err != nil {
				t.Fatal(err)
			}
			got, cacheTotal, err = cache.Read(ctx, contest, page, freshnessPageSize)
		}
		if err != nil || cacheTotal != sqlTotal || !slices.EqualFunc(got, want, func(a, b *contestv1.LeaderboardEntry) bool { return proto.Equal(a, b) }) {
			t.Fatalf("Redis differs from SQL: page=%d total=%d/%d err=%v", page, cacheTotal, sqlTotal, err)
		}
	}
}

func verifyFreshnessGeneration(ctx context.Context, repo *Repository, cache *LeaderboardRedis, contest biz.Contest) error {
	active, _, err := cache.pointers(ctx, contest.ID)
	if err != nil {
		return err
	}
	if active == "" {
		return ErrCacheIncomplete
	}
	return repo.verifyLeaderboard(ctx, contest, active)
}

// 在独立结算中验证真实 relay 的确认重放与同一用户版本倒序。
func TestLeaderboardFreshnessReplayAndOrdering(t *testing.T) {
	db, cache := freshnessDependencies(t)
	ctx := t.Context()
	repo := NewCachedRepository(db, cache)
	const user = 4
	id, start := seedLeaderboardLoad(t, db, freshnessParticipants, freshnessProblems)
	contest, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.RebuildLeaderboard(ctx, id); err != nil {
		t.Fatal(err)
	}
	old := freshnessEvent(id, user, start)
	correction := old
	correction.EventID = uuid.NewString()
	correction.Fact.Invalidated = true
	correction.Fact.JudgedAt = old.Fact.JudgedAt.Add(time.Second)
	for _, result := range []biz.ProjectionEvent{old, correction, old} {
		if err := repo.ApplyProjection(ctx, result); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM contest_cache_outbox WHERE contest_id=?`, id).Scan(&count); err != nil || count != 2 {
		t.Fatalf("result redelivery generated extra outbox rows: count=%d err=%v", count, err)
	}

	// 旧事件由另一个 worker 持有。新 relay 先应用 v3，随后模拟写后确认失败。
	oldClaim, err := repo.ClaimCacheEvent(ctx, uuid.NewString(), time.Minute)
	if err != nil || oldClaim == nil || oldClaim.Version != "2" {
		t.Fatalf("claim old event: event=%v err=%v", oldClaim, err)
	}
	interrupted := biz.CacheRelay{Repository: failedCacheConfirmation{repo}, Sink: cache}
	if claimed, err := interrupted.RunOnce(ctx); !claimed || err == nil {
		t.Fatalf("expected interruption after applying v3: claimed=%v err=%v", claimed, err)
	}
	active, _, err := cache.pointers(ctx, id)
	if err != nil || active == "" {
		t.Fatalf("active generation: active=%q err=%v", active, err)
	}
	versionKey := cache.generationKeys(id, active)[2]
	assertVersion := func() {
		t.Helper()
		version, err := cache.client.HGet(ctx, versionKey, "4").Int64()
		if err != nil || version != 3 {
			t.Fatalf("Redis version=%d, want 3: err=%v", version, err)
		}
		first, total, err := cache.Read(ctx, contest, 1, 1)
		if err != nil || total != freshnessParticipants || len(first) != 1 || first[0].GetUserId() != user || first[0].GetSolvedCount() != 4 || first[0].GetProblems()[freshnessProblems-1].GetSolved() {
			t.Fatalf("correction state changed: entries=%v total=%d err=%v", first, total, err)
		}
	}
	assertVersion()
	restarted := biz.CacheRelay{Repository: NewCachedRepository(db, cache), Sink: cache}
	for _, version := range []int{3, 2} {
		// 将对应事件的租约移到过去，无需等待 30 秒再观察真实领取逻辑。
		expired, err := db.ExecContext(ctx, `UPDATE contest_cache_outbox SET lease_until=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND
			WHERE contest_id=? AND result_version=? AND status='pending' AND lease_owner IS NOT NULL`, id, version)
		if err != nil {
			t.Fatal(err)
		}
		affected, err := expired.RowsAffected()
		if err != nil || affected != 1 {
			t.Fatalf("expire version %d lease: rows=%d err=%v", version, affected, err)
		}
		if claimed, err := restarted.RunOnce(ctx); !claimed || err != nil {
			t.Fatalf("replay version %d: claimed=%v err=%v", version, claimed, err)
		}
		assertVersion()
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM contest_cache_outbox WHERE contest_id=? AND status='applied'`, id).Scan(&count); err != nil || count != 2 {
		t.Fatalf("outbox did not drain: applied=%d err=%v", count, err)
	}
	checkFreshnessBoard(t, repo, cache, contest, freshnessParticipants)
	t.Log("experiment=B duplicate_result=1 duplicate_outbox=1 late_outbox=1 final_version=3 applied=2 pending=0 dead=0")
}
