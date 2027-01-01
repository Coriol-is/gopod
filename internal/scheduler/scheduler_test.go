package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Coriol-is/gopod/internal/queue"
	"github.com/Coriol-is/gopod/internal/store"
)

func TestComputeNextRunCron(t *testing.T) {
	now := time.Now().UnixMilli()
	task := store.TaskRecord{ScheduleType: "cron", ScheduleValue: "* * * * *"} // every minute

	next, status := computeNextRun(task, now)
	if status != "active" {
		t.Errorf("status = %q, want active", status)
	}
	if next <= now {
		t.Errorf("next_run %d should be > now %d", next, now)
	}
	// "every minute" cron — next should be within 60s of now.
	if next-now > 61_000 {
		t.Errorf("next_run %d is more than 61s after now %d", next, now)
	}
}

func TestComputeNextRunInterval(t *testing.T) {
	now := int64(1000000)
	task := store.TaskRecord{ScheduleType: "interval", ScheduleValue: "1h"}

	next, status := computeNextRun(task, now)
	if status != "active" {
		t.Errorf("status = %q", status)
	}
	expected := now + time.Hour.Milliseconds()
	if next != expected {
		t.Errorf("next = %d, want %d", next, expected)
	}
}

func TestComputeNextRunOnce(t *testing.T) {
	task := store.TaskRecord{ScheduleType: "once"}
	next, status := computeNextRun(task, 1000)
	if status != "done" || next != 0 {
		t.Errorf("once: next=%d status=%q, want 0/done", next, status)
	}
}

func TestValidateCron(t *testing.T) {
	if err := ValidateCron("0 9 * * *"); err != nil {
		t.Errorf("valid cron rejected: %v", err)
	}
	if err := ValidateCron("not a cron"); err == nil {
		t.Error("invalid cron accepted")
	}
}

func TestValidateInterval(t *testing.T) {
	if err := ValidateInterval("1h30m"); err != nil {
		t.Errorf("valid interval rejected: %v", err)
	}
	if err := ValidateInterval("banana"); err == nil {
		t.Error("invalid interval accepted")
	}
}

func TestTaskSourceIDRoundTrip(t *testing.T) {
	sid := taskSourceID("abc-123", 1700000000000)
	id, runAt, ok := parseTaskSourceID(sid)
	if !ok || id != "abc-123" || runAt != 1700000000000 {
		t.Errorf("parse(%q) = (%q, %d, %v)", sid, id, runAt, ok)
	}
	for _, bad := range []string{"garbage", ":1", "a:", "a:x"} {
		if _, _, ok := parseTaskSourceID(bad); ok {
			t.Errorf("%q parsed as ok", bad)
		}
	}
	if id, runAt, ok := parseTaskSourceID("a:b:5"); !ok || id != "a:b" || runAt != 5 {
		t.Errorf("a:b:5 = (%q, %d, %v)", id, runAt, ok)
	}
}

func newSchedulerTestStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "s.sqlite"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterChat(context.Background(), store.RegisteredChat{JID: "tg:1", Folder: "owner", IsOwner: true, AddedAt: 1}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// storeAdapter is a minimal queue.TurnStore over *store.Store for
// tests. cmd/gopod has the production copy.
type storeAdapter struct{ s *store.Store }

func (a storeAdapter) InsertTurn(ctx context.Context, it queue.Item) (int64, bool, error) {
	return a.s.InsertTurn(ctx, store.Turn{
		Source: it.Source, SourceID: it.SourceID, ChatFolder: it.Folder, ChatID: it.ChatID,
		TGMessageID: int64(it.MessageID), IsOwner: it.IsOwner, IsVoice: it.IsVoice,
		Text: it.Text, FilePath: it.FilePath,
	})
}
func (a storeAdapter) MarkRunning(ctx context.Context, id int64) error {
	return a.s.MarkTurnRunning(ctx, id)
}
func (a storeAdapter) MarkFinished(ctx context.Context, id int64, status, e string) error {
	return a.s.MarkTurnFinished(ctx, id, status, e)
}
func (a storeAdapter) LoadUnfinished(ctx context.Context) ([]queue.Item, error) { return nil, nil }

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestRunTaskLogsRunningThenFinishes(t *testing.T) {
	st := newSchedulerTestStore(t)
	ctx := context.Background()
	const slot = int64(1)
	taskID, err := st.CreateTask(ctx, store.TaskRecord{ChatFolder: "owner", ChatJID: "tg:1", Prompt: "do it", ScheduleType: "once", ScheduleValue: "2020-01-01T00:00:00Z", NextRun: slot})
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	finished := make(chan struct{})
	handler := func(ctx context.Context, items []queue.Item) error { <-release; return nil }
	q := queue.New(ctx, handler, 1, storeAdapter{st}, discardLogger())
	t.Cleanup(q.Close)
	s := New(st, q, discardLogger())
	q.OnDone(func(it queue.Item, err error) { close(finished) })

	task, _ := st.GetTask(ctx, taskID)
	s.runTask(ctx, task, 5000)

	run, err := st.GetTaskRun(ctx, taskID, slot)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "running" || run.TurnID == 0 {
		t.Errorf("before finish: run = %+v, want running with turn_id", run)
	}

	close(release)
	<-finished // scheduler's hook was registered first, so the row is final
	run, err = st.GetTaskRun(ctx, taskID, slot)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "success" {
		t.Errorf("after finish: run = %+v, want success", run)
	}
	turn, _ := st.GetTurn(ctx, run.TurnID)
	if turn.Source != "task" || turn.Status != store.TurnDone || turn.ChatID != 0 {
		t.Errorf("turn = %+v", turn)
	}
}

func TestRunTaskDupSlotRunsOnce(t *testing.T) {
	st := newSchedulerTestStore(t)
	ctx := context.Background()
	const slot = int64(1)
	taskID, _ := st.CreateTask(ctx, store.TaskRecord{ChatFolder: "owner", ChatJID: "tg:1", Prompt: "p", ScheduleType: "once", ScheduleValue: "2020-01-01T00:00:00Z", NextRun: slot})
	task, _ := st.GetTask(ctx, taskID)
	release := make(chan struct{})
	finished := make(chan struct{}, 2)
	var calls atomic.Int32
	handler := func(ctx context.Context, items []queue.Item) error {
		calls.Add(1)
		<-release
		return nil
	}
	q := queue.New(ctx, handler, 1, storeAdapter{st}, discardLogger())
	t.Cleanup(q.Close)
	s := New(st, q, discardLogger())
	q.OnDone(func(it queue.Item, err error) { finished <- struct{}{} })

	s.runTask(ctx, task, 5000)
	first, err := st.GetTaskRun(ctx, taskID, slot)
	if err != nil {
		t.Fatal(err)
	}
	// Same slot again with a later poll time, as after a crash between
	// Enqueue and UpdateTaskStatus: the stale pre-crash record is re-run.
	s.runTask(ctx, task, 65000)

	again, err := st.GetTaskRun(ctx, taskID, slot)
	if err != nil {
		t.Fatal(err)
	}
	if again.TurnID != first.TurnID || again.Status != "running" {
		t.Errorf("dup disturbed the row: first %+v, after %+v", first, again)
	}
	if got, _ := st.GetTask(ctx, taskID); got.Status != "done" {
		t.Errorf("task status = %q after dup, want done (advanced)", got.Status)
	}

	close(release)
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("turn never finished")
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("handler calls = %d, want 1", n)
	}
	final, err := st.GetTaskRun(ctx, taskID, slot)
	if err != nil {
		t.Fatal(err)
	}
	if final.TurnID == 0 || final.Status != "success" {
		t.Errorf("final row = %+v, want success with turn_id", final)
	}
}

