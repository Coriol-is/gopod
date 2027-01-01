// Package queue implements gopod's per-chat serialization and global
// concurrency cap for agent runs.
//
// The design mirrors NanoClaw's `src/group-queue.ts`. Key properties:
//
//   - **Per-chat serialization.** At most one agent run is in flight per
//     chat. Messages that arrive while the agent is busy are queued; when
//     the current run finishes, a new run starts for any pending messages
//     (coalesced into one turn, not one-per-message).
//   - **Global concurrency cap.** At most N chats can have a concurrent
//     agent run. The cap is enforced by a buffered channel acting as a
//     counting semaphore. Chats that exceed the cap wait until a slot
//     frees up.
//   - **Exponential backoff.** On failure the chat backs off before
//     retrying (5s → 10s → 20s → 40s → 80s, max 5 retries). Success
//     resets the retry counter.
//   - **Durability.** With a TurnStore, every item is a `turns` row before it is dispatched and is marked running/done/failed/stopped/interrupted around the handler call. Nil store = memory only.
//
// The queue is transport-agnostic: it takes a [Handler] callback that
// does the actual agent call + Telegram reply. The telegram package
// wires the callback at construction time.
package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"
)

// Item is one enqueued message waiting for an agent turn.
type Item struct {
	cancellationError error
	// Durability fields. Zero when the queue has no TurnStore.
	ID       int64  // turns.id
	Source   string // "telegram" | "task"
	SourceID string // "<tg_chat_id>:<tg_message_id>" | "<task_id>:<next_run>"
	// RecoveryHold keeps unfinished work visible but forbids native execution.
	RecoveryHold     string
	Resumed          bool // set by Recover: this turn was running/interrupted when gopod died
	Attempts         int  // from the row, for the crash-loop cap
	PlaceholderMsgID int  // streaming placeholder recorded by a previous attempt
	ReplyMsgID       int  // final reply recorded by a previous attempt

	ChatID    int64  // Telegram chat ID (for the reply callback), 0 for tasks
	MessageID int    // Telegram message ID (for reply threading + reactions)
	ThreadID  int    // Telegram private-chat topic (message_thread_id), 0 = main chat; ordering is still per Folder
	Folder    string // registered chat folder
	IsOwner   bool
	Text      string // the user's message text
	FilePath  string // container-side path to an uploaded file (photo/doc), empty if text-only
	IsVoice   bool   // true if the original message was a voice message

	// Managed task attempt links (CP-004). All empty for interactive and legacy
	// task items. A non-empty AttemptID makes the item a singleton batch that is
	// dispatched from the task ledger and never replayed once it may have started.
	RunID       string
	AttemptID   string
	SessionKind string
}

// Turn statuses written through TurnStore. Mirror store.Turn* so the
// queue does not import store.
const (
	StatusDone        = "done"
	StatusFailed      = "failed"
	StatusInterrupted = "interrupted"
	// StatusStopped is terminal: the user stopped the turn. Never replayed.
	StatusStopped = "stopped"
)

// ErrStopped is returned by a Handler (possibly wrapped) when the user
// stopped the turn. The queue marks the batch StatusStopped, does not
// retry it, and reports a nil error to OnDone hooks: the user got the
// partial reply they asked for. A scheduled task has no such user, so its
// hooks and turn row get the error.
var ErrStopped = errors.New("queue: turn stopped by user")

// MaxAttempts is how many times a turn may be started (across process
// restarts) before Recover declares it a crash loop.
const MaxAttempts = 3

// TurnStore persists turns. Declared here, at the consumer, so the
// store package stays free of queue imports; cmd/gopod adapts
// *store.Store to it.
type TurnStore interface {
	InsertTurn(ctx context.Context, it Item) (id int64, dup bool, err error)
	MarkRunning(ctx context.Context, id int64) error
	MarkFinished(ctx context.Context, id int64, status, errText string) error
	// LoadUnfinished returns every pending, running or interrupted turn,
	// never a terminal one (done, failed, stopped).
	// Rows MUST be in ascending id order: Recover schedules them in the
	// order returned and does not re-sort, so this is what preserves
	// per-chat arrival order across a restart.
	LoadUnfinished(ctx context.Context) ([]Item, error)
}

