// Package matching finds a driver for a ride.
//
// Algorithm: expanding-radius search -> rank candidates by ETA -> offer to one
// driver at a time with a timeout ("sequential dispatch"). Each offer first takes
// the driver's lock via compare-and-set (AVAILABLE -> OFFERED), which is what makes
// concurrent dispatchers safe: two rides can never hold the same driver.
package matching

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/souvik/uber-lld/domain"
	"github.com/souvik/uber-lld/driverstate"
	"github.com/souvik/uber-lld/fare"
	"github.com/souvik/uber-lld/location"
	"github.com/souvik/uber-lld/notify"
)

type RankedCandidate struct {
	location.Candidate
	ETA time.Duration
}

// RankingStrategy decides who gets offered first. Swap in rating-, acceptance-rate-
// or ML-based ranking without touching the dispatch loop.
type RankingStrategy interface {
	Rank(pickup domain.Location, c []location.Candidate) []RankedCandidate
}

// ETARanker ranks by drive time to pickup (not straight-line distance: a driver
// 500m away across a river can be 15 min out).
type ETARanker struct{ ETA fare.ETAEstimator }

func (r ETARanker) Rank(pickup domain.Location, cs []location.Candidate) []RankedCandidate {
	out := make([]RankedCandidate, 0, len(cs))
	for _, c := range cs {
		out = append(out, RankedCandidate{Candidate: c, ETA: r.ETA.ETA(c.Location, pickup)})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ETA < out[j].ETA })
	return out
}

type Config struct {
	SearchRadiiKm       []float64     // e.g. [2, 4, 7]: widen only if nearby supply is exhausted
	CandidatesPerSearch int           // cap the k-ring fan-out
	OfferTimeout        time.Duration // how long a driver has to accept (~10-15s in prod)
	MaxOffers           int           // give up after this many declines/timeouts
}

type Dispatcher struct {
	index    location.Index
	drivers  driverstate.Store
	notifier notify.DriverNotifier
	ranker   RankingStrategy
	cfg      Config
	newID    func() string
	now      func() time.Time

	mu      sync.Mutex
	pending map[string]*pendingOffer // offerID -> waiter
}

type pendingOffer struct {
	offer domain.Offer
	resp  chan bool // buffered(1): Respond never blocks
}

func NewDispatcher(idx location.Index, ds driverstate.Store, n notify.DriverNotifier,
	r RankingStrategy, cfg Config, newID func() string, now func() time.Time) *Dispatcher {
	return &Dispatcher{
		index: idx, drivers: ds, notifier: n, ranker: r, cfg: cfg,
		newID: newID, now: now, pending: map[string]*pendingOffer{},
	}
}

// FindDriver blocks until a driver accepts, ctx is cancelled (rider cancelled),
// or candidates are exhausted. On success the driver is left in DriverOnTrip and
// the caller owns releasing them if it fails to commit the assignment.
func (d *Dispatcher) FindDriver(ctx context.Context, ride domain.Ride) (string, error) {
	tried := map[string]bool{}
	offers := 0

	for _, radius := range d.cfg.SearchRadiiKm {
		cands := d.index.Nearby(ride.Pickup, radius, ride.Vehicle, d.cfg.CandidatesPerSearch)

		// Cheap pre-filter; the CAS inside offerTo is the real guard.
		fresh := cands[:0]
		for _, c := range cands {
			if !tried[c.DriverID] && d.drivers.Get(c.DriverID) == domain.DriverAvailable {
				fresh = append(fresh, c)
			}
		}

		for _, c := range d.ranker.Rank(ride.Pickup, fresh) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			tried[c.DriverID] = true

			accepted, sent, err := d.offerTo(ctx, ride, c)
			if err != nil {
				return "", err
			}
			if accepted {
				return c.DriverID, nil
			}
			if sent {
				offers++
				if offers >= d.cfg.MaxOffers {
					return "", domain.ErrNoDriverFound
				}
			}
		}
	}
	return "", domain.ErrNoDriverFound
}

// offerTo locks the driver, sends one offer and waits for accept/decline/timeout.
// sent=false means the driver was grabbed by someone else or unreachable.
func (d *Dispatcher) offerTo(ctx context.Context, ride domain.Ride, c RankedCandidate) (accepted, sent bool, err error) {
	// 1. Acquire the driver. If another dispatcher got there first, skip.
	if !d.drivers.CompareAndSet(c.DriverID, domain.DriverAvailable, domain.DriverOffered) {
		return false, false, nil
	}

	offer := domain.Offer{
		ID: d.newID(), RideID: ride.ID, DriverID: c.DriverID,
		Pickup: ride.Pickup, Dropoff: ride.Dropoff, Fare: ride.Fare,
		ETA: c.ETA, ExpiresAt: d.now().Add(d.cfg.OfferTimeout),
	}
	p := &pendingOffer{offer: offer, resp: make(chan bool, 1)}
	d.mu.Lock()
	d.pending[offer.ID] = p
	d.mu.Unlock()

	if err := d.notifier.SendOffer(offer); err != nil {
		d.claim(offer.ID)
		d.release(c.DriverID)
		return false, false, nil
	}

	// 2. Wait for the driver.
	timer := time.NewTimer(d.cfg.OfferTimeout)
	defer timer.Stop()

	var answer bool
	select {
	case answer = <-p.resp:
	case <-timer.C:
		if !d.claim(offer.ID) { // driver answered in the same instant — honour it
			answer = <-p.resp
			break
		}
		d.notifier.CancelOffer(c.DriverID, offer.ID)
		d.release(c.DriverID)
		return false, true, nil
	case <-ctx.Done(): // rider cancelled while we were waiting
		if d.claim(offer.ID) {
			d.notifier.CancelOffer(c.DriverID, offer.ID)
		} else {
			<-p.resp // drain a racing answer; it no longer matters
		}
		d.release(c.DriverID)
		return false, true, ctx.Err()
	}

	// 3. Resolve.
	if !answer {
		d.release(c.DriverID)
		return false, true, nil
	}
	d.drivers.CompareAndSet(c.DriverID, domain.DriverOffered, domain.DriverOnTrip)
	return true, true, nil
}

// Respond is called by the driver-app handler. Exactly one of {Respond, timeout,
// cancel} wins the offer, because all of them must delete it from `pending` under mu.
func (d *Dispatcher) Respond(driverID, offerID string, accept bool) error {
	d.mu.Lock()
	p, ok := d.pending[offerID]
	if !ok || p.offer.DriverID != driverID { // also blocks driver A answering B's offer
		d.mu.Unlock()
		return domain.ErrOfferExpired
	}
	delete(d.pending, offerID)
	d.mu.Unlock()
	p.resp <- accept
	return nil
}

// claim removes an offer; returns false if Respond already took it.
func (d *Dispatcher) claim(offerID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.pending[offerID]; !ok {
		return false
	}
	delete(d.pending, offerID)
	return true
}

func (d *Dispatcher) release(driverID string) {
	d.drivers.CompareAndSet(driverID, domain.DriverOffered, domain.DriverAvailable)
}