// failingInsertStore is a queue.TurnStore whose InsertTurn always
// fails, so Enqueue returns (0, false).
type failingInsertStore struct{ storeAdapter }

func (failingInsertStore) InsertTurn(context.Context, queue.Item) (int64, bool, error) {
	return 0, false, errors.New("disk full")
}

func TestRunTaskEnqueueFailureFinalizesLogRow(t *testing.T) {
	st := newSchedulerTestStore(t)
	ctx := context.Background()
	const slot = int64(1)
	taskID, err := st.CreateTask(ctx, store.TaskRecord{ChatFolder: "owner", ChatJID: "tg:1", Prompt: "p", ScheduleType: "once", ScheduleValue: "2020-01-01T00:00:00Z", NextRun: slot})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	handler := func(ctx context.Context, items []queue.Item) error { calls.Add(1); return nil }
	q := queue.New(ctx, handler, 1, failingInsertStore{storeAdapter{st}}, discardLogger())
	t.Cleanup(q.Close)
	s := New(st, q, discardLogger())

	task, _ := st.GetTask(ctx, taskID)
	s.runTask(ctx, task, 5000)

	run, err := st.GetTaskRun(ctx, taskID, slot)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "error" || run.Error != "enqueue failed" || run.TurnID != 0 {
		t.Errorf("run = %+v, want error/enqueue failed with no turn", run)
	}
	if got, _ := st.GetTask(ctx, taskID); got.Status != "done" {
		t.Errorf("task status = %q, want done (slot advanced)", got.Status)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("handler calls = %d, want 0", n)
	}
}

