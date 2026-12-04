//go:build integration

package broker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"go.ddupan.top/ayatori/internal/controlplane/broker"
	"go.ddupan.top/ayatori/internal/controlplane/store"
	"go.ddupan.top/ayatori/internal/testenv"
)

const (
	widget = "Widget"
	gadget = "Gadget"
)

func openStore(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(t.Context(), testenv.PostgreSQLDatabase(t))
	if err != nil {
		t.Fatal("open store:", err)
	}
	t.Cleanup(db.Close)
	if _, err := db.Write(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(t.Context(), `CREATE TABLE items (kind text, name text, value int, PRIMARY KEY (kind, name))`)
		return err
	}); err != nil {
		t.Fatal("create table:", err)
	}
	return db
}

func put(ctx context.Context, db *store.DB, kind, name string, value int) (store.Revision, error) {
	return db.Write(ctx, func(tx *store.Tx) error {
		return putIn(ctx, tx, kind, name, value)
	})
}

func putIn(ctx context.Context, tx *store.Tx, kind, name string, value int) error {
	if _, err := tx.Exec(ctx, `INSERT INTO items VALUES ($1, $2, $3)
		ON CONFLICT (kind, name) DO UPDATE SET value = excluded.value`, kind, name, value); err != nil {
		return err
	}
	object, err := json.Marshal(map[string]any{"name": name, "value": value})
	if err != nil {
		return err
	}
	tx.Record(store.Change{Kind: kind, Key: name, Type: store.Modified, Object: object})
	return nil
}

func mustPut(t *testing.T, db *store.DB, kind, name string, value int) store.Revision {
	t.Helper()
	revision, err := put(t.Context(), db, kind, name, value)
	if err != nil {
		t.Fatal("write:", err)
	}
	return revision
}

func startBroker(t *testing.T, db *store.DB, options broker.Options) (*broker.Broker, context.CancelFunc) {
	t.Helper()
	b := broker.New(db, options)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = b.Run(ctx)
	}()
	stop := func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return b, stop
}

// listRevision 模拟客户端的 list：在同一快照中读取对象与 revision。
func listRevision(t *testing.T, db *store.DB) store.Revision {
	t.Helper()
	var revision store.Revision
	if err := db.Read(t.Context(), func(_ pgx.Tx, current store.Revision) error {
		revision = current
		return nil
	}); err != nil {
		t.Fatal("read:", err)
	}
	return revision
}

// committed 直接从变更表读出 revision 之后的 Widget 变更，作为订阅应收到内容的事实来源。
func committed(t *testing.T, db *store.DB, after store.Revision) []store.Event {
	t.Helper()
	var events []store.Event
	if err := db.Read(t.Context(), func(tx pgx.Tx, _ store.Revision) error {
		rows, err := tx.Query(t.Context(), `SELECT revision, kind, key, type, object FROM changes
			WHERE kind = $1 AND revision > $2 ORDER BY revision, seq`, widget, after)
		if err != nil {
			return err
		}
		events, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.Event, error) {
			var event store.Event
			err := row.Scan(&event.Revision, &event.Kind, &event.Key, &event.Type, &event.Object)
			return event, err
		})
		return err
	}); err != nil {
		t.Fatal("read changes:", err)
	}
	return events
}

func subscribe(t *testing.T, b *broker.Broker, from store.Revision) *broker.Subscription {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	sub, err := b.Subscribe(ctx, from, widget)
	if err != nil {
		t.Fatalf("subscribe from %d: %v", from, err)
	}
	t.Cleanup(sub.Close)
	return sub
}

func receive(t *testing.T, sub *broker.Subscription, n int) []store.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	events := make([]store.Event, 0, n)
	for len(events) < n {
		event, err := sub.Next(ctx)
		if err != nil {
			t.Fatalf("after %d of %d events: %v", len(events), n, err)
		}
		events = append(events, event)
	}
	return events
}

func expectNothingMore(t *testing.T, sub *broker.Subscription) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if event, err := sub.Next(ctx); err == nil {
		t.Fatalf("unexpected extra event %+v", event)
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("unexpected error:", err)
	}
}

