package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// Break caught: shutdown cancellation could lose a race with an available
// writer token and admit new enrichment work after cancellation.
func TestContextMutexRejectsPreCanceledAdmissionWithoutLosingToken(t *testing.T) {
	mutex := newContextMutex()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := mutex.LockContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("LockContext error = %v, want context canceled", err)
	}
	if err := mutex.LockContext(context.Background()); err != nil {
		t.Fatalf("LockContext after cancellation: %v", err)
	}
	mutex.Unlock()
}

// Break caught: a backfill waiting behind an ordinary store writer could keep
// daemon shutdown blocked until that unrelated write released the mutex.
func TestContextMutexCancelsWhileWaiting(t *testing.T) {
	mutex := newContextMutex()
	mutex.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	admission := make(chan struct{})
	observed := &lockAdmissionContext{Context: ctx, admission: admission}
	result := make(chan error, 1)
	go func() { result <- mutex.LockContext(observed) }()
	<-admission
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("LockContext error = %v, want context canceled", err)
	}
	mutex.Unlock()
}

type lockAdmissionContext struct {
	context.Context
	admission chan struct{}
	once      sync.Once
}

func (c *lockAdmissionContext) Err() error {
	c.once.Do(func() { close(c.admission) })
	return c.Context.Err()
}

// Break caught: a writer holding the daemon-wide lock for minutes left no
// record of who held it, and a report made before release would deadlock any
// observer that writes.
func TestContextMutexReportsSlowHolderAfterRelease(t *testing.T) {
	mutex := newContextMutex()
	mutex.slowHold = 50 * time.Millisecond
	var caller string
	var held time.Duration
	observe := func(c string, h time.Duration, _ map[string]time.Duration) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := mutex.LockContext(ctx); err != nil {
			t.Errorf("observer could not take the released lock: %v", err)
			return
		}
		mutex.Unlock()
		caller, held = c, h
	}
	mutex.onSlow.Store(&observe)

	holdWriteLock(mutex, 0)
	if caller != "" {
		t.Fatalf("fast hold reported by %q", caller)
	}

	holdWriteLock(mutex, 100*time.Millisecond)
	if held < 100*time.Millisecond || !strings.HasPrefix(caller, "store.holdWriteLock:") {
		t.Fatalf("deferred hold reported caller %q held %v", caller, held)
	}

	mutex.Lock()
	release := mutex.Unlock
	time.Sleep(100 * time.Millisecond)
	release()
	if !strings.HasPrefix(caller, "store.TestContextMutexReportsSlowHolderAfterRelease:") {
		t.Fatalf("method value release reported caller %q", caller)
	}
}

// Break caught: a report named the holder but not the statement that was slow,
// which can belong to a writer that never took the lock.
func TestContextMutexReportsStepsOfTheSlowHold(t *testing.T) {
	mutex := newContextMutex()
	mutex.slowHold = 50 * time.Millisecond
	var steps map[string]time.Duration
	observe := func(_ string, _ time.Duration, s map[string]time.Duration) { steps = s }
	mutex.onSlow.Store(&observe)

	mutex.Lock()
	mutex.trace.Add("earlier hold", time.Now())
	mutex.Unlock()

	// The holder waits for a statement that was already running when it took the lock.
	anHourAgo := time.Now().Add(-time.Hour)
	mutex.Lock()
	time.Sleep(60 * time.Millisecond)
	mutex.trace.Add("someone else's", anHourAgo)
	for range 2 {
		start := time.Now()
		time.Sleep(10 * time.Millisecond)
		mutex.trace.Add("own", start)
	}
	mutex.Unlock()
	mutex.Lock()
	mutex.trace.Add("later hold", time.Now())
	mutex.Unlock()

	other := steps["someone else's"]
	if len(steps) != 2 || steps["own"] < 20*time.Millisecond || other < 60*time.Millisecond || other > time.Minute {
		t.Fatalf("steps = %v, want both statements, timed from the start of the slow hold", steps)
	}
}

func holdWriteLock(mutex *contextMutex, d time.Duration) {
	mutex.Lock()
	defer mutex.Unlock()
	time.Sleep(d)
}