// BatchStarter is implemented by durable stores that can atomically start all
// members and return authoritative attempt numbers. A failure must leave the
// entire batch unchanged. Managed tasks use their separate reservation ledger.
type BatchStarter interface {
	StartBatch(ctx context.Context, items []Item) ([]int, error)
}

// Handler is the callback the queue invokes for each agent turn.
// It receives the item(s) pending for a chat and is responsible for
// running the agent, sending the Telegram reply, and returning any
// error. The queue uses the error to decide whether to retry with
// backoff.
//
// items always has at least one element. When multiple messages
// arrived while the agent was busy, items contains all of them in
// arrival order — the handler can choose to pass only the last one
// to claude (cheapest) or to format a multi-message prompt.
type Handler func(ctx context.Context, items []Item) error

// Queue is gopod's agent-run scheduler.
type Queue struct {
	conversationBlocks     map[conversationKey]uint64
	conversationGeneration uint64
	enqueueing             map[conversationKey]int
	handler                Handler
	maxConc                int
	sem                    chan struct{} // buffered channel, size = maxConc
	log                    *slog.Logger
	maxRetries             int
	store                  TurnStore // nil = memory only

	// BackoffFunc computes the wait duration for a given retry count.
	// Defaults to the exponential backoffDuration. Tests override this
	// to avoid real sleeps.
	BackoffFunc func(retry int) time.Duration

	ctx    context.Context // workers derive from this; cancelled by Close
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu        sync.Mutex
	chats     map[string]*chatState // keyed by folder
	onDone    []func(Item, error)
	closed    bool // set by Close; schedule refuses new work afterwards
	draining  bool
	forcing   bool
	running   map[string]*activeBatch
	drainWake chan struct{}
	unsaved   map[int64]turnOutcome // terminal statuses not yet persisted, by turn id

	// Managed task dispatch state (managed.go); all nil/zero without SetManaged.
	managed   *ManagedRuntime
	onManaged []func(Item, ManagedOutcome)
	known     map[int64]struct{}   // managed turns live in this process
	holds     map[string]holdState // attempt id -> held capacity
	now       func() time.Time
}

// turnOutcome is a terminal status and its error text.
type turnOutcome struct{ status, errText string }

type chatState struct {
	pending          []Item
	active           bool
	retries          int
	resumeAfterDrain bool
	ordinaryHold     string // boot/publication reconciliation; no native capacity
	held             int    // ordinary reconciliation plus managed capacity holds
}

// DefaultMaxConcurrent is the default global cap on simultaneous
// agent runs across all chats.
const DefaultMaxConcurrent = 3

// DefaultMaxRetries is how many times the queue retries a failing
// chat before dropping the pending items.
const DefaultMaxRetries = 5

// New creates a Queue. Workers derive their context from ctx (the app
// context), so cancelling it interrupts in-flight turns; see Close.
// maxConcurrent ≤ 0 defaults to DefaultMaxConcurrent. handler must not
// be nil. store may be nil (memory-only, dev mode).
func New(ctx context.Context, handler Handler, maxConcurrent int, store TurnStore, log *slog.Logger) *Queue {
	if maxConcurrent <= 0 {
		maxConcurrent = DefaultMaxConcurrent
	}
	if log == nil {
		log = slog.Default()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	wctx, cancel := context.WithCancel(ctx)
	return &Queue{
		handler:     handler,
		maxConc:     maxConcurrent,
		sem:         make(chan struct{}, maxConcurrent),
		log:         log,
		maxRetries:  DefaultMaxRetries,
		store:       store,
		BackoffFunc: backoffDuration,
		ctx:         wctx,
		cancel:      cancel,
		chats:       make(map[string]*chatState),
		now:         time.Now,
	}
}

// OnDone registers a hook called after a turn reaches a terminal
// status (done, failed, stopped, interrupted) or is rejected by Recover as a
// crash loop. Hooks run synchronously in the worker goroutine, in
// registration order. err is the last handler error, nil on success.
func (q *Queue) OnDone(fn func(Item, error)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.onDone = append(q.onDone, fn)
}

// Close cancels every worker's context and waits for them to exit.
// In-flight turns are marked interrupted. Safe to call once.
func (q *Queue) Close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.cancel()
	q.wg.Wait()
}

