package outbox_test

// Behaviour of the outbox relay and of the producer side of the outbox (refactor plan,
// phase 1, outbox group). Pins today's behaviour, including the parts that are weaknesses:
//   - a row that cannot be published blocks every later row (head-of-line blocking);
//   - RelayOnce returns a nil error when Redis is down and nothing could be published;
//   - the XADDs happen inside the open claim transaction, in id order.
// A refactor must keep all of it, or change it on purpose and say so.
//
// Most cases need a real Redis (TEST_REDIS_ADDR) and skip without it. The Redis-down cases
// and the producer-atomicity case need only the database / nothing at all.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/hieumai1507/hpay-backend/internal/outbox"
	store "github.com/hieumai1507/hpay-backend/internal/store/gen"
	"github.com/hieumai1507/hpay-backend/internal/testutil"
	"github.com/hieumai1507/hpay-backend/internal/workflow"
)

func TestMain(m *testing.M) { os.Exit(testutil.RunSerialized(m)) }

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func realRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = rdb.Close() })
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis at %s unreachable: %v", addr, err)
	}
	return rdb
}

func deadRedis(t *testing.T) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 300 * time.Millisecond, MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

// freshOutbox retires every unpublished row left by earlier tests (the relay claims ANY
// pending row, so a test must start from an empty queue). Same thing RunSerialized does.
func freshOutbox(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE outbox SET published_at = now() WHERE published_at IS NULL`); err != nil {
		t.Fatalf("retire pending outbox rows: %v", err)
	}
}

func addRow(t *testing.T, pool *pgxpool.Pool, eventType string, payload any, availableAt time.Time) int64 {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	id, err := store.New(pool).InsertOutbox(context.Background(), store.InsertOutboxParams{
		Aggregate: "outbox-test", EventType: eventType, Payload: b,
		AvailableAt: pgtype.Timestamptz{Time: availableAt, Valid: true},
	})
	if err != nil {
		t.Fatalf("insert outbox row: %v", err)
	}
	return id
}

func isPublished(t *testing.T, pool *pgxpool.Pool, id int64) bool {
	t.Helper()
	var published bool
	if err := pool.QueryRow(context.Background(), `SELECT published_at IS NOT NULL FROM outbox WHERE id = $1`, id).Scan(&published); err != nil {
		t.Fatalf("read outbox row %d: %v", id, err)
	}
	return published
}

func uniqueHandler(t *testing.T, rdb *redis.Client) string {
	t.Helper()
	h := "outbox-test-" + uuid.NewString()
	t.Cleanup(func() { rdb.Del(context.Background(), workflow.StepStream(h)) })
	return h
}

// entryN returns the "n" field of a published payload and checks the two fixed fields.
func entryN(t *testing.T, m redis.XMessage, wantType string) int {
	t.Helper()
	if got := m.Values["type"]; got != wantType {
		t.Fatalf("entry %s type = %v, want %q", m.ID, got, wantType)
	}
	raw, ok := m.Values["payload"].(string)
	if !ok {
		t.Fatalf("entry %s payload is %T, want a string", m.ID, m.Values["payload"])
	}
	var p struct {
		N int `json:"n"`
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatalf("entry %s payload %q: %v", m.ID, raw, err)
	}
	if len(m.Values) != 2 {
		t.Fatalf("entry %s has fields %v, want exactly type and payload", m.ID, m.Values)
	}
	return p.N
}

func entries(t *testing.T, rdb *redis.Client, stream string) []redis.XMessage {
	t.Helper()
	msgs, err := rdb.XRange(context.Background(), stream, "-", "+").Result()
	if err != nil {
		t.Fatalf("XRANGE %s: %v", stream, err)
	}
	return msgs
}

func ns(t *testing.T, msgs []redis.XMessage, wantType string) []int {
	t.Helper()
	out := make([]int, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, entryN(t, m, wantType))
	}
	return out
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func lastID(rdb *redis.Client, stream string) string {
	msgs, err := rdb.XRevRangeN(context.Background(), stream, "+", "-", 1).Result()
	if err != nil || len(msgs) == 0 {
		return "0-0"
	}
	return msgs[0].ID
}

// ---------------------------------------------------------------------------------------
// RelayOnce
// ---------------------------------------------------------------------------------------

func TestRelayOnce_RoutesAndPublishesInIDOrder(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	rdb := realRedis(t)
	ctx := context.Background()
	freshOutbox(t, pool)

	hA, hB := uniqueHandler(t, rdb), uniqueHandler(t, rdb)
	marker := uuid.NewString()
	before := lastID(rdb, workflow.EventsStream)
	now := time.Now()
	id1 := addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": hA, "n": 1}, now)
	id2 := addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": hB, "n": 2}, now)
	id3 := addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": hA, "n": 3}, now)
	id4 := addRow(t, pool, workflow.EventStepResult, map[string]any{"marker": marker, "n": 4}, now)

	n, err := outbox.NewRelay(pool, rdb, quietLog()).RelayOnce(ctx, 100)
	if err != nil || n != 4 {
		t.Fatalf("RelayOnce = (%d, %v), want (4, nil)", n, err)
	}

	if got := ns(t, entries(t, rdb, workflow.StepStream(hA)), workflow.EventStepStart); !equalInts(got, []int{1, 3}) {
		t.Fatalf("stream of handler A holds n=%v, want [1 3] in id order", got)
	}
	if got := ns(t, entries(t, rdb, workflow.StepStream(hB)), workflow.EventStepStart); !equalInts(got, []int{2}) {
		t.Fatalf("stream of handler B holds n=%v, want [2]", got)
	}

	// The result went to the shared wf:events stream. Find ours by its marker, then remove it.
	var found int
	evs, err := rdb.XRange(ctx, workflow.EventsStream, "("+before, "+").Result()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range evs {
		if raw, _ := m.Values["payload"].(string); raw != "" {
			var p struct {
				Marker string `json:"marker"`
			}
			if json.Unmarshal([]byte(raw), &p) == nil && p.Marker == marker {
				found++
				if m.Values["type"] != workflow.EventStepResult {
					t.Fatalf("wf:events entry type = %v", m.Values["type"])
				}
				rdb.XDel(ctx, workflow.EventsStream, m.ID)
			}
		}
	}
	if found != 1 {
		t.Fatalf("found %d entries with our marker in wf:events, want 1", found)
	}

	for _, id := range []int64{id1, id2, id3, id4} {
		if !isPublished(t, pool, id) {
			t.Fatalf("outbox row %d was not marked published", id)
		}
	}
	if n, err := outbox.NewRelay(pool, rdb, quietLog()).RelayOnce(ctx, 100); err != nil || n != 0 {
		t.Fatalf("second RelayOnce = (%d, %v), want (0, nil): nothing may be published twice", n, err)
	}
}

func TestRelayOnce_LeavesUnavailableAndAlreadyPublishedRowsAlone(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	rdb := realRedis(t)
	ctx := context.Background()
	freshOutbox(t, pool)
	h := uniqueHandler(t, rdb)

	future := addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": h, "n": 1}, time.Now().Add(time.Hour))
	done := addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": h, "n": 2}, time.Now())
	if _, err := pool.Exec(ctx, `UPDATE outbox SET published_at = now() WHERE id = $1`, done); err != nil {
		t.Fatal(err)
	}
	ready := addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": h, "n": 3}, time.Now())

	n, err := outbox.NewRelay(pool, rdb, quietLog()).RelayOnce(ctx, 100)
	if err != nil || n != 1 {
		t.Fatalf("RelayOnce = (%d, %v), want (1, nil)", n, err)
	}
	if got := ns(t, entries(t, rdb, workflow.StepStream(h)), workflow.EventStepStart); !equalInts(got, []int{3}) {
		t.Fatalf("stream holds n=%v, want only [3]", got)
	}
	if isPublished(t, pool, future) {
		t.Fatal("a row whose available_at is in the future must not be published yet")
	}
	if !isPublished(t, pool, ready) {
		t.Fatal("the ready row must be marked published")
	}
}

func TestRelayOnce_HonoursTheBatchSizeAndKeepsIDOrder(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	rdb := realRedis(t)
	ctx := context.Background()
	freshOutbox(t, pool)
	h := uniqueHandler(t, rdb)

	ids := make([]int64, 5)
	for i := range ids {
		ids[i] = addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": h, "n": i + 1}, time.Now())
	}
	relay := outbox.NewRelay(pool, rdb, quietLog())

	n, err := relay.RelayOnce(ctx, 2)
	if err != nil || n != 2 {
		t.Fatalf("RelayOnce(2) = (%d, %v), want (2, nil)", n, err)
	}
	if got := ns(t, entries(t, rdb, workflow.StepStream(h)), workflow.EventStepStart); !equalInts(got, []int{1, 2}) {
		t.Fatalf("after the first batch the stream holds %v, want [1 2] (lowest ids first)", got)
	}
	for i, id := range ids {
		if want := i < 2; isPublished(t, pool, id) != want {
			t.Fatalf("row %d published = %v, want %v", id, !want, want)
		}
	}

	n, err = relay.RelayOnce(ctx, 100)
	if err != nil || n != 3 {
		t.Fatalf("RelayOnce(100) = (%d, %v), want (3, nil)", n, err)
	}
	if got := ns(t, entries(t, rdb, workflow.StepStream(h)), workflow.EventStepStart); !equalInts(got, []int{1, 2, 3, 4, 5}) {
		t.Fatalf("final stream = %v, want [1 2 3 4 5]", got)
	}
}

// Redis unreachable: today RelayOnce reports success with zero rows and an nil error, and the
// rows stay pending. The relay's Run loop therefore never logs "pass failed" for a Redis
// outage, it just publishes nothing. Needs no running Redis.
func TestRelayOnce_RedisDownPublishesNothingAndKeepsTheRows(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	ctx := context.Background()
	freshOutbox(t, pool)
	relay := outbox.NewRelay(pool, deadRedis(t), quietLog())

	if n, err := relay.RelayOnce(ctx, 100); err != nil || n != 0 {
		t.Fatalf("empty outbox with Redis down: RelayOnce = (%d, %v), want (0, nil)", n, err)
	}

	ids := []int64{
		addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": "h", "n": 1}, time.Now()),
		addRow(t, pool, workflow.EventStepResult, map[string]any{"n": 2}, time.Now()),
	}
	n, err := relay.RelayOnce(ctx, 100)
	if err != nil || n != 0 {
		t.Fatalf("Redis down: RelayOnce = (%d, %v), want (0, nil)", n, err)
	}
	for _, id := range ids {
		if isPublished(t, pool, id) {
			t.Fatalf("row %d was marked published although Redis was unreachable", id)
		}
	}
	t.Cleanup(func() { freshOutbox(t, pool) })
}

// failXAdd makes XADD to one named stream fail while armed.
type failXAdd struct {
	stream string
	armed  atomic.Bool
}

func (h *failXAdd) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *failXAdd) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *failXAdd) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.armed.Load() && cmd.Name() == "xadd" {
			if args := cmd.Args(); len(args) > 1 && args[1] == h.stream {
				err := errors.New("injected xadd failure")
				cmd.SetErr(err)
				return err
			}
		}
		return next(ctx, cmd)
	}
}

// The first failed XADD ends the pass: the rows before it are published and committed, the
// failed row AND every row after it stay pending, even when their own streams are healthy
// (head-of-line blocking: a poison row stalls the whole queue). Nothing is lost: once the
// failure clears, the next pass publishes the rest in order.
func TestRelayOnce_StopsAtTheFirstFailedPublishAndLosesNothing(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	rdb := realRedis(t)
	ctx := context.Background()
	freshOutbox(t, pool)

	okStream, badStream := uniqueHandler(t, rdb), uniqueHandler(t, rdb)
	hook := &failXAdd{stream: workflow.StepStream(badStream)}
	hook.armed.Store(true)
	rdb.AddHook(hook)

	id1 := addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": okStream, "n": 1}, time.Now())
	id2 := addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": badStream, "n": 2}, time.Now())
	id3 := addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": okStream, "n": 3}, time.Now())
	relay := outbox.NewRelay(pool, rdb, quietLog())

	n, err := relay.RelayOnce(ctx, 100)
	if err != nil || n != 1 {
		t.Fatalf("RelayOnce with a failing stream = (%d, %v), want (1, nil)", n, err)
	}
	if !isPublished(t, pool, id1) || isPublished(t, pool, id2) || isPublished(t, pool, id3) {
		t.Fatalf("published flags after the failure = (%v, %v, %v), want (true, false, false)",
			isPublished(t, pool, id1), isPublished(t, pool, id2), isPublished(t, pool, id3))
	}
	if got := ns(t, entries(t, rdb, workflow.StepStream(okStream)), workflow.EventStepStart); !equalInts(got, []int{1}) {
		t.Fatalf("healthy stream holds %v, want [1]: row 3 must not jump the queue", got)
	}

	hook.armed.Store(false)
	n, err = relay.RelayOnce(ctx, 100)
	if err != nil || n != 2 {
		t.Fatalf("RelayOnce after recovery = (%d, %v), want (2, nil)", n, err)
	}
	if got := ns(t, entries(t, rdb, workflow.StepStream(okStream)), workflow.EventStepStart); !equalInts(got, []int{1, 3}) {
		t.Fatalf("healthy stream after recovery = %v, want [1 3]", got)
	}
	if got := ns(t, entries(t, rdb, workflow.StepStream(badStream)), workflow.EventStepStart); !equalInts(got, []int{2}) {
		t.Fatalf("recovered stream = %v, want [2]", got)
	}
	for _, id := range []int64{id1, id2, id3} {
		if !isPublished(t, pool, id) {
			t.Fatalf("row %d still pending after recovery", id)
		}
	}
}

// FOR UPDATE SKIP LOCKED: relays running at the same time never publish a row twice and never
// leave one behind. Three relays, 300 rows, 100 per pass: every row is claimed by exactly one.
func TestRelayOnce_ConcurrentRelaysPublishEveryRowExactlyOnce(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	rdb := realRedis(t)
	ctx := context.Background()
	freshOutbox(t, pool)
	h := uniqueHandler(t, rdb)

	const total = 300
	ids := make([]int64, total)
	for i := range ids {
		ids[i] = addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": h, "n": i + 1}, time.Now())
	}

	var wg sync.WaitGroup
	counts := make([]int, 3)
	errs := make([]error, 3)
	start := make(chan struct{})
	for i := range counts {
		wg.Go(func() {
			<-start
			counts[i], errs[i] = outbox.NewRelay(pool, rdb, quietLog()).RelayOnce(ctx, 100)
		})
	}
	close(start)
	wg.Wait()

	sum := 0
	for i := range counts {
		if errs[i] != nil {
			t.Fatalf("relay %d: %v", i, errs[i])
		}
		sum += counts[i]
	}
	if sum != total {
		t.Fatalf("relays published %v rows in total (%d), want %d", counts, sum, total)
	}

	seen := map[int]int{}
	for _, m := range entries(t, rdb, workflow.StepStream(h)) {
		seen[entryN(t, m, workflow.EventStepStart)]++
	}
	if len(seen) != total {
		t.Fatalf("the stream holds %d distinct payloads, want %d", len(seen), total)
	}
	for n, c := range seen {
		if c != 1 {
			t.Fatalf("payload n=%d was published %d times", n, c)
		}
	}
	for _, id := range ids {
		if !isPublished(t, pool, id) {
			t.Fatalf("row %d was not marked published", id)
		}
	}
}

// ---------------------------------------------------------------------------------------
// Run
// ---------------------------------------------------------------------------------------

func TestRun_PublishesAllPendingRowsAndStopsWhenTheContextIsCancelled(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	rdb := realRedis(t)
	freshOutbox(t, pool)
	h := uniqueHandler(t, rdb)

	const total = 250 // more than two full batches: the pass must go on without waiting for the next tick
	ids := make([]int64, total)
	for i := range ids {
		ids[i] = addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": h, "n": i + 1}, time.Now())
	}

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		outbox.NewRelay(pool, rdb, quietLog()).Run(ctx)
		close(stopped)
	}()

	deadline := time.Now().Add(10 * time.Second)
	for !isPublished(t, pool, ids[total-1]) {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("Run did not publish the pending rows within 10 s")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}

	msgs := entries(t, rdb, workflow.StepStream(h))
	got := ns(t, msgs, workflow.EventStepStart)
	if len(got) != total {
		t.Fatalf("stream holds %d entries, want %d", len(got), total)
	}
	for i, n := range got {
		if n != i+1 {
			t.Fatalf("entry %d has n=%d, want %d (id order)", i, n, i+1)
		}
	}
}

// A full batch means more rows are waiting, so Run relays again at once instead of idling until
// the next 200 ms tick. 1000 rows are ten full batches: drained back to back they take a few
// hundred ms; one batch per tick would need at least ten ticks (2 s). The bound sits between
// the two. If this fails on a very slow machine, compare the logged duration before relaxing it.
func TestRun_DrainsFullBatchesWithoutWaitingForTheNextTick(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	rdb := realRedis(t)
	freshOutbox(t, pool)
	h := uniqueHandler(t, rdb)

	const total = 1000
	var last int64
	for i := 1; i <= total; i++ {
		last = addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": h, "n": i}, time.Now())
	}

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	started := time.Now()
	go func() {
		outbox.NewRelay(pool, rdb, quietLog()).Run(ctx)
		close(stopped)
	}()
	defer func() {
		cancel()
		<-stopped
	}()

	for !isPublished(t, pool, last) {
		if time.Since(started) > 5*time.Second {
			t.Fatal("the rows were not published within 5 s")
		}
		time.Sleep(10 * time.Millisecond)
	}
	took := time.Since(started)
	t.Logf("1000 rows published in %v", took)
	if took > 1600*time.Millisecond {
		t.Fatalf("1000 rows took %v; draining full batches back to back should need well under 1.6 s (one batch per 200 ms tick would need 2 s or more)", took)
	}
}

// Run polls every 200 ms: one pending row must reach the stream within a few ticks. The bound
// is deliberately loose (1.5 s, about seven ticks) so a loaded machine does not make it flaky,
// yet a slower tick (for example 2 s) fails it.
func TestRun_PollsAboutEvery200Milliseconds(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	rdb := realRedis(t)
	freshOutbox(t, pool)
	h := uniqueHandler(t, rdb)
	id := addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": h, "n": 1}, time.Now())

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	started := time.Now()
	go func() {
		outbox.NewRelay(pool, rdb, quietLog()).Run(ctx)
		close(stopped)
	}()
	defer func() {
		cancel()
		<-stopped
	}()

	for !isPublished(t, pool, id) {
		if time.Since(started) > 1500*time.Millisecond {
			t.Fatalf("the row was still pending %v after Run started; the poll interval is about 200 ms", time.Since(started))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// When a pass fails with an error (here: the database pool is closed), Run logs it and keeps
// going; it only returns when its context is cancelled. A Redis outage never takes this path
// (RelayOnce returns a nil error then), so the error branch needs its own case.
func TestRun_SurvivesAFailingPass(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	pool.Close() // every Begin from now on returns an error

	if _, err := outbox.NewRelay(pool, deadRedis(t), quietLog()).RelayOnce(context.Background(), 100); err == nil {
		t.Fatal("RelayOnce on a closed pool returned nil; this test no longer exercises the error path")
	}

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		outbox.NewRelay(pool, deadRedis(t), quietLog()).Run(ctx)
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("Run returned by itself after a failing pass")
	case <-time.After(700 * time.Millisecond): // three or four failing ticks
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}

// A Redis outage must not stop the loop: Run keeps polling, publishes nothing, and returns
// only when its context is cancelled. Needs no running Redis.
func TestRun_KeepsRunningWhileRedisIsDown(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	freshOutbox(t, pool)
	id := addRow(t, pool, workflow.EventStepStart, map[string]any{"handler": "h", "n": 1}, time.Now())
	t.Cleanup(func() { freshOutbox(t, pool) })

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		outbox.NewRelay(pool, deadRedis(t), quietLog()).Run(ctx)
		close(stopped)
	}()

	select {
	case <-stopped:
		t.Fatal("Run returned by itself while Redis was down")
	case <-time.After(900 * time.Millisecond): // several 200 ms ticks
	}
	if isPublished(t, pool, id) {
		t.Fatal("a row was marked published although Redis was unreachable")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}

// ---------------------------------------------------------------------------------------
// Producer side: the outbox row is part of the caller's transaction (constitution C-06)
// ---------------------------------------------------------------------------------------

func newTxn(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(context.Background(), `INSERT INTO transactions (ref_code, type, amount, initiated_by)
		VALUES ($1, 'p2p', 100, $2) RETURNING id`, "OBX"+uuid.NewString()[:12], userID).Scan(&id)
	if err != nil {
		t.Fatalf("insert transaction: %v", err)
	}
	return id
}

func outboxRowsFor(t *testing.T, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, instance uuid.UUID) int {
	t.Helper()
	var n int
	if err := q.QueryRow(context.Background(), `SELECT count(*) FROM outbox WHERE payload->>'instance_id' = $1`, instance.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func instanceRows(t *testing.T, pool *pgxpool.Pool, instance uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM workflow_instances WHERE id = $1`, instance).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEngineStart_OutboxRowCommitsOrRollsBackWithTheCaller(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	ctx := context.Background()
	freshOutbox(t, pool)
	t.Cleanup(func() { freshOutbox(t, pool) })
	engine := workflow.NewEngine(pool, quietLog())
	userID, _ := testutil.NewUserWithWallet(t, pool)

	def, err := store.New(pool).GetActiveDefinitionByName(ctx, "p2p_transfer")
	if err != nil {
		t.Fatalf("active p2p_transfer definition: %v", err)
	}
	steps, err := workflow.ParseSteps(def.Steps)
	if err != nil || len(steps) == 0 {
		t.Fatalf("parse steps: %v (%d steps)", err, len(steps))
	}
	first := steps[0]

	t.Run("rolled back: neither the instance nor the event survives", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		txnID := newTxn(t, pool, userID)
		t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM transactions WHERE id = $1`, txnID) })
		inst, err := engine.Start(ctx, tx, "p2p_transfer", txnID, map[string]any{"k": "v"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if got := outboxRowsFor(t, tx, inst); got != 1 {
			t.Fatalf("inside the transaction the event is visible %d times, want 1", got)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if got := outboxRowsFor(t, pool, inst); got != 0 {
			t.Fatalf("after rollback %d outbox row(s) remain, want 0", got)
		}
		if got := instanceRows(t, pool, inst); got != 0 {
			t.Fatalf("after rollback %d workflow instance(s) remain, want 0", got)
		}
	})

	t.Run("committed: exactly one step.start event for the first step, still unpublished", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		inst, err := engine.Start(ctx, tx, "p2p_transfer", newTxn(t, pool, userID), nil)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		// This commit leaves a RUNNING instance behind. On a shared database it would turn
		// "stuck" five minutes later and push other tests' fixtures off the first page of the
		// admin workflow list (TestWorkflowInstancesFilter_StuckOnly). Remove it, newest first
		// (workflow_instances references the transaction).
		t.Cleanup(func() {
			var txnID uuid.UUID
			if err := pool.QueryRow(ctx, `SELECT transaction_id FROM workflow_instances WHERE id = $1`, inst).Scan(&txnID); err != nil {
				return
			}
			_, _ = pool.Exec(ctx, `DELETE FROM outbox WHERE payload->>'instance_id' = $1`, inst.String())
			_, _ = pool.Exec(ctx, `DELETE FROM step_executions WHERE instance_id = $1`, inst)
			_, _ = pool.Exec(ctx, `DELETE FROM workflow_instances WHERE id = $1`, inst)
			_, _ = pool.Exec(ctx, `DELETE FROM transactions WHERE id = $1`, txnID)
		})
		if got := instanceRows(t, pool, inst); got != 1 {
			t.Fatalf("%d workflow instance(s) after commit, want 1", got)
		}
		if got := outboxRowsFor(t, pool, inst); got != 1 {
			t.Fatalf("%d outbox row(s) after commit, want exactly 1", got)
		}

		var (
			aggregate, eventType string
			payload              []byte
			due, pending         bool
		)
		if err := pool.QueryRow(ctx, `SELECT aggregate, event_type, payload, available_at <= now(), published_at IS NULL
			FROM outbox WHERE payload->>'instance_id' = $1`, inst.String()).Scan(&aggregate, &eventType, &payload, &due, &pending); err != nil {
			t.Fatal(err)
		}
		if aggregate != "workflow" || eventType != workflow.EventStepStart {
			t.Fatalf("outbox row is (%q, %q), want (workflow, %s)", aggregate, eventType, workflow.EventStepStart)
		}
		if !due || !pending {
			t.Fatalf("available now = %v, unpublished = %v; both must be true so the relay picks it up", due, pending)
		}
		var ev workflow.StartEvent
		if err := json.Unmarshal(payload, &ev); err != nil {
			t.Fatalf("payload %s: %v", payload, err)
		}
		if ev.InstanceID != inst || ev.Step != first.Name || ev.Handler != first.Handler || ev.Attempt != 1 || ev.Compensate {
			t.Fatalf("payload = %+v, want instance %s, step %s, handler %s, attempt 1, not compensating",
				ev, inst, first.Name, first.Handler)
		}
	})
}
