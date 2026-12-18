// Package location provides the "who is near me" index.
//
// Production: drivers ping every ~4s; positions live in an in-memory geo index
// sharded by H3 cell (Uber built H3 because hexagons have uniform neighbour
// distance, unlike geohash squares whose diagonal neighbours are ~1.4x farther).
// Redis GEO (GEOSEARCH) is a common alternative. Here we use a fixed lat/lng grid
// with ring expansion, which has the same shape as an H3 k-ring query.
package location

import (
	"math"
	"sort"
	"sync"

	"github.com/souvik/uber-lld/domain"
)

type Candidate struct {
	DriverID   string
	Location   domain.Location
	DistanceKm float64
}

// Index is the abstraction the matcher depends on — swap in Redis/H3 without
// touching dispatch logic.
type Index interface {
	Upsert(driverID string, v domain.VehicleType, loc domain.Location)
	Remove(driverID string)
	Nearby(loc domain.Location, radiusKm float64, v domain.VehicleType, limit int) []Candidate
	Get(driverID string) (domain.Location, bool)
}

type cellKey struct{ x, y int }

type entry struct {
	loc     domain.Location
	vehicle domain.VehicleType
	cell    cellKey
}

// GridIndex buckets drivers into ~1.1km cells (0.01°). Writes (location pings)
// dominate reads, so production shards the index by cell/city to spread lock
// contention. A single RWMutex keeps this example readable.
type GridIndex struct {
	mu      sync.RWMutex
	cellDeg float64
	cells   map[cellKey]map[string]struct{}
	drivers map[string]entry
}

func NewGridIndex(cellDeg float64) *GridIndex {
	return &GridIndex{
		cellDeg: cellDeg,
		cells:   make(map[cellKey]map[string]struct{}),
		drivers: make(map[string]entry),
	}
}

func (g *GridIndex) keyFor(l domain.Location) cellKey {
	return cellKey{int(math.Floor(l.Lat / g.cellDeg)), int(math.Floor(l.Lng / g.cellDeg))}
}

func (g *GridIndex) Upsert(id string, v domain.VehicleType, loc domain.Location) {
	g.mu.Lock()
	defer g.mu.Unlock()
	k := g.keyFor(loc)
	if old, ok := g.drivers[id]; ok && old.cell != k {
		delete(g.cells[old.cell], id)
	}
	if g.cells[k] == nil {
		g.cells[k] = make(map[string]struct{})
	}
	g.cells[k][id] = struct{}{}
	g.drivers[id] = entry{loc: loc, vehicle: v, cell: k}
}

func (g *GridIndex) Remove(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if e, ok := g.drivers[id]; ok {
		delete(g.cells[e.cell], id)
		delete(g.drivers, id)
	}
}

func (g *GridIndex) Get(id string) (domain.Location, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	e, ok := g.drivers[id]
	return e.loc, ok
}

// Nearby scans the k-ring of cells covering radiusKm, then exact-filters by distance.
func (g *GridIndex) Nearby(loc domain.Location, radiusKm float64, v domain.VehicleType, limit int) []Candidate {
	cellKm := g.cellDeg * 111.0 // 1° lat ≈ 111km; lng cells are narrower, so this over-covers safely
	rings := int(math.Ceil(radiusKm / (cellKm * math.Cos(loc.Lat*math.Pi/180))))
	center := g.keyFor(loc)

	g.mu.RLock()
	var out []Candidate
	for dx := -rings; dx <= rings; dx++ {
		for dy := -rings; dy <= rings; dy++ {
			for id := range g.cells[cellKey{center.x + dx, center.y + dy}] {
				e := g.drivers[id]
				if e.vehicle != v {
					continue
				}
				if d := domain.HaversineKm(loc, e.loc); d <= radiusKm {
					out = append(out, Candidate{DriverID: id, Location: e.loc, DistanceKm: d})
				}
			}
		}
	}
	g.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool { return out[i].DistanceKm < out[j].DistanceKm })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
