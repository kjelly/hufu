package agent

import (
	"context"
	"sync"
)

// ProviderAdmissionAttempt carries one provider send attempt's opaque
// admission reservation from WaitProviderRequest through slot-time
// revalidation to terminal settlement. The provider wrapper installs a fresh
// attempt for every send attempt, so an admission implementation re-anchors and
// settles the reservation it recorded instead of inferring the reservation's
// identity from an unrelated context value. Auxiliary and sidecar requests
// never install a token step, but they still reserve shared provider quota.
type ProviderAdmissionAttempt struct {
	mu          sync.Mutex
	reservation any
}

// SetReservation records this attempt's admission reservation.
func (a *ProviderAdmissionAttempt) SetReservation(reservation any) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reservation = reservation
}

// Reservation reports this attempt's reservation without consuming it so
// slot-time revalidation can re-anchor it before transport.
func (a *ProviderAdmissionAttempt) Reservation() any {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reservation
}

// TakeReservation reports and clears this attempt's reservation so terminal
// settlement consumes it exactly once.
func (a *ProviderAdmissionAttempt) TakeReservation() any {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	reservation := a.reservation
	a.reservation = nil
	return reservation
}

type providerAdmissionAttemptKey struct{}

// WithProviderAdmissionAttempt returns ctx carrying a fresh per-attempt
// admission handoff. The provider wrapper installs one before
// WaitProviderRequest and reuses it for that whole send attempt.
func WithProviderAdmissionAttempt(ctx context.Context) context.Context {
	return context.WithValue(ctx, providerAdmissionAttemptKey{}, &ProviderAdmissionAttempt{})
}

// ProviderAdmissionAttemptFromContext returns the attempt carried by ctx, or
// nil when the caller installed none. Attempt methods are nil-safe.
func ProviderAdmissionAttemptFromContext(ctx context.Context) *ProviderAdmissionAttempt {
	if ctx == nil {
		return nil
	}
	attempt, _ := ctx.Value(providerAdmissionAttemptKey{}).(*ProviderAdmissionAttempt)
	return attempt
}
