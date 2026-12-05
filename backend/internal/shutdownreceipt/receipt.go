// Package shutdownreceipt records local teardown observations, not commands to replay.
package shutdownreceipt

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	Stopped    = "confirmed_stopped"
	Preserved  = "preserved"
	Failed     = "failed"
	Unverified = "unverified"
)

type observerKey struct{}

// WithObserver lets the resource owner report individual handles during teardown.
func WithObserver(ctx context.Context, report func(string, string, string)) context.Context {
	return context.WithValue(ctx, observerKey{}, report)
}
func Observe(ctx context.Context, kind, id, status string) {
	if report, ok := ctx.Value(observerKey{}).(func(string, string, string)); ok {
		report(kind, id, status)
	}
}

func Outcome(err error) string {
	switch {
	case err == nil:
		return Stopped
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return Unverified
	default:
		return Failed
	}
}

type Resource struct {
	Kind   string    `json:"kind"`
	ID     string    `json:"id"`
	Status string    `json:"status"`
	At     time.Time `json:"at"`
}
type Receipt struct {
	AttemptID      string     `json:"attemptId"`
	Mode           string     `json:"mode"`
	Started        time.Time  `json:"startedAt"`
	Finished       *time.Time `json:"finishedAt,omitempty"`
	InventoryKnown bool       `json:"inventoryKnown"`
	Resources      []Resource `json:"resources"`
}

type Attempt struct {
	mu      sync.Mutex
	path    string
	receipt Receipt
	index   map[[2]string]int
	err     error
}

func Begin(dir, mode string, resources []Resource, known bool) (*Attempt, error) {
	now := time.Now().UTC()
	a := &Attempt{path: filepath.Join(dir, "last-shutdown.json"), receipt: Receipt{AttemptID: uuid.NewString(), Mode: mode, Started: now, InventoryKnown: known, Resources: []Resource{}}, index: map[[2]string]int{}}
	for _, r := range resources {
		a.set(r.Kind, r.ID, Unverified, now)
	}
	return a, a.save()
}
func (a *Attempt) set(kind, id, status string, at time.Time) {
	key := [2]string{kind, id}
	i, ok := a.index[key]
	if !ok {
		i = len(a.receipt.Resources)
		a.index[key] = i
		a.receipt.Resources = append(a.receipt.Resources, Resource{})
	}
	a.receipt.Resources[i] = Resource{Kind: kind, ID: id, Status: status, At: at}
}
func (a *Attempt) Record(kind, id, status string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.receipt.Finished != nil {
		return // A late reviewer must not rewrite a finalized attempt.
	}
	a.set(kind, id, status, time.Now().UTC())
	if err := a.save(); err != nil {
		a.err = err
	}
}
func (a *Attempt) Finish() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return a.err
	}
	now := time.Now().UTC()
	a.receipt.Finished = &now
	return a.save()
}
func (a *Attempt) save() error {
	f, err := os.CreateTemp(filepath.Dir(a.path), ".last-shutdown-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(a.receipt)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), a.path)
}
