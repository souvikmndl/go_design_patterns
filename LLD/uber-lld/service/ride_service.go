// Package service is the application layer: it orchestrates domain objects and
// ports (repos, index, dispatcher, notifier). HTTP/gRPC handlers would be thin
// wrappers that extract riderID/driverID from the auth token and call these.
package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/souvik/uber-lld/domain"
	"github.com/souvik/uber-lld/driverstate"
	"github.com/souvik/uber-lld/fare"
	"github.com/souvik/uber-lld/location"
	"github.com/souvik/uber-lld/matching"
	"github.com/souvik/uber-lld/notify"
	"github.com/souvik/uber-lld/repository"
)

type Config struct {
	QuoteTTL         time.Duration // how long a fare estimate is honoured
	MatchingDeadline time.Duration // overall budget before NO_DRIVER_FOUND
}

type Deps struct {
	Rides       repository.RideRepository
	Quotes      repository.QuoteRepository
	Idempotency repository.IdempotencyStore
	Pricing     *fare.Calculator
	Index       location.Index
	DriverState driverstate.Store
	Dispatcher  *matching.Dispatcher
	Events      notify.EventPublisher
	Now         func() time.Time
}

type RideService struct {
	Deps
	cfg Config

	dirMu     sync.RWMutex
	directory map[string]domain.Driver // driver profile cache (vehicle type etc.)

	mu           sync.Mutex
	matchCancels map[string]*matchHandle // rideID -> in-flight matching
	wg           sync.WaitGroup
}

func New(d Deps, cfg Config) *RideService {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &RideService{
		Deps: d, cfg: cfg,
		directory:    map[string]domain.Driver{},
		matchCancels: map[string]*matchHandle{},
	}
}

func NewID(prefix string) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

// ============================ Rider APIs ============================

// GetQuote: POST /v1/quotes {pickup, dropoff, vehicle}  (riderID from JWT)
func (s *RideService) GetQuote(riderID string, pickup, drop domain.Location, v domain.VehicleType) (domain.Quote, error) {
	est, err := s.Pricing.Estimate(pickup, drop, v)
	if err != nil {
		return domain.Quote{}, err
	}
	q := domain.Quote{
		ID: NewID("qt"), RiderID: riderID, Pickup: pickup, Dropoff: drop, Vehicle: v,
		Fare: est.Fare, SurgeMultiplier: est.Surge, DistanceKm: est.DistanceKm,
		ExpiresAt: s.Now().Add(s.cfg.QuoteTTL),
	}
	return q, s.Quotes.Save(q)
}

