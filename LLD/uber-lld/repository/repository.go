// Package repository defines persistence ports and in-memory adapters.
//
// Production mapping (DynamoDB):
//
//	rides     PK=rideID, GSI on riderID+status for "active ride" lookups
//	Update    ConditionExpression: version = :expected  (optimistic locking)
//	quotes    PK=quoteID, TTL attribute = expiresAt
//	idempotency PK=riderID#key, conditional put attribute_not_exists(PK), TTL 24h
package repository

import (
	"sync"

	"github.com/souvik/uber-lld/domain"
)

type RideRepository interface {
	// Create inserts a ride; fails with ErrActiveRideExists if the rider already
	// has a non-terminal ride (enforced atomically, not check-then-act).
	Create(r *domain.Ride) error
	Get(id string) (*domain.Ride, error)
	// Update persists r only if the stored version equals r.Version, then bumps it.
	Update(r *domain.Ride) error
}

type QuoteRepository interface {
	Save(q domain.Quote) error
	Get(id string) (domain.Quote, error)
}

type IdempotencyStore interface {
	// PutIfAbsent stores key->value and returns ("", true) on first write,
	// or (existingValue, false) if the key was already present.
	PutIfAbsent(key, value string) (existing string, stored bool)
	Delete(key string)
}

// ---------------- in-memory implementations ----------------

type InMemoryRides struct {
	mu          sync.Mutex
	rides       map[string]domain.Ride
	activeByRdr map[string]string // riderID -> rideID while active
}

func NewInMemoryRides() *InMemoryRides {
	return &InMemoryRides{rides: map[string]domain.Ride{}, activeByRdr: map[string]string{}}
}

func (m *InMemoryRides) Create(r *domain.Ride) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.activeByRdr[r.RiderID]; ok && m.rides[id].Status.IsActive() {
		return domain.ErrActiveRideExists
	}
	r.Version = 1
	m.rides[r.ID] = *r
	m.activeByRdr[r.RiderID] = r.ID
	return nil
}

func (m *InMemoryRides) Get(id string) (*domain.Ride, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rides[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return &r, nil // return a copy: callers can't mutate stored state without Update
}

func (m *InMemoryRides) Update(r *domain.Ride) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.rides[r.ID]
	if !ok {
		return domain.ErrNotFound
	}
	if cur.Version != r.Version {
		return domain.ErrVersionConflict
	}
	r.Version++
	m.rides[r.ID] = *r
	if r.Status.IsTerminal() {
		delete(m.activeByRdr, r.RiderID)
	}
	return nil
}

type InMemoryQuotes struct {
	mu sync.RWMutex
	m  map[string]domain.Quote
}

func NewInMemoryQuotes() *InMemoryQuotes { return &InMemoryQuotes{m: map[string]domain.Quote{}} }

func (q *InMemoryQuotes) Save(x domain.Quote) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.m[x.ID] = x
	return nil
}

func (q *InMemoryQuotes) Get(id string) (domain.Quote, error) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	x, ok := q.m[id]
	if !ok {
		return domain.Quote{}, domain.ErrNotFound
	}
	return x, nil
}

type InMemoryIdempotency struct {
	mu sync.Mutex
	m  map[string]string
}

func NewInMemoryIdempotency() *InMemoryIdempotency {
	return &InMemoryIdempotency{m: map[string]string{}}
}

func (s *InMemoryIdempotency) PutIfAbsent(k, v string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.m[k]; ok {
		return old, false
	}
	s.m[k] = v
	return "", true
}

func (s *InMemoryIdempotency) Delete(k string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, k)
}
