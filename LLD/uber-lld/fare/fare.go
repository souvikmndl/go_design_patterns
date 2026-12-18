// Package fare implements pricing with the Strategy pattern: each vehicle type
// has its own PricingStrategy, and surge is a separate pluggable provider.
package fare

import (
	"fmt"
	"math"
	"time"

	"github.com/souvik/uber-lld/domain"
)

// PricingStrategy prices a trip for one vehicle type (before surge).
type PricingStrategy interface {
	Price(distanceKm float64, duration time.Duration) domain.Money
}

// SurgeProvider returns the demand/supply multiplier for an area. In production this
// is computed per H3 cell every ~minute from open requests vs. idle drivers.
type SurgeProvider interface {
	Multiplier(loc domain.Location, v domain.VehicleType) float64
}

// ETAEstimator converts two points into a drive time. Production: routing engine.
type ETAEstimator interface {
	ETA(from, to domain.Location) time.Duration
}

// RateCard is a simple base + per-km + per-minute strategy with a minimum fare.
type RateCard struct {
	Base, PerKm, PerMin, Minimum domain.Money
}

func (r RateCard) Price(distanceKm float64, d time.Duration) domain.Money {
	p := r.Base +
		domain.Money(math.Round(distanceKm*float64(r.PerKm))) +
		domain.Money(math.Round(d.Minutes()*float64(r.PerMin)))
	if p < r.Minimum {
		return r.Minimum
	}
	return p
}

type Calculator struct {
	strategies map[domain.VehicleType]PricingStrategy
	surge      SurgeProvider
	eta        ETAEstimator
}

func NewCalculator(s map[domain.VehicleType]PricingStrategy, surge SurgeProvider, eta ETAEstimator) *Calculator {
	return &Calculator{strategies: s, surge: surge, eta: eta}
}

type Estimate struct {
	Fare       domain.Money
	Surge      float64
	DistanceKm float64
	Duration   time.Duration
}

func (c *Calculator) Estimate(pickup, drop domain.Location, v domain.VehicleType) (Estimate, error) {
	strat, ok := c.strategies[v]
	if !ok {
		return Estimate{}, fmt.Errorf("unsupported vehicle type %q", v)
	}
	dist := domain.HaversineKm(pickup, drop)
	dur := c.eta.ETA(pickup, drop)
	surge := c.surge.Multiplier(pickup, v)
	base := strat.Price(dist, dur)
	return Estimate{
		Fare:       domain.Money(math.Round(float64(base) * surge)),
		Surge:      surge,
		DistanceKm: dist,
		Duration:   dur,
	}, nil
}

// --- simple default implementations ---

type FlatSurge float64

func (f FlatSurge) Multiplier(domain.Location, domain.VehicleType) float64 { return float64(f) }

// StraightLineETA assumes an average city speed over a road-winding factor.
type StraightLineETA struct {
	AvgSpeedKmph float64
	DetourFactor float64 // roads aren't straight; ~1.3-1.4 in Indian cities
}

func (s StraightLineETA) ETA(from, to domain.Location) time.Duration {
	km := domain.HaversineKm(from, to) * s.DetourFactor
	return time.Duration(km / s.AvgSpeedKmph * float64(time.Hour))
}

func DefaultRateCards() map[domain.VehicleType]PricingStrategy {
	return map[domain.VehicleType]PricingStrategy{
		domain.VehicleGo:      RateCard{Base: 4000, PerKm: 1200, PerMin: 150, Minimum: 6000},
		domain.VehiclePremier: RateCard{Base: 6000, PerKm: 1600, PerMin: 200, Minimum: 9000},
		domain.VehicleXL:      RateCard{Base: 8000, PerKm: 2000, PerMin: 250, Minimum: 12000},
	}
}