// Enqueue persists the item (when a TurnStore is configured) and
// schedules it for the chat. Returns the turn id and whether the item
// was a duplicate of an existing turn (same Source+SourceID), in which
// case nothing was scheduled. Without a store both are zero.
//
// If the chat has no active worker, one is started (subject to the
// global concurrency cap). If the chat already has an active worker,
// the item is appended to the pending queue.
//
// Enqueue never blocks on the global cap. The worker runs on the
// queue's own context (derived from the ctx passed to New), NOT the
// caller's ctx, which for Telegram is request-scoped and cancelled
// when the handler returns.
func (q *Queue) Enqueue(ctx context.Context, item Item) (int64, bool) {
	q.mu.Lock()
	key := conversationKey{item.Folder, item.ThreadID}
	if q.closed || q.conversationBlockedLocked(item.Folder, item.ThreadID) {
		q.mu.Unlock()
		return 0, false
	}
	if q.enqueueing == nil {
		q.enqueueing = make(map[conversationKey]int)
	}
	q.enqueueing[key]++
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		q.enqueueing[key]--
		if q.enqueueing[key] == 0 {
			delete(q.enqueueing, key)
		}
		q.signalDrainLocked()
		q.mu.Unlock()
	}()
	if q.store != nil {
		id, dup, err := q.store.InsertTurn(ctx, item)
		if err != nil {
			q.log.Error("queue: persist turn failed, dropping",
				slog.String("folder", item.Folder),
				slog.String("source", item.Source),
				slog.String("source_id", item.SourceID),
				slog.Any("err", err))
			return 0, false
		}
		if dup {
			q.log.Debug("queue: duplicate turn ignored",
				slog.String("source", item.Source),
				slog.String("source_id", item.SourceID))
			return 0, true
		}
		item.ID = id
	}
	q.schedule(item)
	return item.ID, false
}

// schedule appends item to its chat's pending list and starts a worker
// if none is active. Shared by Enqueue and Recover. Returns false when
// the queue is closed and the item was not accepted.
func (q *Queue) schedule(item Item) bool {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		q.log.Debug("queue closed, turn left pending for recovery",
			slog.String("folder", item.Folder),
			slog.Int64("turn", item.ID))
		return false
	}
	cs, ok := q.chats[item.Folder]
	if !ok {
		cs = &chatState{}
		q.chats[item.Folder] = cs
	}
	cs.pending = append(cs.pending, item)
	if cs.active || cs.held > 0 || q.draining {
		q.mu.Unlock()
		return true // worker already running, it will drain pending
	}
	cs.active = true
	// Add under the same lock hold as the closed check so Close wg.Wait
	// cannot see a zero counter before this worker is counted.
	q.wg.Add(1)
	q.mu.Unlock()

	go func() {
		defer q.wg.Done()
		q.worker(q.ctx, item.Folder)
	}()
	return true
}

// ErrHoldsUnknown is returned by Recover when held task capacity could not be
// rebuilt from the ledger. Nothing was scheduled; the caller should refuse to
// start serving rather than risk work beside a possibly running attempt.
var ErrHoldsUnknown = errors.New("queue: held task reservations could not be rebuilt")

// ErrCrashLoop is passed to OnDone hooks for a turn that Recover
// refused to replay because it already reached MaxAttempts.
var ErrCrashLoop = errors.New("queue: turn exceeded max attempts across restarts")

