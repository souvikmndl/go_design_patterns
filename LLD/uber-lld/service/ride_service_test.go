package service

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/souvik/uber-lld/domain"
	"github.com/souvik/uber-lld/driverstate"
	"github.com/souvik/uber-lld/fare"
	"github.com/souvik/uber-lld/location"
	"github.com/souvik/uber-lld/matching"
	"github.com/souvik/uber-lld/notify"
	"github.com/souvik/uber-lld/repository"
)

type system struct {
	svc      *RideService
	notifier *notify.ChannelNotifier
	ds       *driverstate.InMemory
}

func newSystem(t *testing.T, offerTimeout time.Duration) *system {
	t.Helper()
	eta := fare.StraightLineETA{AvgSpeedKmph: 20, DetourFactor: 1.3}
	idx := location.NewGridIndex(0.01)
	ds := driverstate.NewInMemory()
	n := notify.NewChannelNotifier()
	disp := matching.NewDispatcher(idx, ds, n, matching.ETARanker{ETA: eta}, matching.Config{
		SearchRadiiKm: []float64{2, 5}, CandidatesPerSearch: 10,
		OfferTimeout: offerTimeout, MaxOffers: 5,
	}, func() string { return NewID("off") }, time.Now)
	svc := New(Deps{
		Rides: repository.NewInMemoryRides(), Quotes: repository.NewInMemoryQuotes(),
		Idempotency: repository.NewInMemoryIdempotency(),
		Pricing:     fare.NewCalculator(fare.DefaultRateCards(), fare.FlatSurge(1.0), eta),
		Index:       idx, DriverState: ds, Dispatcher: disp, Events: &notify.FanOutPublisher{},
	}, Config{QuoteTTL: time.Minute, MatchingDeadline: 5 * time.Second})
	return &system{svc: svc, notifier: n, ds: ds}
}

// driverBot simulates a driver app that answers offers according to policy.
func (s *system) driverBot(id string, loc domain.Location, policy func(domain.Offer) bool) {
	inbox := s.notifier.Register(id)
	s.svc.GoOnline(domain.Driver{ID: id, Vehicle: domain.VehicleGo, Rating: 4.8}, loc)
	go func() {
		for o := range inbox {
			if policy == nil {
				continue // never answers -> timeout
			}
			_ = s.svc.RespondToOffer(id, o.ID, policy(o))
		}
	}()
}

func accept(domain.Offer) bool  { return true }
func decline(domain.Offer) bool { return false }

var (
	pickup = domain.Location{Lat: 22.5726, Lng: 88.3639} // Kolkata
	drop   = domain.Location{Lat: 22.5958, Lng: 88.2636}
)

func waitStatus(t *testing.T, svc *RideService, rideID string, want domain.RideStatus) *domain.Ride {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := svc.GetRide(rideID)
		if r != nil && r.Status == want {
			return r
		}
		time.Sleep(5 * time.Millisecond)
	}
	r, _ := svc.GetRide(rideID)
	t.Fatalf("ride %s: want %s, got %s", rideID, want, r.Status)
	return nil
}

func request(t *testing.T, s *system, rider string) *domain.Ride {
	t.Helper()
	q, err := s.svc.GetQuote(rider, pickup, drop, domain.VehicleGo)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.svc.RequestRide(rider, q.ID, NewID("idem"))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestStateMachine(t *testing.T) {
	cases := []struct {
		from, to domain.RideStatus
		ok       bool
	}{
		{domain.StatusRequested, domain.StatusMatching, true},
		{domain.StatusMatching, domain.StatusDriverAssigned, true},
		{domain.StatusDriverAssigned, domain.StatusMatching, true},
		{domain.StatusInProgress, domain.StatusCompleted, true},
		{domain.StatusInProgress, domain.StatusCancelled, false}, // can't cancel mid-trip
		{domain.StatusCancelled, domain.StatusDriverAssigned, false},
		{domain.StatusCompleted, domain.StatusInProgress, false},
	}
	for _, c := range cases {
		if got := domain.CanTransition(c.from, c.to); got != c.ok {
			t.Errorf("%s->%s: got %v want %v", c.from, c.to, got, c.ok)
		}
	}
}

func TestHappyPath(t *testing.T) {
	s := newSystem(t, 200*time.Millisecond)
	s.driverBot("d1", domain.Location{Lat: 22.5740, Lng: 88.3650}, accept)

	r := request(t, s, "rider1")
	r = waitStatus(t, s.svc, r.ID, domain.StatusDriverAssigned)
	if r.DriverID != "d1" {
		t.Fatalf("driver = %s", r.DriverID)
	}
	for _, step := range []func(string, string) (*domain.Ride, error){
		s.svc.MarkArrived, s.svc.StartTrip, s.svc.CompleteTrip,
	} {
		if _, err := step("d1", r.ID); err != nil {
			t.Fatal(err)
		}
	}
	if st := s.ds.Get("d1"); st != domain.DriverAvailable {
		t.Fatalf("driver should be available after trip, got %s", st)
	}
}

func TestNearestDeclinesNextAccepts(t *testing.T) {
	s := newSystem(t, 200*time.Millisecond)
	s.driverBot("near", domain.Location{Lat: 22.5728, Lng: 88.3641}, decline)
	s.driverBot("far", domain.Location{Lat: 22.5800, Lng: 88.3700}, accept)

	r := waitStatus(t, s.svc, request(t, s, "rider1").ID, domain.StatusDriverAssigned)
	if r.DriverID != "far" {
		t.Fatalf("want far, got %s", r.DriverID)
	}
	if s.ds.Get("near") != domain.DriverAvailable {
		t.Fatal("declining driver must be released")
	}
}

func TestTimeoutMovesToNextDriver(t *testing.T) {
	s := newSystem(t, 50*time.Millisecond)
	s.driverBot("sleepy", domain.Location{Lat: 22.5727, Lng: 88.3640}, nil)
	s.driverBot("alert", domain.Location{Lat: 22.5790, Lng: 88.3690}, accept)

	r := waitStatus(t, s.svc, request(t, s, "rider1").ID, domain.StatusDriverAssigned)
	if r.DriverID != "alert" {
		t.Fatalf("want alert, got %s", r.DriverID)
	}
}

// The core concurrency guarantee: N riders, 1 driver -> exactly one assignment.
func TestNoDoubleBooking(t *testing.T) {
	s := newSystem(t, 100*time.Millisecond)
	s.driverBot("only", domain.Location{Lat: 22.5730, Lng: 88.3645}, accept)

	const riders = 25
	ids := make([]string, riders)
	var wg sync.WaitGroup
	for i := 0; i < riders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ids[i] = request(t, s, fmt.Sprintf("rider%d", i)).ID
		}(i)
	}
	wg.Wait()
	s.svc.Wait()

	assigned := 0
	for _, id := range ids {
		r, _ := s.svc.GetRide(id)
		switch r.Status {
		case domain.StatusDriverAssigned:
			assigned++
		case domain.StatusNoDriverFound:
		default:
			t.Fatalf("unexpected status %s", r.Status)
		}
	}
	if assigned != 1 {
		t.Fatalf("driver assigned to %d rides", assigned)
	}
}

