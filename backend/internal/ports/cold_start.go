package ports

import "context"

type coldStartKey struct{}

// WithColdStart marks an automatic restart after startup found the old host gone.
func WithColdStart(ctx context.Context) context.Context {
	return context.WithValue(ctx, coldStartKey{}, true)
}

// IsColdStart distinguishes automatic recovery from manual resume and handoff.
func IsColdStart(ctx context.Context) bool {
	cold, _ := ctx.Value(coldStartKey{}).(bool)
	return cold
}