// Recover loads every unfinished turn from the store and schedules it.
// Rows that were running or interrupted when the previous process died
// are re-enqueued with Resumed=true so the handler can tell the agent
// its last turn was cut off. Rows that already reached MaxAttempts are
// marked failed and reported through OnDone instead of being replayed.
//
// Call once at boot, after producers and hooks are wired and before
// Telegram starts polling. Returns the number of turns scheduled.
func (q *Queue) Recover(ctx context.Context) (int, error) {
	if q.store == nil {
		return 0, nil
	}
	items, err := q.store.LoadUnfinished(ctx)
	if err != nil {
		// A failed turn load must not skip the hold rebuild: with managed dispatch
		// configured, still block namespaces with possibly running attempts.
		if q.runtime() != nil {
			if herr := q.reconstructHolds(ctx); herr != nil {
				return 0, fmt.Errorf("%w: %v (turn load: %v)", ErrHoldsUnknown, herr, err)
			}
		}
		return 0, fmt.Errorf("queue: load unfinished turns: %w", err)
	}
	// Managed attempts are classified by the ledger and held capacity is rebuilt
	// before anything is scheduled. Without managed rows this is a no-op.
	runManaged, err := q.recoverManagedItems(ctx, items)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrHoldsUnknown, err)
	}
	// Install all result holds before starting any worker, including older rows
	// in the same folder. This prevents fresh ingress from overtaking a freeze.
	for _, it := range items {
		if !it.Managed() && it.RecoveryHold != "" {
			q.holdOrdinary(it.Folder, it.RecoveryHold, nil)
		}
	}
	n := 0
	for _, it := range items {
		if it.Managed() {
			if runManaged[it.ID] {
				if q.schedule(it) {
					n++
				} else {
					q.forget(it.ID)
				}
			}
			continue
		}
		if it.RecoveryHold != "" {
			q.schedule(it) // retained in Pending and durable idle diagnostics
			continue
		}
		if it.Attempts >= MaxAttempts {
			q.log.Error("queue: turn exceeded max attempts, giving up",
				slog.Int64("turn", it.ID),
				slog.String("folder", it.Folder),
				slog.Int("attempts", it.Attempts))
			q.finish([]Item{it}, StatusFailed, ErrCrashLoop)
			continue
		}
		it.Resumed = it.Attempts > 0 // running/interrupted rows were started at least once
		q.log.Info("queue: recovering turn",
			slog.Int64("turn", it.ID),
			slog.String("folder", it.Folder),
			slog.Bool("resumed", it.Resumed))
		if q.schedule(it) {
			n++
		}
	}
	return n, nil
}

// Pending returns the number of items waiting across all chats. For
// diagnostics / future /stats command.
func (q *Queue) Pending() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, cs := range q.chats {
		n += len(cs.pending)
	}
	return n
}

// ActiveChats returns the number of chats that currently have a
// worker running.
func (q *Queue) ActiveChats() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, cs := range q.chats {
		if cs.active {
			n++
		}
	}
	return n
}