func TestIdempotentRetry(t *testing.T) {
	s := newSystem(t, 200*time.Millisecond)
	s.driverBot("d1", domain.Location{Lat: 22.5740, Lng: 88.3650}, accept)
	q, _ := s.svc.GetQuote("rider1", pickup, drop, domain.VehicleGo)

	r1, err1 := s.svc.RequestRide("rider1", q.ID, "same-key")
	r2, err2 := s.svc.RequestRide("rider1", q.ID, "same-key") // client retry
	if err1 != nil || err2 != nil || r1.ID != r2.ID {
		t.Fatalf("retry created a new ride: %v %v %v %v", r1, r2, err1, err2)
	}
}

func TestSecondActiveRideRejected(t *testing.T) {
	s := newSystem(t, 200*time.Millisecond)
	s.driverBot("d1", domain.Location{Lat: 22.5740, Lng: 88.3650}, accept)
	request(t, s, "rider1")
	q, _ := s.svc.GetQuote("rider1", pickup, drop, domain.VehicleGo)
	if _, err := s.svc.RequestRide("rider1", q.ID, "k2"); !errors.Is(err, domain.ErrActiveRideExists) {
		t.Fatalf("want ErrActiveRideExists, got %v", err)
	}
}

func TestQuoteValidation(t *testing.T) {
	s := newSystem(t, 200*time.Millisecond)
	q, _ := s.svc.GetQuote("alice", pickup, drop, domain.VehicleGo)
	if _, err := s.svc.RequestRide("mallory", q.ID, "k"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("using someone else's quote: %v", err)
	}
	s.svc.Now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if _, err := s.svc.RequestRide("alice", q.ID, "k"); !errors.Is(err, domain.ErrQuoteExpired) {
		t.Fatalf("expired quote: %v", err)
	}
}

func TestCancelWhileOfferPending(t *testing.T) {
	s := newSystem(t, 2*time.Second)
	var offered atomic.Bool
	s.driverBot("d1", domain.Location{Lat: 22.5740, Lng: 88.3650}, func(domain.Offer) bool {
		offered.Store(true)
		select {} // driver never answers
	})
	r := request(t, s, "rider1")
	for !offered.Load() {
		time.Sleep(time.Millisecond)
	}
	if _, err := s.svc.CancelRide("rider1", r.ID, "changed mind"); err != nil {
		t.Fatal(err)
	}
	s.svc.Wait()
	if st := s.ds.Get("d1"); st != domain.DriverAvailable {
		t.Fatalf("driver stuck in %s after rider cancel", st)
	}
	waitStatus(t, s.svc, r.ID, domain.StatusCancelled)
}

func TestDriverCancelRedispatches(t *testing.T) {
	s := newSystem(t, 200*time.Millisecond)
	s.driverBot("flaky", domain.Location{Lat: 22.5728, Lng: 88.3641}, accept)
	r := waitStatus(t, s.svc, request(t, s, "rider1").ID, domain.StatusDriverAssigned)

	s.driverBot("backup", domain.Location{Lat: 22.5790, Lng: 88.3690}, accept)
	if _, err := s.svc.DriverCancel("flaky", r.ID); err != nil {
		t.Fatal(err)
	}
	r = waitStatus(t, s.svc, r.ID, domain.StatusDriverAssigned)
	if r.DriverID == "" {
		t.Fatal("no driver after re-dispatch")
	}
}
