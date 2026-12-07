package schedule

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// ErrSlotRunnerBusy means the runner already has a job in flight.
var ErrSlotRunnerBusy = errors.New("a report job is already running")

// ErrSlotRunnerNotStarted means the runner is not accepting work yet.
var ErrSlotRunnerNotStarted = errors.New("the report runner is not running")

// SlotStore remembers the most recent slot the runner handled. When backed
// by a file, SetLastSlot saves the slot before returning success.
type SlotStore interface {
	LastSlot() time.Time
	SetLastSlot(time.Time) error
}

// SlotRunner runs scheduled and manual jobs one at a time, with a timeout.
type SlotRunner struct {
	store   SlotStore
	slots   *Slots
	catchUp time.Duration
	timeout time.Duration
	tick    time.Duration
	onSkip  func(slot, next time.Time)
	job     func(context.Context) error
	log     *slog.Logger
	name    string
	now     func() time.Time

	mu   sync.Mutex
	base context.Context
	busy string
	wg   sync.WaitGroup
}

// SlotRunnerOptions configures the runner.
type SlotRunnerOptions struct {
	// Name identifies the runner in logs (default scheduled job).
	Name string
	// CatchUp is how late a missed slot may still fire after downtime
	// (default 12h). Later than that, the slot is skipped.
	CatchUp time.Duration
	// Timeout bounds one job (default 10m).
	Timeout time.Duration
	// Tick is how often the timer looks (default 30s).
	Tick time.Duration
	// OnSkip, when set, is told about a slot given up past CatchUp, and when the
	// timer fires next. It runs on the timer's goroutine, so it must not block
	// for long.
	OnSkip func(slot, next time.Time)
}

// NewSlotRunner builds a runner. With nil slots, it only runs manual jobs.
func NewSlotRunner(store SlotStore, slots *Slots, job func(context.Context) error, o SlotRunnerOptions, log *slog.Logger) *SlotRunner {
	if o.Name == "" {
		o.Name = "scheduled job"
	}
	if o.CatchUp <= 0 {
		o.CatchUp = 12 * time.Hour
	}
	if o.Timeout <= 0 {
		o.Timeout = 10 * time.Minute
	}
	if o.Tick <= 0 {
		o.Tick = 30 * time.Second
	}
	return &SlotRunner{store: store, slots: slots, catchUp: o.CatchUp, timeout: o.Timeout, tick: o.Tick,
		onSkip: o.OnSkip, job: job, log: log, name: o.Name, now: time.Now}
}

// Start runs the timer until ctx is cancelled, then waits for the job in
// flight so its result is recorded.
func (r *SlotRunner) Start(ctx context.Context) {
	r.mu.Lock()
	r.base = ctx
	r.mu.Unlock()
	t := time.NewTicker(r.tick)
	defer t.Stop()
	r.check()
	for {
		select {
		case <-ctx.Done():
			r.mu.Lock()
			r.base = nil
			r.mu.Unlock()
			r.wg.Wait()
			return
		case <-t.C:
			r.check()
		}
	}
}

// check fires the latest slot if it has not been handled. On the very first
// start it records a past slot so the job starts at its next scheduled time.
func (r *SlotRunner) check() {
	if r.slots == nil {
		return
	}
	now := r.now()
	last := r.store.LastSlot()
	slot := r.slots.Last(now, last)
	switch {
	case last.IsZero():
		if err := r.store.SetLastSlot(slot); err != nil {
			r.log.Error(r.name+": persist initial slot", "err", err)
		}
		return
	case !slot.After(last):
		return
	case now.Sub(slot) > r.catchUp:
		if err := r.store.SetLastSlot(slot); err != nil {
			r.log.Error(r.name+": persist skipped slot", "err", err)
			return
		}
		r.log.Warn(r.name+" skipped: the bot was down past the catch-up window", "slot", slot, "catchUp", r.catchUp)
		if r.onSkip != nil {
			r.onSkip(slot, r.slots.Next(now, slot))
		}
		return
	}
	switch err := r.do("scheduled", slot, r.job); {
	case errors.Is(err, ErrSlotRunnerBusy):
		// Not marked: it fires on a later tick, once the running job is done.
		r.log.Info(r.name+" waiting for a running job", "slot", slot)
	case err != nil:
		r.log.Warn(r.name+" not started", "slot", slot, "err", err)
	}
}

// Next is when the timer fires next; false when there is no timer.
func (r *SlotRunner) Next() (time.Time, bool) {
	if r.slots == nil {
		return time.Time{}, false
	}
	return r.slots.Next(r.now(), r.store.LastSlot()), true
}

// Do runs fn in the background, returning once it is accepted. Only one job
// runs at a time.
func (r *SlotRunner) Do(kind string, fn func(context.Context) error) error {
	return r.do(kind, time.Time{}, fn)
}

func (r *SlotRunner) do(kind string, slot time.Time, fn func(context.Context) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.base == nil || r.base.Err() != nil {
		return ErrSlotRunnerNotStarted
	}
	if r.busy != "" {
		return fmt.Errorf("%w (%s)", ErrSlotRunnerBusy, r.busy)
	}
	// Persist the slot before starting work so a restart cannot repeat effects
	// of work that already ran.
	if !slot.IsZero() {
		if err := r.store.SetLastSlot(slot); err != nil {
			return fmt.Errorf("persist slot: %w", err)
		}
	}
	r.busy = kind
	base := r.base
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer func() {
			r.mu.Lock()
			r.busy = ""
			r.mu.Unlock()
		}()
		defer func() {
			if p := recover(); p != nil {
				r.log.Error(r.name+" job panicked", "kind", kind, "panic", p)
			}
		}()
		ctx, cancel := context.WithTimeout(base, r.timeout)
		defer cancel()
		start := time.Now()
		if err := fn(ctx); err != nil {
			r.log.Warn(r.name+" job failed", "kind", kind, "err", err, "took", time.Since(start).Round(time.Second))
			return
		}
		r.log.Info(r.name+" job done", "kind", kind, "took", time.Since(start).Round(time.Second))
	}()
	return nil
}

// wait blocks until the job in flight is done (tests).
func (r *SlotRunner) wait() { r.wg.Wait() }