func equal(t *testing.T, got, want []store.Event) {
	t.Helper()
	if !slices.EqualFunc(got, want, func(a, b store.Event) bool {
		return a.Revision == b.Revision && a.Kind == b.Kind && a.Key == b.Key && a.Type == b.Type &&
			string(a.Object) == string(b.Object)
	}) {
		t.Fatalf("events differ\n got: %v\nwant: %v", summarize(got), summarize(want))
	}
}

func summarize(events []store.Event) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = fmt.Sprintf("%d/%s/%s", e.Revision, e.Kind, e.Key)
	}
	return out
}

// 并发写入期间 list，再从 list 的 revision 开始 watch：收到的恰好是之后提交的全部同类变更，
// 按提交顺序，不漏、不重、不混入其他类。
func TestWatchFromListRevisionMissesNothingUnderConcurrentWrites(t *testing.T) {
	db := openStore(t)
	b, _ := startBroker(t, db, broker.Options{})

	const writers, writes = 8, 40
	var done atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for w := range writers {
		wg.Go(func() {
			for i := range writes {
				kind := widget
				if i%3 == 0 {
					kind = gadget
				}
				if _, err := put(t.Context(), db, kind, fmt.Sprintf("w%d-%d", w, i%5), i); err != nil {
					errs <- err
					return
				}
				done.Add(1)
			}
		})
	}
	for done.Load() < writers*writes/4 {
		time.Sleep(time.Millisecond)
	}
	from := listRevision(t, db)
	sub := subscribe(t, b, from)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal("writer:", err)
	}

	want := committed(t, db, from)
	if len(want) == 0 {
		t.Fatal("no writes after the list revision; test does not exercise concurrency")
	}
	equal(t, receive(t, sub, len(want)), want)
	expectNothingMore(t, sub)
}

// 订阅多类变更时按提交顺序交错送达，不订阅的类不送达。
func TestSubscriptionToSeveralKindsKeepsCommitOrder(t *testing.T) {
	db := openStore(t)
	b, _ := startBroker(t, db, broker.Options{})
	from := listRevision(t, db)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	sub, err := b.Subscribe(ctx, from, widget, gadget)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Close)

	type write struct{ kind, name string }
	writes := []write{{gadget, "a"}, {widget, "b"}, {"Other", "c"}, {gadget, "d"}, {widget, "e"}}
	var want []store.Revision
	for _, w := range writes {
		revision := mustPut(t, db, w.kind, w.name, 1)
		if w.kind != "Other" {
			want = append(want, revision)
		}
	}
	got := receive(t, sub, len(want))
	for i, event := range got {
		if event.Revision != want[i] {
			t.Fatalf("event %d is %s/%s at %d, want revision %d", i, event.Kind, event.Key, event.Revision, want[i])
		}
	}
	expectNothingMore(t, sub)
}

