// Package driverstate owns each driver's dispatch status and is the
// distributed-lock equivalent that prevents a driver getting two rides.
//
// Production: Redis `SET driver:{id}:lock rideID NX PX 15000` (TTL auto-releases a
// lock if the dispatcher crashes mid-offer), or a DynamoDB conditional write
// `ConditionExpression: status = :available`. Both are a compare-and-set.
package driverstate

import (
	"sync"

	"github.com/souvik/uber-lld/domain"
)

type Store interface {
	// CompareAndSet atomically moves a driver from `from` to `to`.
	// Returns false if the driver's current status != from.
	CompareAndSet(driverID string, from, to domain.DriverStatus) bool
	Set(driverID string, s domain.DriverStatus)
	Get(driverID string) domain.DriverStatus
}

type InMemory struct {
	mu     sync.Mutex
	status map[string]domain.DriverStatus
}

func NewInMemory() *InMemory {
	return &InMemory{status: make(map[string]domain.DriverStatus)}
}

func (m *InMemory) CompareAndSet(id string, from, to domain.DriverStatus) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.status[id] != from {
		return false
	}
	m.status[id] = to
	return true
}

func (m *InMemory) Set(id string, s domain.DriverStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status[id] = s
}

func (m *InMemory) Get(id string) domain.DriverStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status[id]
}