func (q *Queue) worker(ctx context.Context, folder string) {
	// Acquire semaphore slot (blocks if cap reached).
	select {
	case q.sem <- struct{}{}:
	case <-ctx.Done():
		q.deactivate(folder)
		return
	}
	keepSlot := false // a managed hold takes over the slot (managed.go)
	defer func() {
		if !keepSlot {
			<-q.sem
		}
	}()

workLoop:
	for {
		// select picks randomly when both cases are ready, so re-check.
		if ctx.Err() != nil {
			q.deactivate(folder)
			return
		}
		if q.folderHeld(folder) {
			q.deactivate(folder) // unknown managed execution holds this folder
			return
		}
		q.endBatch(folder)
		items, runCtx := q.beginBatch(ctx, folder)
		if len(items) == 0 {
			// beginBatch already retired us atomically with its idle read.
			return
		}
		if runCtx.Err() != nil && q.batchConversationCancelled(folder) {
			q.settleCancelledBatch(items, nil)
			continue workLoop
		}
		if runCtx.Err() != nil {
			q.finish(items, StatusStopped, ErrForcedRestart)
			q.deactivate(folder)
			return
		}
		if len(items) == 1 && items[0].Managed() {
			switch q.runManaged(runCtx, folder, items[0]) {
			case stepNext:
				continue
			case stepHold:
				keepSlot = true
			}
			q.deactivate(folder)
			return
		}

		q.log.Debug("queue: running agent turn",
			slog.String("folder", folder),
			slog.Int("items", len(items)))

		// Inner retry loop: retries the SAME items on failure.
		// New messages arriving during backoff append to pending
		// and get picked up in the NEXT outer-loop iteration.
		for {
			if q.batchConversationCancelled(folder) {
				q.settleCancelledBatch(items, nil)
				continue workLoop
			}
			if runCtx.Err() != nil {
				q.finish(items, StatusStopped, ErrForcedRestart)
				q.deactivate(folder)
				return
			}
			if err := q.awaitBatchStart(runCtx, items); err != nil {
				if q.batchConversationCancelled(folder) {
					q.settleCancelledBatch(items, nil)
					continue workLoop
				}
				var hold interface{ HoldBatch() bool }
				if errors.As(err, &hold) && hold.HoldBatch() {
					q.holdOrdinary(folder, "batch requires result/terminal reconciliation", items)
				}

				// No handler ran for this attempt. Keep durable rows as-is;
				// pending input is recoverable and started input follows the
				// existing execution-unknown reconciliation at startup.
				q.deactivate(folder)
				return
			}
			err := q.handler(runCtx, items)
			if q.batchConversationCancelled(folder) {
				q.settleCancelledBatch(items, err)
				continue workLoop
			}
			if q.batchForced(folder) {
				q.finish(items, StatusFailed, errors.New("execution_unknown: forced restart cancellation requested"))
				q.deactivate(folder)
				return
			}
			// A post-execution persistence failure must not turn into a model
			// retry, including when shutdown races with the commit error.
			var noReplay interface{ NoReplay() bool }
			if errors.As(err, &noReplay) && noReplay.NoReplay() {
				q.resetRetries(folder)
				q.finish(items, StatusFailed, err)
				break
			}
			if ctx.Err() != nil {
				// Shutdown, not a failure. Checked before err == nil
				// because a handler may swallow the cancellation and
				// return nil. Mark the batch interrupted so Recover
				// resumes it; a handler that already replied set
				// reply_msg_id, so the resumed turn short-circuits.
				if err == nil {
					err = ctx.Err()
				}
				q.log.Info("queue: turn interrupted by shutdown",
					slog.String("folder", folder))
				q.finish(items, StatusInterrupted, err)
				q.deactivate(folder)
				return
			}
			if err == nil {
				q.resetRetries(folder)
				q.finish(items, StatusDone, nil)
				break // success → drain more pending in outer loop
			}
			if errors.Is(err, ErrStopped) {
				q.resetRetries(folder)
				var reason error
				if items[0].Source == "task" {
					reason = err // no user asked for this stop: the run did not complete
				}
				q.finish(items, StatusStopped, reason)
				break // terminal, not a failure: no retry
			}

			if q.Draining() {
				q.finish(items, StatusFailed, err)
				q.deactivate(folder)
				return
			}
			retries := q.incrementRetries(folder)
			if retries > q.maxRetries {
				q.log.Error("queue: max retries exceeded, batch failed; remaining pending items kept",
					slog.String("folder", folder),
					slog.Int("retries", retries),
					slog.Any("err", err))
				q.finish(items, StatusFailed, err)
				q.deactivate(folder)
				return
			}
			backoff := q.BackoffFunc(retries)
			q.log.Warn("queue: agent run failed, backing off",
				slog.String("folder", folder),
				slog.Int("retry", retries),
				slog.Duration("backoff", backoff),
				slog.Any("err", err))
			select {
			case <-time.After(backoff):
				if q.Draining() {
					q.finish(items, StatusFailed, err)
					q.deactivate(folder)
					return
				}
				// retry same items
			case <-runCtx.Done():
				if q.batchConversationCancelled(folder) {
					q.settleCancelledBatch(items, nil)
					continue workLoop
				}
				if q.batchForced(folder) {
					q.finish(items, StatusFailed, errors.New("execution_unknown: forced restart cancellation requested"))
				} else {
					q.finish(items, StatusInterrupted, runCtx.Err())
				}
				q.deactivate(folder)
				return
			case <-ctx.Done():
				q.finish(items, StatusInterrupted, ctx.Err())
				q.deactivate(folder)
				return
			}
		}
	}
}