// 一个事务记录的多个变更共享同一 revision，按记录顺序送达。
func TestChangesOfOneTransactionShareRevisionInOrder(t *testing.T) {
	db := openStore(t)
	b, _ := startBroker(t, db, broker.Options{})
	from := listRevision(t, db)
	sub := subscribe(t, b, from)

	revision, err := db.Write(t.Context(), func(tx *store.Tx) error {
		for _, name := range []string{"c", "a", "b"} {
			if err := putIn(t.Context(), tx, widget, name, 1); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got := receive(t, sub, 3)
	for i, name := range []string{"c", "a", "b"} {
		if got[i].Revision != revision || got[i].Key != name {
			t.Fatalf("event %d = %d/%s, want %d/%s", i, got[i].Revision, got[i].Key, revision, name)
		}
	}
}

// 回滚的写入不产生事件，之后的写入照常送达。
func TestRolledBackWriteProducesNoEvent(t *testing.T) {
	db := openStore(t)
	b, _ := startBroker(t, db, broker.Options{})
	sub := subscribe(t, b, listRevision(t, db))

	failure := errors.New("abort")
	if _, err := db.Write(t.Context(), func(tx *store.Tx) error {
		if err := putIn(t.Context(), tx, widget, "lost", 1); err != nil {
			return err
		}
		return failure
	}); !errors.Is(err, failure) {
		t.Fatal("expected the write to fail with its own error, got", err)
	}
	mustPut(t, db, widget, "kept", 2)

	got := receive(t, sub, 1)
	if got[0].Key != "kept" {
		t.Fatalf("got %s, want kept", got[0].Key)
	}
	expectNothingMore(t, sub)
}

// broker（主进程）重启后，订阅方从上次收到的 revision 续传，不需要重新 list。
func TestResumeAcrossBrokerRestart(t *testing.T) {
	db := openStore(t)
	first, stop := startBroker(t, db, broker.Options{})
	from := listRevision(t, db)
	sub := subscribe(t, first, from)
	mustPut(t, db, widget, "a", 1)
	mustPut(t, db, widget, "b", 1)
	seen := receive(t, sub, 2)
	stop()

	mustPut(t, db, widget, "c", 1)
	mustPut(t, db, gadget, "x", 1)
	mustPut(t, db, widget, "a", 2)

	second, _ := startBroker(t, db, broker.Options{})
	resumed := subscribe(t, second, seen[len(seen)-1].Revision)
	want := committed(t, db, seen[len(seen)-1].Revision)
	equal(t, receive(t, resumed, len(want)), want)
}

// 已压缩掉的 revision 不能续传，返回 ErrRevisionTooOld，客户端应重新 list。
func TestCompactedRevisionIsTooOld(t *testing.T) {
	db := openStore(t)
	old := listRevision(t, db)
	for i := range 10 {
		mustPut(t, db, widget, "a", i)
	}
	if err := db.Compact(t.Context(), 3); err != nil {
		t.Fatal("compact:", err)
	}
	b, _ := startBroker(t, db, broker.Options{})

	if _, err := b.Subscribe(t.Context(), old, widget); !errors.Is(err, broker.ErrRevisionTooOld) {
		t.Fatal("expected ErrRevisionTooOld, got", err)
	}
	current := listRevision(t, db)
	sub := subscribe(t, b, current)
	revision := mustPut(t, db, widget, "b", 1)
	if got := receive(t, sub, 1); got[0].Revision != revision {
		t.Fatalf("got revision %d, want %d", got[0].Revision, revision)
	}
}

// 超出内存窗口的 revision 同样过期，即使数据库中尚未压缩。
func TestRevisionOutsideWindowIsTooOld(t *testing.T) {
	db := openStore(t)
	b, _ := startBroker(t, db, broker.Options{Window: 5})
	old := listRevision(t, db)
	var last store.Revision
	for i := range 12 {
		last = mustPut(t, db, widget, "a", i)
	}
	// 收到最后一个变更，说明 broker 已经读到 last、窗口已经裁剪。
	receive(t, subscribe(t, b, last-1), 1)

	if _, err := b.Subscribe(t.Context(), old, widget); !errors.Is(err, broker.ErrRevisionTooOld) {
		t.Fatal("expected ErrRevisionTooOld, got", err)
	}
	recent := last - 3
	got := receive(t, subscribe(t, b, recent), 3)
	equal(t, got, committed(t, db, recent))
}

// 不读取的订阅方积压超过上限时被结束，返回 ErrFellBehind，不拖住 broker 与其他订阅方。
func TestSlowSubscriberFallsBehind(t *testing.T) {
	db := openStore(t)
	b, _ := startBroker(t, db, broker.Options{Pending: 4})
	from := listRevision(t, db)
	slow := subscribe(t, b, from)
	fast := subscribe(t, b, from)

	got := make([]store.Event, 0, 10)
	for i := range 10 {
		mustPut(t, db, widget, "a", i)
		got = append(got, receive(t, fast, 1)...)
	}
	equal(t, got, committed(t, db, from))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		_, err := slow.Next(ctx)
		if errors.Is(err, broker.ErrFellBehind) {
			return
		}
		if err != nil {
			t.Fatal("expected ErrFellBehind, got", err)
		}
	}
}
