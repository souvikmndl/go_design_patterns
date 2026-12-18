// Package domain holds the core entities and the ride state machine.
// It has zero dependencies on infrastructure — everything else depends on it.
package domain

import (
	"math"
	"time"
)

// Money is stored in the smallest currency unit (paise) to avoid float rounding bugs.
type Money int64

type Location struct {
	Lat float64
	Lng float64
}

// HaversineKm returns great-circle distance. Production would use road-network ETA
// (OSRM / internal routing), but haversine is the standard first-pass filter.
func HaversineKm(a, b Location) float64 {
	const earthRadiusKm = 6371.0
	toRad := func(d float64) float64 { return d * math.Pi / 180 }
	dLat := toRad(b.Lat - a.Lat)
	dLng := toRad(b.Lng - a.Lng)
	h := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(toRad(a.Lat))*math.Cos(toRad(b.Lat))*math.Sin(dLng/2)*math.Sin(dLng/2)
	return 2 * earthRadiusKm * math.Asin(math.Sqrt(h))
}

type VehicleType string

const (
	VehicleGo      VehicleType = "UBER_GO"
	VehiclePremier VehicleType = "PREMIER"
	VehicleXL      VehicleType = "XL"
)

// DriverStatus is the driver's *dispatch* state. It is the lock that prevents
// double-booking: a driver can only be offered a ride if they move Available -> Offered.
type DriverStatus int

const (
	DriverOffline DriverStatus = iota
	DriverAvailable
	DriverOffered // holding an offer; nobody else may offer this driver
	DriverOnTrip
)

func (s DriverStatus) String() string {
	return [...]string{"OFFLINE", "AVAILABLE", "OFFERED", "ON_TRIP"}[s]
}

type Driver struct {
	ID      string
	Name    string
	Vehicle VehicleType
	Rating  float64
}

type Rider struct {
	ID   string
	Name string
}

// Quote is a server-side, time-boxed price. The ride request references the quote
// by ID — the client never sends a fare, so it cannot tamper with the price.
type Quote struct {
	ID              string
	RiderID         string
	Pickup, Dropoff Location
	Vehicle         VehicleType
	Fare            Money
	SurgeMultiplier float64
	DistanceKm      float64
	ExpiresAt       time.Time
}

func (q Quote) Expired(now time.Time) bool { return now.After(q.ExpiresAt) }

type Ride struct {
	ID              string
	RiderID         string
	DriverID        string
	QuoteID         string
	Pickup, Dropoff Location
	Vehicle         VehicleType
	Fare            Money
	Status          RideStatus
	CancelReason    string
	Version         int64 // optimistic-concurrency token
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Offer is a time-boxed proposal sent to exactly one driver.
type Offer struct {
	ID        string
	RideID    string
	DriverID  string
	Pickup    Location
	Dropoff   Location
	Fare      Money
	ETA       time.Duration
	ExpiresAt time.Time
}