func TestStaleTaskSnapshotCannotRevivePausedOrUpdatedTask(t *testing.T) {
	for _, mode := range []string{"paused", "cancelled", "deleted", "updated"} {
		t.Run(mode, func(t *testing.T) {
			st := openTestStore(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			now := time.Now().UnixMilli()
			task := store.TaskRecord{ID: "snapshot", ChatFolder: "alice", Prompt: "old prompt", ScheduleType: "interval", ScheduleValue: "1h", NextRun: now - 1, Status: "active"}
			if _, err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "paused":
				st.UpdateTaskStatus(ctx, task.ID, "paused", 0, 0)
			case "cancelled":
				st.UpdateTaskStatus(ctx, task.ID, "done", 0, 0)
			case "deleted":
				st.DeleteTask(ctx, task.ID)
			case "updated":
				updated := task
				updated.Prompt = "new prompt"
				updated.NextRun = now + time.Hour.Milliseconds()
				st.UpdateTaskDefinition(ctx, updated)
			}
			var runs atomic.Int32
			q := queue.New(ctx, func(context.Context, []queue.Item) error { runs.Add(1); return nil }, 1, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			defer q.Close()
			s := New(st, q, slog.New(slog.NewTextHandler(io.Discard, nil)))
			s.runTask(ctx, task, now)
			if runs.Load() != 0 || q.Pending() != 0 || q.ActiveChats() != 0 {
				t.Fatal("stale snapshot dispatched")
			}
			current, err := st.GetTask(ctx, task.ID)
			if mode == "deleted" {
				if !errors.Is(err, store.ErrTaskNotFound) {
					t.Fatal("deleted task reappeared")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode == "paused" && current.Status != "paused" || mode == "cancelled" && current.Status != "done" || mode == "updated" && (current.Prompt != "new prompt" || current.NextRun <= now) {
				t.Fatalf("stale snapshot overwrote mutation: %+v", current)
			}
		})
	}
}

// refusedError mimics a run the runner refused: failed, and never replayed.
type refusedError struct{}

func (refusedError) Error() string  { return "execution refused" }
func (refusedError) NoReplay() bool { return true }

// Tasks due at the same minute wait behind a running turn together. Each must
// reach the agent and record its own outcome: like the production handler, this
// one runs only the last item of a batch.
func TestTasksDueTogetherEachRunAndRecordTheirOwnOutcome(t *testing.T) {
	st := newSchedulerTestStore(t)
	ctx := context.Background()
	const slot = int64(1)
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{}, 4)
	var mu sync.Mutex
	ran := map[string]int{}
	handler := func(_ context.Context, items []queue.Item) error {
		text := items[len(items)-1].Text
		if text == "busy" {
			close(started)
			<-release
			return nil
		}
		mu.Lock()
		ran[text]++
		mu.Unlock()
		if text == "refused" {
			return refusedError{}
		}
		return nil
	}
	q := queue.New(ctx, handler, 1, storeAdapter{st}, discardLogger())
	t.Cleanup(q.Close)
	s := New(st, q, discardLogger())
	q.OnDone(func(queue.Item, error) { finished <- struct{}{} })

	q.Enqueue(ctx, queue.Item{Source: "telegram", SourceID: "1:1", ChatID: 1, Folder: "owner", Text: "busy"})
	<-started
	ids := map[string]string{}
	for _, prompt := range []string{"first", "refused", "last"} {
		id, err := st.CreateTask(ctx, store.TaskRecord{ChatFolder: "owner", ChatJID: "tg:1", Prompt: prompt, ScheduleType: "once", ScheduleValue: "2020-01-01T00:00:00Z", NextRun: slot})
		if err != nil {
			t.Fatal(err)
		}
		ids[prompt] = id
		task, err := st.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		s.runTask(ctx, task, 5000)
	}
	close(release)
	for range 4 {
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("a turn never finished")
		}
	}

	for prompt, want := range map[string]struct{ run, turn, err string }{
		"first":   {"success", store.TurnDone, ""},
		"refused": {"error", store.TurnFailed, "execution refused"},
		"last":    {"success", store.TurnDone, ""},
	} {
		mu.Lock()
		n := ran[prompt]
		mu.Unlock()
		if n != 1 {
			t.Errorf("task %q ran %d times, want 1", prompt, n)
		}
		run, err := st.GetTaskRun(ctx, ids[prompt], slot)
		if err != nil {
			t.Fatal(err)
		}
		turn, err := st.GetTurn(ctx, run.TurnID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status != want.run || run.Error != want.err || turn.Status != want.turn {
			t.Errorf("task %q: run %q error %q turn %q, want %+v", prompt, run.Status, run.Error, turn.Status, want)
		}
	}
}

// Slots of one recurring task must not pile up behind a slow run: while a run of
// the task is unfinished, later slots are recorded as skipped and the schedule
// advances. Once the run ends the task runs again.
func TestRecurringTaskSkipsSlotsWhileItsRunIsUnfinished(t *testing.T) {
	st := newSchedulerTestStore(t)
	ctx := context.Background()
	id, err := st.CreateTask(ctx, store.TaskRecord{ChatFolder: "owner", ChatJID: "tg:1", Prompt: "p", ScheduleType: "interval", ScheduleValue: "1m", NextRun: 1})
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.CreateTask(ctx, store.TaskRecord{ChatFolder: "owner", ChatJID: "tg:1", Prompt: "other", ScheduleType: "interval", ScheduleValue: "1m", NextRun: 1})
	if err != nil {
		t.Fatal(err)
	}
	release, finished := make(chan struct{}), make(chan struct{}, 8)
	var calls atomic.Int32
	handler := func(context.Context, []queue.Item) error { calls.Add(1); <-release; return nil }
	q := queue.New(ctx, handler, 1, storeAdapter{st}, discardLogger())
	t.Cleanup(q.Close)
	s := New(st, q, discardLogger())
	q.OnDone(func(queue.Item, error) { finished <- struct{}{} })

	fire := func(id string, now int64) store.TaskRunLog {
		t.Helper()
		task, err := st.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		s.runTask(ctx, task, now)
		run, err := st.GetTaskRun(ctx, id, task.NextRun)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	first := fire(id, 5_000)
	if first.Status != "running" || first.TurnID == 0 {
		t.Fatalf("first slot = %+v, want running", first)
	}
	for _, now := range []int64{70_000, 140_000} {
		if run := fire(id, now); run.Status != "skipped" || run.TurnID != 0 || run.Error == "" {
			t.Errorf("slot at %d = %+v, want skipped with a reason and no turn", now, run)
		}
	}
	task, _ := st.GetTask(ctx, id)
	if task.Status != "active" || task.NextRun != 200_000 || task.LastRun != 5_000 {
		t.Errorf("task = %+v, want active, next_run advanced, last_run of the real run", task)
	}
	if run := fire(other, 140_000); run.Status != "running" {
		t.Errorf("another task = %+v, want queued", run)
	}
	close(release)
	for range 2 {
		<-finished
	}
	if run := fire(id, 210_000); run.TurnID == 0 {
		t.Errorf("slot after the run ended = %+v, want a turn", run)
	}
	<-finished
	if n := calls.Load(); n != 3 {
		t.Errorf("agent ran %d times, want 3", n)
	}
}

// A worker that exhausts its retries retires and leaves later items pending
// until the chat is woken. Skipping a slot must wake it: otherwise the pending
// run stays unfinished and every later slot is skipped for good.
func TestSkippedSlotWakesAStrandedRun(t *testing.T) {
	st := newSchedulerTestStore(t)
	ctx := context.Background()
	id, err := st.CreateTask(ctx, store.TaskRecord{ChatFolder: "owner", ChatJID: "tg:1", Prompt: "p", ScheduleType: "interval", ScheduleValue: "1m", NextRun: 1})
	if err != nil {
		t.Fatal(err)
	}
	started, release, taskRan := make(chan struct{}), make(chan struct{}), make(chan struct{}, 4)
	var once sync.Once
	handler := func(_ context.Context, items []queue.Item) error {
		if items[0].Source == "task" {
			taskRan <- struct{}{}
			return nil
		}
		once.Do(func() { close(started) })
		<-release
		return errors.New("reply undelivered")
	}
	q := queue.New(ctx, handler, 1, storeAdapter{st}, discardLogger())
	q.BackoffFunc = func(int) time.Duration { return 0 }
	t.Cleanup(q.Close)
	s := New(st, q, discardLogger())
	runSlot := func(now int64) {
		t.Helper()
		task, err := st.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		s.runTask(ctx, task, now)
	}

	q.Enqueue(ctx, queue.Item{Source: "telegram", SourceID: "1:1", ChatID: 1, Folder: "owner", Text: "u"})
	<-started
	runSlot(5_000) // queued behind the user turn
	close(release) // the user turn exhausts its retries and the worker retires
	deadline := time.Now().Add(5 * time.Second)
	for q.ActiveChats() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("worker never retired")
		}
		time.Sleep(time.Millisecond)
	}
	if n := q.Pending(); n != 1 {
		t.Fatalf("pending = %d, want the stranded task run", n)
	}

	runSlot(70_000)
	select {
	case <-taskRan:
	case <-time.After(2 * time.Second):
		t.Fatal("the skipped slot left the pending run stranded")
	}
}

// A crash between recording a skip and advancing the schedule re-fires the
// slot. It must not add a second row.
func TestRefiredSkippedSlotIsRecordedOnce(t *testing.T) {
	st := newSchedulerTestStore(t)
	ctx := context.Background()
	id, err := st.CreateTask(ctx, store.TaskRecord{ChatFolder: "owner", ChatJID: "tg:1", Prompt: "p", ScheduleType: "interval", ScheduleValue: "1m", NextRun: 1})
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	q := queue.New(ctx, func(context.Context, []queue.Item) error { <-release; return nil }, 1, storeAdapter{st}, discardLogger())
	t.Cleanup(q.Close)
	t.Cleanup(func() { close(release) })
	s := New(st, q, discardLogger())
	task, _ := st.GetTask(ctx, id)
	s.runTask(ctx, task, 5_000)
	task, _ = st.GetTask(ctx, id)
	for range 2 {
		s.runTask(ctx, task, 70_000)
		if err := st.UpdateTaskStatus(ctx, id, "active", task.NextRun, task.LastRun); err != nil { // as if never advanced
			t.Fatal(err)
		}
	}
	var counts int
	err = st.DB().QueryRowContext(ctx, `SELECT count(*) FROM task_run_logs WHERE task_id=? AND run_at=?`, id, task.NextRun).Scan(&counts)
	if err != nil || counts != 1 {
		t.Errorf("rows for the slot = %d (%v), want 1", counts, err)
	}
}

type flakyFinishAdapter struct {
	storeAdapter
	failing *atomic.Bool
}

func (a flakyFinishAdapter) MarkFinished(ctx context.Context, id int64, status, e string) error {
	if a.failing.Load() {
		return errors.New("disk I/O error")
	}
	return a.storeAdapter.MarkFinished(ctx, id, status, e)
}

// One failed write of a turn's outcome must not skip its task until the
// controller restarts.
func TestTaskRunsAgainAfterItsOutcomeFailedToPersist(t *testing.T) {
	st := newSchedulerTestStore(t)
	ctx := context.Background()
	id, err := st.CreateTask(ctx, store.TaskRecord{ChatFolder: "owner", ChatJID: "tg:1", Prompt: "p", ScheduleType: "interval", ScheduleValue: "1ms", NextRun: 1})
	if err != nil {
		t.Fatal(err)
	}
	var failing atomic.Bool
	failing.Store(true)
	q := queue.New(ctx, func(context.Context, []queue.Item) error { return nil }, 1, flakyFinishAdapter{storeAdapter{st}, &failing}, discardLogger())
	t.Cleanup(q.Close)
	s := New(st, q, discardLogger())
	finished := make(chan queue.Item, 4)
	q.OnDone(func(it queue.Item, _ error) { finished <- it })

	s.poll(ctx)
	first := <-finished
	failing.Store(false)
	time.Sleep(5 * time.Millisecond) // the next slot becomes due
	s.poll(ctx)
	select {
	case second := <-finished:
		if second.ID == first.ID {
			t.Errorf("turn %d ran twice", first.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("task %s was skipped although its run had ended", id)
	}
	if turn, err := st.GetTurn(ctx, first.ID); err != nil || turn.Status != store.TurnDone {
		t.Errorf("first turn = %+v, %v, want done", turn, err)
	}
}

// A run the queue stopped without executing is an error, not a success.
func TestStoppedTaskRunIsRecordedAsError(t *testing.T) {
	st := newSchedulerTestStore(t)
	ctx := context.Background()
	id, err := st.CreateTask(ctx, store.TaskRecord{ChatFolder: "owner", ChatJID: "tg:1", Prompt: "p", ScheduleType: "once", NextRun: 1})
	if err != nil {
		t.Fatal(err)
	}
	q := queue.New(ctx, func(context.Context, []queue.Item) error {
		return fmt.Errorf("%w: superseded context epoch", queue.ErrStopped)
	}, 1, storeAdapter{st}, discardLogger())
	t.Cleanup(q.Close)
	s := New(st, q, discardLogger())
	finished := make(chan struct{}, 1)
	q.OnDone(func(queue.Item, error) { finished <- struct{}{} })
	s.poll(ctx)
	<-finished
	run, err := st.GetTaskRun(ctx, id, 1)
	if err != nil || run.Status != "error" || !strings.Contains(run.Error, "superseded context epoch") {
		t.Errorf("run = %+v, %v, want error with the reason", run, err)
	}
}