// awaitBatchStart retains the same batch while persistence is unavailable, so
// newer input cannot overtake it. Backoff is bounded; retries are pre-execution
// and do not report OnDone or consume model retry budget. Cancellation leaves
// durable rows for the existing startup/forced-restart reconciliation.
func (q *Queue) awaitBatchStart(ctx context.Context, items []Item) error {
	for retry := 1; ; retry++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := q.startBatch(ctx, items); err == nil {
			return nil
		} else {
			var hold interface{ HoldBatch() bool }
			if errors.As(err, &hold) && hold.HoldBatch() {
				return err
			}
			q.log.Warn("queue: waiting for durable batch start", slog.String("folder", items[0].Folder), slog.Any("err", err))
		}
		timer := time.NewTimer(q.BackoffFunc(retry))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

// startBatch must succeed before any ordinary handler can run. The production
// adapter commits all members in one transaction. The compatibility path for
// other stores still refuses execution on a failed write.
func (q *Queue) startBatch(ctx context.Context, items []Item) error {
	if q.store == nil {
		return nil
	}
	if st, ok := q.store.(BatchStarter); ok {
		attempts, err := st.StartBatch(ctx, append([]Item(nil), items...))
		if err != nil {
			return err
		}
		if len(attempts) != len(items) {
			return errors.New("queue: invalid committed attempt membership")
		}
		for i, n := range attempts {
			if n != items[i].Attempts+1 {
				return errors.New("queue: invalid committed attempt number")
			}
		}
		for i, n := range attempts {
			items[i].Attempts = n
		}
		return nil
	}
	for i := range items {
		if items[i].ID == 0 {
			continue
		}
		if err := q.store.MarkRunning(ctx, items[i].ID); err != nil {
			return err
		}
		items[i].Attempts++
	}
	return nil
}

// markRunning flips every item in the batch to running. Store errors
// are logged, not fatal: the turn still runs, and Recover may replay it
// once more than necessary, which the reply memo tolerates.
func (q *Queue) markRunning(ctx context.Context, items []Item) {
	if q.store == nil {
		return
	}
	for _, it := range items {
		if it.ID == 0 {
			continue
		}
		if err := q.store.MarkRunning(context.WithoutCancel(ctx), it.ID); err != nil {
			q.log.Error("queue: mark running", slog.Int64("turn", it.ID), slog.Any("err", err))
		}
	}
}

// finish marks every item in the batch with status and fires the
// OnDone hooks. Uses a context detached from cancellation so shutdown
// bookkeeping still reaches the store.
func (q *Queue) finish(items []Item, status string, err error) {
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	if q.store != nil {
		for _, it := range items {
			if it.ID == 0 {
				continue
			}
			if merr := q.store.MarkFinished(context.WithoutCancel(q.ctx), it.ID, status, errText); merr != nil {
				q.log.Error("queue: mark finished", slog.Int64("turn", it.ID), slog.Any("err", merr))
				q.mu.Lock()
				if q.unsaved == nil {
					q.unsaved = make(map[int64]turnOutcome)
				}
				q.unsaved[it.ID] = turnOutcome{status, errText}
				q.mu.Unlock()
			}
		}
	}
	q.mu.Lock()
	hooks := append([]func(Item, error){}, q.onDone...)
	q.mu.Unlock()
	for _, it := range items {
		for _, h := range hooks {
			h(it, err)
		}
	}
}

// SettleFinished retries the terminal statuses that finish could not persist.
// Until one lands, its row still reads as running, which would make the
// scheduler skip that task forever. It only writes: completion hooks already
// ran and the turn is never rerun. It does nothing while draining or closed;
// startup recovery settles whatever is left.
func (q *Queue) SettleFinished(ctx context.Context) {
	q.mu.Lock()
	if q.store == nil || q.closed || q.draining || len(q.unsaved) == 0 {
		q.mu.Unlock()
		return
	}
	retry := maps.Clone(q.unsaved)
	q.mu.Unlock()
	for id, out := range retry {
		if err := q.store.MarkFinished(ctx, id, out.status, out.errText); err != nil {
			q.log.Error("queue: mark finished, will retry", slog.Int64("turn", id), slog.Any("err", err))
			continue
		}
		q.mu.Lock()
		delete(q.unsaved, id)
		q.mu.Unlock()
		q.log.Info("queue: late turn outcome saved", slog.Int64("turn", id), slog.String("status", out.status))
	}
}

// Position reports where turn turnID of folder waits: n means n-th
// batch to run next (1 = runs as soon as the current batch, if any,
// ends), counted with drainPending's rule that a batch is one leading
// run of items sharing a ThreadID. 0 means running, finished or unknown
// (including turnID 0, a turn without a store row). Read-only.
func (q *Queue) Position(folder string, turnID int64) int {
	if turnID == 0 {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	cs := q.chats[folder]
	if cs == nil {
		return 0
	}
	batch := 0
	for i, it := range cs.pending {
		if i == 0 || !sameBatch(it, cs.pending[i-1]) {
			batch++
		}
		if it.ID == turnID {
			return batch
		}
	}
	return 0
}

// sameBatch reports whether two pending items may share a batch: user
// messages of one conversation. A batch runs only its last item, so a
// scheduled task never shares one, not even with another task: whatever it
// was coalesced with would be marked done without running.
func sameBatch(a, b Item) bool {
	if a.Managed() || b.Managed() || a.Source == "task" || b.Source == "task" {
		return false
	}
	return a.ThreadID == b.ThreadID
}

// drainPending atomically takes the leading same-thread run of pending
// items for the chat. The worker calls this at the
// start of each loop iteration to pick up any messages that arrived
// while the previous run was in flight.
func (q *Queue) drainPending(folder string) []Item {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.drainPendingLocked(folder)
}

func (q *Queue) drainPendingLocked(folder string) []Item {
	cs := q.chats[folder]
	if q.draining || cs == nil || len(cs.pending) == 0 {
		return nil
	}
	var selected []Item
	keep := make([]Item, 0, len(cs.pending))
	ended := false
	for _, it := range cs.pending {
		if q.conversationBlockedLocked(folder, it.ThreadID) {
			keep = append(keep, it)
			continue
		}
		if len(selected) > 0 && !sameBatch(it, selected[0]) {
			ended = true
		}
		if ended {
			keep = append(keep, it)
		} else {
			selected = append(selected, it)
		}
	}
	cs.pending = keep
	return selected
}

func (q *Queue) deactivate(folder string) {
	q.endBatch(folder) // release this batch before another worker can own the folder
	q.mu.Lock()
	resume := false
	if cs, ok := q.chats[folder]; ok {
		cs.active = false
		cs.retries = 0
		resume = cs.resumeAfterDrain
		cs.resumeAfterDrain = false
	}
	q.mu.Unlock()
	if resume {
		q.kick(folder)
	}
}

func (q *Queue) incrementRetries(folder string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	cs := q.chats[folder]
	if cs == nil {
		return 0
	}
	cs.retries++
	return cs.retries
}

func (q *Queue) resetRetries(folder string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if cs, ok := q.chats[folder]; ok {
		cs.retries = 0
	}
}

// backoffDuration returns the wait time for the given retry count.
// 5s, 10s, 20s, 40s, 80s (exponential, capped).
func backoffDuration(retry int) time.Duration {
	d := 5 * time.Second
	for i := 1; i < retry; i++ {
		d *= 2
		if d > 80*time.Second {
			return 80 * time.Second
		}
	}
	return d
}