// RequestRide: POST /v1/rides {quoteId}  Header: Idempotency-Key
// Returns immediately with status MATCHING; matching runs asynchronously and
// the rider is updated via push/WebSocket (or polls GET /v1/rides/{id}).
func (s *RideService) RequestRide(riderID, quoteID, idemKey string) (*domain.Ride, error) {
	rideID := NewID("ride")

	// 1. Idempotency: a retried POST (flaky mobile network) must not create a 2nd ride.
	key := riderID + "#" + idemKey
	if existing, stored := s.Idempotency.PutIfAbsent(key, rideID); !stored {
		r, err := s.Rides.Get(existing)
		if errors.Is(err, domain.ErrNotFound) {
			return nil, domain.ErrRequestInProgress
		}
		return r, err
	}
	fail := func(err error) (*domain.Ride, error) {
		s.Idempotency.Delete(key) // let the client retry after fixing input
		return nil, err
	}

	// 2. Validate quote server-side: ownership + expiry. Fare comes from here, never the client.
	q, err := s.Quotes.Get(quoteID)
	if err != nil {
		return fail(err)
	}
	if q.RiderID != riderID {
		return fail(domain.ErrForbidden)
	}
	now := s.Now()
	if q.Expired(now) {
		return fail(domain.ErrQuoteExpired)
	}

	// 3. Persist. Create() atomically rejects a second active ride for this rider.
	ride := &domain.Ride{
		ID: rideID, RiderID: riderID, QuoteID: q.ID,
		Pickup: q.Pickup, Dropoff: q.Dropoff, Vehicle: q.Vehicle, Fare: q.Fare,
		Status: domain.StatusRequested, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.Rides.Create(ride); err != nil {
		return fail(err)
	}
	s.Events.Publish(notify.RideEvent{Type: notify.EventRideRequested, Ride: *ride})

	// 4. Move to MATCHING and kick off dispatch.
	ride, err = s.mutate(rideID, func(r *domain.Ride) error {
		return r.TransitionTo(domain.StatusMatching, s.Now())
	})
	if err != nil {
		return nil, err
	}
	s.startMatching(*ride)
	return ride, nil
}

// CancelRide: POST /v1/rides/{id}/cancel
func (s *RideService) CancelRide(riderID, rideID, reason string) (*domain.Ride, error) {
	var heldDriver string
	r, err := s.mutate(rideID, func(r *domain.Ride) error {
		if r.RiderID != riderID {
			return domain.ErrForbidden
		}
		if err := r.TransitionTo(domain.StatusCancelled, s.Now()); err != nil {
			return err
		}
		heldDriver = r.DriverID
		r.CancelReason = reason
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.stopMatching(rideID) // releases any driver currently holding an offer
	if heldDriver != "" {
		s.DriverState.CompareAndSet(heldDriver, domain.DriverOnTrip, domain.DriverAvailable)
	}
	s.Events.Publish(notify.RideEvent{Type: notify.EventRideCancelled, Ride: *r})
	return r, nil
}

func (s *RideService) GetRide(rideID string) (*domain.Ride, error) { return s.Rides.Get(rideID) }

// ============================ Driver APIs ============================

func (s *RideService) GoOnline(d domain.Driver, loc domain.Location) {
	s.dirMu.Lock()
	s.directory[d.ID] = d
	s.dirMu.Unlock()
	s.Index.Upsert(d.ID, d.Vehicle, loc)
	s.DriverState.CompareAndSet(d.ID, domain.DriverOffline, domain.DriverAvailable)
}

func (s *RideService) GoOffline(driverID string) error {
	if !s.DriverState.CompareAndSet(driverID, domain.DriverAvailable, domain.DriverOffline) {
		return domain.ErrDriverBusy
	}
	s.Index.Remove(driverID)
	return nil
}

// UpdateLocation: the ~4s heartbeat. Hot path — touches only the geo index.
func (s *RideService) UpdateLocation(driverID string, loc domain.Location) error {
	s.dirMu.RLock()
	d, ok := s.directory[driverID]
	s.dirMu.RUnlock()
	if !ok || s.DriverState.Get(driverID) == domain.DriverOffline {
		return domain.ErrDriverNotOnline
	}
	s.Index.Upsert(driverID, d.Vehicle, loc)
	return nil
}

// RespondToOffer: POST /v1/offers/{id}/respond {accept}
func (s *RideService) RespondToOffer(driverID, offerID string, accept bool) error {
	return s.Dispatcher.Respond(driverID, offerID, accept)
}

func (s *RideService) MarkArrived(driverID, rideID string) (*domain.Ride, error) {
	return s.driverTransition(driverID, rideID, domain.StatusDriverArrived, notify.EventDriverArrived)
}

func (s *RideService) StartTrip(driverID, rideID string) (*domain.Ride, error) {
	return s.driverTransition(driverID, rideID, domain.StatusInProgress, notify.EventTripStarted)
}

func (s *RideService) CompleteTrip(driverID, rideID string) (*domain.Ride, error) {
	r, err := s.driverTransition(driverID, rideID, domain.StatusCompleted, notify.EventTripCompleted)
	if err == nil {
		s.DriverState.CompareAndSet(driverID, domain.DriverOnTrip, domain.DriverAvailable)
	}
	return r, err
}

// DriverCancel: assigned driver backs out -> ride goes back to MATCHING, not to the rider.
func (s *RideService) DriverCancel(driverID, rideID string) (*domain.Ride, error) {
	r, err := s.mutate(rideID, func(r *domain.Ride) error {
		if r.DriverID != driverID {
			return domain.ErrForbidden
		}
		if err := r.TransitionTo(domain.StatusMatching, s.Now()); err != nil {
			return err
		}
		r.DriverID = ""
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.DriverState.CompareAndSet(driverID, domain.DriverOnTrip, domain.DriverAvailable)
	s.startMatching(*r)
	return r, nil
}

func (s *RideService) driverTransition(driverID, rideID string, to domain.RideStatus, ev notify.EventType) (*domain.Ride, error) {
	r, err := s.mutate(rideID, func(r *domain.Ride) error {
		if r.DriverID != driverID { // driverID comes from the driver's auth token
			return domain.ErrForbidden
		}
		return r.TransitionTo(to, s.Now())
	})
	if err != nil {
		return nil, err
	}
	s.Events.Publish(notify.RideEvent{Type: ev, Ride: *r})
	return r, nil
}

// Wait blocks until all background matching goroutines finish (tests/shutdown).
func (s *RideService) Wait() { s.wg.Wait() }

// ============================ internals ============================

type matchHandle struct{ cancel context.CancelFunc }

func (s *RideService) startMatching(ride domain.Ride) {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.MatchingDeadline)
	h := &matchHandle{cancel: cancel}
	s.mu.Lock()
	s.matchCancels[ride.ID] = h
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.finishMatching(ride.ID, h)
		s.runMatching(ctx, ride)
	}()
}

// finishMatching only removes *its own* handle: after a driver-cancel the same
// rideID may already have a newer matching run registered.
func (s *RideService) finishMatching(rideID string, h *matchHandle) {
	s.mu.Lock()
	if s.matchCancels[rideID] == h {
		delete(s.matchCancels, rideID)
	}
	s.mu.Unlock()
	h.cancel()
}

// stopMatching aborts whatever matching run is currently active for the ride.
func (s *RideService) stopMatching(rideID string) {
	s.mu.Lock()
	h, ok := s.matchCancels[rideID]
	delete(s.matchCancels, rideID)
	s.mu.Unlock()
	if ok {
		h.cancel()
	}
}

func (s *RideService) runMatching(ctx context.Context, ride domain.Ride) {
	driverID, err := s.Dispatcher.FindDriver(ctx, ride)
	if errors.Is(err, context.Canceled) {
		return // rider cancelled; CancelRide already moved the ride to CANCELLED
	}
	if err != nil { // ErrNoDriverFound or matching deadline exceeded
		if r, mErr := s.mutate(ride.ID, func(r *domain.Ride) error {
			return r.TransitionTo(domain.StatusNoDriverFound, s.Now())
		}); mErr == nil {
			s.Events.Publish(notify.RideEvent{Type: notify.EventNoDriverFound, Ride: *r})
		}
		return
	}

	// Commit the assignment. If the rider cancelled between the driver's accept and
	// this write, the transition fails and we must hand the driver back to the pool.
	r, err := s.mutate(ride.ID, func(r *domain.Ride) error {
		if err := r.TransitionTo(domain.StatusDriverAssigned, s.Now()); err != nil {
			return err
		}
		r.DriverID = driverID
		return nil
	})
	if err != nil {
		s.DriverState.CompareAndSet(driverID, domain.DriverOnTrip, domain.DriverAvailable)
		return
	}
	s.Events.Publish(notify.RideEvent{Type: notify.EventDriverAssigned, Ride: *r})
}

// mutate = read -> apply -> conditional write, retried on version conflict.
// fn is re-run on fresh state each attempt, so it re-validates the transition.
func (s *RideService) mutate(rideID string, fn func(*domain.Ride) error) (*domain.Ride, error) {
	for attempt := 0; attempt < 3; attempt++ {
		r, err := s.Rides.Get(rideID)
		if err != nil {
			return nil, err
		}
		if err := fn(r); err != nil {
			return nil, err
		}
		err = s.Rides.Update(r)
		if errors.Is(err, domain.ErrVersionConflict) {
			continue
		}
		return r, err
	}
	return nil, fmt.Errorf("ride %s: %w after retries", rideID, domain.ErrVersionConflict)
}
