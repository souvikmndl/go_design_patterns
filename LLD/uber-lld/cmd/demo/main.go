// Demo: wires the system with in-memory adapters and plays one ride end to end
// in Kolkata — nearest driver declines, next one accepts, trip completes.
package main

import (
	"fmt"
	"time"

	"github.com/souvik/uber-lld/domain"
	"github.com/souvik/uber-lld/driverstate"
	"github.com/souvik/uber-lld/fare"
	"github.com/souvik/uber-lld/location"
	"github.com/souvik/uber-lld/matching"
	"github.com/souvik/uber-lld/notify"
	"github.com/souvik/uber-lld/repository"
	"github.com/souvik/uber-lld/service"
)

func main() {
	eta := fare.StraightLineETA{AvgSpeedKmph: 20, DetourFactor: 1.35}
	idx := location.NewGridIndex(0.01)
	ds := driverstate.NewInMemory()
	notifier := notify.NewChannelNotifier()
	events := &notify.FanOutPublisher{}
	events.Subscribe(func(e notify.RideEvent) {
		fmt.Printf("  [event] %-16s ride=%s status=%s driver=%q\n", e.Type, e.Ride.ID, e.Ride.Status, e.Ride.DriverID)
	})

	disp := matching.NewDispatcher(idx, ds, notifier, matching.ETARanker{ETA: eta},
		matching.Config{SearchRadiiKm: []float64{2, 4, 7}, CandidatesPerSearch: 10,
			OfferTimeout: 500 * time.Millisecond, MaxOffers: 5},
		func() string { return service.NewID("off") }, time.Now)

	svc := service.New(service.Deps{
		Rides: repository.NewInMemoryRides(), Quotes: repository.NewInMemoryQuotes(),
		Idempotency: repository.NewInMemoryIdempotency(),
		Pricing:     fare.NewCalculator(fare.DefaultRateCards(), fare.FlatSurge(1.2), eta),
		Index:       idx, DriverState: ds, Dispatcher: disp, Events: events,
	}, service.Config{QuoteTTL: 2 * time.Minute, MatchingDeadline: 30 * time.Second})

	// Drivers come online around Park Street.
	drivers := []struct {
		d      domain.Driver
		loc    domain.Location
		accept bool
	}{
		{domain.Driver{ID: "drv_amit", Name: "Amit", Vehicle: domain.VehicleGo, Rating: 4.9}, domain.Location{Lat: 22.5530, Lng: 88.3520}, false},
		{domain.Driver{ID: "drv_rina", Name: "Rina", Vehicle: domain.VehicleGo, Rating: 4.7}, domain.Location{Lat: 22.5600, Lng: 88.3600}, true},
		{domain.Driver{ID: "drv_xl", Name: "Sanjay", Vehicle: domain.VehicleXL, Rating: 4.8}, domain.Location{Lat: 22.5525, Lng: 88.3515}, true},
	}
	for _, dr := range drivers {
		dr := dr
		inbox := notifier.Register(dr.d.ID)
		svc.GoOnline(dr.d, dr.loc)
		go func() {
			for o := range inbox {
				fmt.Printf("  [driver %s] offer %s: pickup ETA %s, fare ₹%.2f -> accept=%v\n",
					dr.d.Name, o.ID, o.ETA.Round(time.Second), float64(o.Fare)/100, dr.accept)
				time.Sleep(100 * time.Millisecond)
				_ = svc.RespondToOffer(dr.d.ID, o.ID, dr.accept)
			}
		}()
	}

	pickup := domain.Location{Lat: 22.5535, Lng: 88.3525} // Park Street
	drop := domain.Location{Lat: 22.6420, Lng: 88.4312}   // Airport

	fmt.Println("1) Rider asks for a quote")
	q, _ := svc.GetQuote("rider_souvik", pickup, drop, domain.VehicleGo)
	fmt.Printf("  quote %s: %.1f km, surge %.1fx, fare ₹%.2f (valid till %s)\n",
		q.ID, q.DistanceKm, q.SurgeMultiplier, float64(q.Fare)/100, q.ExpiresAt.Format("15:04:05"))

	fmt.Println("2) Rider requests the ride (and the app retries the same request)")
	r, _ := svc.RequestRide("rider_souvik", q.ID, "idem-123")
	r2, _ := svc.RequestRide("rider_souvik", q.ID, "idem-123")
	fmt.Printf("  ride %s status=%s | retry returned same ride: %v\n", r.ID, r.Status, r.ID == r2.ID)

	fmt.Println("3) Dispatch: nearest UBER_GO (Amit) declines, next (Rina) accepts; XL driver ignored")
	for {
		cur, _ := svc.GetRide(r.ID)
		if cur.Status != domain.StatusMatching {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	cur, _ := svc.GetRide(r.ID)
	fmt.Println("4) Trip lifecycle")
	svc.MarkArrived(cur.DriverID, r.ID)
	svc.StartTrip(cur.DriverID, r.ID)
	svc.CompleteTrip(cur.DriverID, r.ID)
	fmt.Printf("  driver %s status after trip: %s\n", cur.DriverID, ds.Get(cur.DriverID))
	svc.Wait()
}
