package domain

import (
	"fmt"
	"time"
)

type RideStatus string

const (
	StatusRequested      RideStatus = "REQUESTED"
	StatusMatching       RideStatus = "MATCHING"
	StatusDriverAssigned RideStatus = "DRIVER_ASSIGNED"
	StatusDriverArrived  RideStatus = "DRIVER_ARRIVED"
	StatusInProgress     RideStatus = "IN_PROGRESS"
	StatusCompleted      RideStatus = "COMPLETED"
	StatusCancelled      RideStatus = "CANCELLED"
	StatusNoDriverFound  RideStatus = "NO_DRIVER_FOUND"
)

// Explicit transition table. Any transition not listed is illegal — this is the
// single source of truth, so a buggy handler cannot e.g. complete a cancelled ride.
var allowedTransitions = map[RideStatus]map[RideStatus]bool{
	StatusRequested: {StatusMatching: true, StatusCancelled: true},
	StatusMatching: {
		StatusDriverAssigned: true,
		StatusNoDriverFound:  true,
		StatusCancelled:      true,
	},
	StatusDriverAssigned: {
		StatusDriverArrived: true,
		StatusCancelled:     true,
		StatusMatching:      true, // driver cancelled -> re-dispatch
	},
	StatusDriverArrived: {StatusInProgress: true, StatusCancelled: true},
	StatusInProgress:    {StatusCompleted: true},
}

func (s RideStatus) IsTerminal() bool {
	return s == StatusCompleted || s == StatusCancelled || s == StatusNoDriverFound
}

// IsActive means the rider is "busy" and may not request another ride.
func (s RideStatus) IsActive() bool { return !s.IsTerminal() }

func CanTransition(from, to RideStatus) bool { return allowedTransitions[from][to] }

// TransitionTo mutates the in-memory ride. Persisting it is the repository's job
// (with a version check), so validation and persistence stay separate concerns.
func (r *Ride) TransitionTo(next RideStatus, now time.Time) error {
	if !CanTransition(r.Status, next) {
		return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, r.Status, next)
	}
	r.Status = next
	r.UpdatedAt = now
	return nil
}
