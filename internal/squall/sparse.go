package squall

import (
	"math"
	"sync"
)

// SparseGrid is a radar frame kept for replays: only the pixels at or above
// a threshold, in row-major order. A full 512×512 grid is 256 KB, and a replay
// over the whole archive holds thousands of frames at once, which is more than
// the server's memory. The rain that analysis can look at is a few percent of
// the tile, so this keeps replays at a few tens of MB.
type SparseGrid struct {
	W, H int
	idx  []int32
	dbz  []int8
}

// Sparse keeps the pixels of g at or above minDBZ.
func (g *Grid) Sparse(minDBZ int) *SparseGrid {
	s := &SparseGrid{W: g.W, H: g.H}
	n := 0
	for _, i := range g.rainIdx() {
		if int(g.DBZ[i]) >= minDBZ {
			n++
		}
	}
	s.idx, s.dbz = make([]int32, 0, n), make([]int8, 0, n)
	for _, i := range g.rainIdx() {
		if d := g.DBZ[i]; int(d) >= minDBZ {
			s.idx = append(s.idx, i)
			s.dbz = append(s.dbz, d)
		}
	}
	return s
}

// scratchFree holds full-size grids to expand sparse frames into, so a replay
// reuses a few 256 KB buffers instead of allocating one per analysis. Not a
// sync.Pool: that empties at every GC.
var (
	scratchMu   sync.Mutex
	scratchFree []*Grid
)

func getScratch(w, h int) *Grid {
	scratchMu.Lock()
	defer scratchMu.Unlock()
	for k := len(scratchFree) - 1; k >= 0; k-- {
		if g := scratchFree[k]; g.W == w && g.H == h {
			scratchFree = append(scratchFree[:k], scratchFree[k+1:]...)
			return g
		}
	}
	return &Grid{W: w, H: h, DBZ: make([]int8, w*h)}
}

func putScratch(g *Grid) {
	scratchMu.Lock()
	defer scratchMu.Unlock()
	if len(scratchFree) < 4 {
		scratchFree = append(scratchFree, g)
	}
}

// Analyse expands the frame into a scratch grid and analyses it. The result
// matches Analyse on the full grid for every p.DBZ at or above the threshold
// the frame was made with (cells only ever start and grow at p.DBZ or more).
func (s *SparseGrid) Analyse(mo Motion, p Params, geo Geometry) Scan {
	g := getScratch(s.W, s.H)
	for k, i := range s.idx {
		g.DBZ[i] = s.dbz[k]
	}
	g.rain = s.idx
	sc := Analyse(g, mo, p, geo)
	for _, i := range s.idx {
		g.DBZ[i] = 0
	}
	g.rain = nil
	putScratch(g)
	return sc
}

// storedMotion rebuilds a frame's motion from its stored speed and heading,
// which the live run measured when the frame came in.
func storedMotion(speedKmh, headingDeg float64) Motion {
	rad := headingDeg * math.Pi / 180
	v := speedKmh / 60
	return Motion{OK: true, VE: v * math.Sin(rad), VN: v * math.Cos(rad), SpeedKmh: speedKmh, HeadingDeg: headingDeg}
}
