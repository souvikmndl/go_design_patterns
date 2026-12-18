// Package notify abstracts push channels. Production: drivers hold a persistent
// WebSocket/gRPC stream to a gateway; offers are routed to the gateway node that
// owns the driver's connection (Uber's RAMEN). Rider updates go the same way plus
// APNs/FCM as a fallback when the app is backgrounded.
package notify

import (
	"sync"

	"github.com/souvik/uber-lld/domain"
)

type DriverNotifier interface {
	SendOffer(o domain.Offer) error
	CancelOffer(driverID, offerID string)
}

type EventType string

const (
	EventRideRequested  EventType = "RIDE_REQUESTED"
	EventDriverAssigned EventType = "DRIVER_ASSIGNED"
	EventDriverArrived  EventType = "DRIVER_ARRIVED"
	EventTripStarted    EventType = "TRIP_STARTED"
	EventTripCompleted  EventType = "TRIP_COMPLETED"
	EventRideCancelled  EventType = "RIDE_CANCELLED"
	EventNoDriverFound  EventType = "NO_DRIVER_FOUND"
)

type RideEvent struct {
	Type EventType
	Ride domain.Ride
}

// EventPublisher is the Observer hook. Subscribers: rider push, billing,
// analytics, surge pricing. Production: Kafka topic keyed by rideID (ordering
// per ride), written via transactional outbox so DB + event can't diverge.
type EventPublisher interface {
	Publish(e RideEvent)
}

// ChannelNotifier delivers offers to per-driver Go channels (simulates sockets).
type ChannelNotifier struct {
	mu    sync.RWMutex
	inbox map[string]chan domain.Offer
}

func NewChannelNotifier() *ChannelNotifier {
	return &ChannelNotifier{inbox: map[string]chan domain.Offer{}}
}

func (n *ChannelNotifier) Register(driverID string) <-chan domain.Offer {
	n.mu.Lock()
	defer n.mu.Unlock()
	ch := make(chan domain.Offer, 4)
	n.inbox[driverID] = ch
	return ch
}

func (n *ChannelNotifier) SendOffer(o domain.Offer) error {
	n.mu.RLock()
	ch, ok := n.inbox[o.DriverID]
	n.mu.RUnlock()
	if !ok {
		return domain.ErrDriverNotOnline
	}
	select {
	case ch <- o:
		return nil
	default:
		return domain.ErrDriverNotOnline // inbox full = unhealthy connection
	}
}

func (n *ChannelNotifier) CancelOffer(string, string) {}

// FanOutPublisher calls every subscriber synchronously (fine for a demo).
type FanOutPublisher struct {
	mu   sync.RWMutex
	subs []func(RideEvent)
}

func (p *FanOutPublisher) Subscribe(f func(RideEvent)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.subs = append(p.subs, f)
}

func (p *FanOutPublisher) Publish(e RideEvent) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, s := range p.subs {
		s(e)
	}
}
