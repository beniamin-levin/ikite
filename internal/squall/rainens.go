package squall

import (
	"math"
	"sort"
	"time"
)

// ---- finer rain motion ----
//
// MeasureMotion lines two frames up in whole pixels (~0.5 km). Over the 5 min
// between IMS frames a shower at 58 km/h moves ~9 px, so one pixel sideways
// turns the heading by ~6°: on 30 Nov 2026 the IMS motion jumped between 13°,
// 18° and 24° (2, 3 and 4 px east for 9 px north), and with showers running
// along the coast that decided hit or miss. FineMotion measures over ~20 min
// and to a fraction of a pixel.

const (
	// The baseline FineMotion prefers: the oldest frame 14–26 min back.
	fineMinBaseMin, fineMaxBaseMin = 14, 26
	// fineMaxPts: rain points used to line frames up (an even sample).
	fineMaxPts = 4000
)

// timedGrid is a frame and its time.
type timedGrid struct {
	At time.Time
	G  *Grid
}

// motionPoints lists up to maxPts of g's rain pixels at or above minDBZ within
// the scan range, evenly sampled.
func motionPoints(g *Grid, geo Geometry, minDBZ, maxPts int) [][2]int {
	rangePx := (scanRangeKm + 30) / geo.KmPerPx
	var pts [][2]int
	for _, i := range g.rainIdx() {
		x, y := int(i)%g.W, int(i)/g.W
		if int(g.DBZ[i]) < minDBZ || math.Hypot(float64(x)-geo.TX, float64(y)-geo.TY) > rangePx {
			continue
		}
		pts = append(pts, [2]int{x, y})
	}
	if len(pts) <= maxPts {
		return pts
	}
	out := make([][2]int, 0, maxPts)
	step := float64(len(pts)) / float64(maxPts)
	for k := 0; k < maxPts; k++ {
		out = append(out, pts[int(float64(k)*step)])
	}
	return out
}

// parabolic is the offset (-0.5..0.5) of the peak of a parabola through
// (-1, a), (0, b), (1, c).
func parabolic(a, b, c float64) float64 {
	d := a - 2*b + c
	if d >= 0 {
		return 0
	}
	return math.Max(-0.5, math.Min(0.5, 0.5*(a-c)/d))
}

// FineMotion measures the motion from old to cur (dtMin apart) near guess,
// to a fraction of a pixel. Not OK when the rain does not line up well or the
// best shift is at the edge of the search (the guess was off).
func FineMotion(old, cur *Grid, geo Geometry, dtMin float64, guess Motion, minDBZ int) Motion {
	if old == nil || cur == nil || dtMin <= 0 || !guess.OK {
		return Motion{}
	}
	pts := motionPoints(old, geo, minDBZ, fineMaxPts)
	if len(pts) < minMotionPx {
		return Motion{}
	}
	gx, gy := guess.VE*dtMin/geo.KmPerPx, -guess.VN*dtMin/geo.KmPerPx
	cx, cy := int(math.Round(gx)), int(math.Round(gy))
	w := int(math.Ceil(3 + 0.3*math.Hypot(gx, gy)))
	score := func(sx, sy int) int {
		n := 0
		for _, p := range pts {
			if cur.At(p[0]+sx, p[1]+sy) >= minDBZ {
				n++
			}
		}
		return n
	}
	best, bx, by := -1, cx, cy
	for sy := cy - w; sy <= cy+w; sy++ {
		for sx := cx - w; sx <= cx+w; sx++ {
			sc := score(sx, sy)
			// Ties: the shift nearest the guess.
			if sc > best || (sc == best && math.Hypot(float64(sx)-gx, float64(sy)-gy) < math.Hypot(float64(bx)-gx, float64(by)-gy)) {
				best, bx, by = sc, sx, sy
			}
		}
	}
	overlap := float64(best) / float64(len(pts))
	if overlap < minOverlap || bx == cx-w || bx == cx+w || by == cy-w || by == cy+w {
		return Motion{Overlap: overlap}
	}
	b := float64(best)
	fx := float64(bx) + parabolic(float64(score(bx-1, by)), b, float64(score(bx+1, by)))
	fy := float64(by) + parabolic(float64(score(bx, by-1)), b, float64(score(bx, by+1)))
	ve := fx * geo.KmPerPx / dtMin
	vn := -fy * geo.KmPerPx / dtMin
	heading := math.Mod(math.Atan2(ve, vn)*180/math.Pi+360, 360)
	return Motion{OK: true, VE: ve, VN: vn, SpeedKmh: math.Hypot(ve, vn) * 60, HeadingDeg: heading, Overlap: overlap}
}

// baseRainMotion is the rain motion the live rule has used: the 25 dBZ
// field's, else the drift of the lighter rain. dbz says which.
func baseRainMotion(prev, cur *Grid, geo Geometry, dtMin float64) (Motion, int) {
	if m := measureMotionAt(prev, cur, geo, dtMin, motionDBZ); m.OK {
		return m, motionDBZ
	}
	return measureMotionAt(prev, cur, geo, dtMin, rainMotionDBZ), rainMotionDBZ
}

// RainMotionFine is the rain motion of the newest frame in hist (oldest
// first): the last pair's motion, re-measured over the longest baseline of
// 14–26 min and to a fraction of a pixel; failing that over the last pair to a
// fraction of a pixel; failing that the last pair's.
func RainMotionFine(hist []timedGrid, geo Geometry) Motion {
	n := len(hist)
	if n < 2 {
		return Motion{}
	}
	cur, prev := hist[n-1], hist[n-2]
	dt := cur.At.Sub(prev.At).Minutes()
	if cur.G == nil || prev.G == nil || dt <= 0 || dt > 20 {
		return Motion{}
	}
	base, dbz := baseRainMotion(prev.G, cur.G, geo, dt)
	if !base.OK {
		return base
	}
	for i := 0; i < n-2; i++ {
		d := cur.At.Sub(hist[i].At).Minutes()
		if d > fineMaxBaseMin || d < fineMinBaseMin || hist[i].G == nil {
			continue
		}
		if m := FineMotion(hist[i].G, cur.G, geo, d, base, dbz); m.OK {
			return m
		}
		break
	}
	if m := FineMotion(prev.G, cur.G, geo, dt, base, dbz); m.OK {
		return m
	}
	return base
}

// ---- motion ensemble ----
//
// One motion and a small disk make the forecast a hit-or-miss switch: with
// showers moving along the coast a few degrees decide it, and the forecast
// flickers frame to frame. The ensemble follows the rain back along 21 motions
// round the measured one (heading ± HeadDeg, speed ± SpeedFrac); the share of
// them that bring rain is the chance of rain.

// EnsSpread is how far the ensemble's motions spread round the measured one.
type EnsSpread struct {
	HeadDeg, SpeedFrac float64
}

var (
	ensHead  = [...]float64{-1, -2.0 / 3, -1.0 / 3, 0, 1.0 / 3, 2.0 / 3, 1}
	ensSpeed = [...]float64{-1, 0, 1}
)

const ensN = len(ensHead) * len(ensSpeed)

// turned is mo turned clockwise by deg and its speed times f.
func turned(mo Motion, deg, f float64) Motion {
	r := deg * math.Pi / 180
	ve := (mo.VE*math.Cos(r) + mo.VN*math.Sin(r)) * f
	vn := (-mo.VE*math.Sin(r) + mo.VN*math.Cos(r)) * f
	h := math.Mod(math.Atan2(ve, vn)*180/math.Pi+360, 360)
	return Motion{OK: mo.OK, VE: ve, VN: vn, SpeedKmh: math.Hypot(ve, vn) * 60, HeadingDeg: h, Overlap: mo.Overlap}
}

// ensMotions are the ensemble's motions; the middle one is mo.
func ensMotions(mo Motion, sp EnsSpread) [ensN]Motion {
	var out [ensN]Motion
	k := 0
	for _, s := range ensSpeed {
		for _, h := range ensHead {
			out[k] = turned(mo, h*sp.HeadDeg, 1+s*sp.SpeedFrac)
			k++
		}
	}
	return out
}

// ensETAs is, for each ensemble motion, the first time (minutes from the
// frame, steps of rainStepMin) rain of dbz covers minFrac of the disk, within
// maxMin; -1 for none.
func ensETAs(g *Grid, mo Motion, sp EnsSpread, dbz int, radiusKm, minFrac float64, geo Geometry, maxMin int) [ensN]float32 {
	var out [ensN]float32
	for i := range out {
		out[i] = -1
	}
	if g == nil || !mo.OK {
		return out
	}
	disk := diskOffsets(radiusKm / geo.KmPerPx)
	need := int(math.Ceil(minFrac * float64(len(disk))))
	if need < 1 {
		need = 1
	}
	for i, m := range ensMotions(mo, sp) {
		for k := 0; k*rainStepMin <= maxMin; k++ {
			e, n := upstream(m, float64(k*rainStepMin))
			cx := int(math.Round(geo.TX + e/geo.KmPerPx))
			cy := int(math.Round(geo.TY - n/geo.KmPerPx))
			wet := 0
			for _, o := range disk {
				if g.At(cx+o[0], cy+o[1]) >= dbz {
					wet++
					if wet >= need {
						break
					}
				}
			}
			if wet >= need {
				out[i] = float32(k * rainStepMin)
				break
			}
		}
	}
	return out
}

// ensChance reads the ensemble lagMin after its scan: the share of motions
// bringing rain within the next trigMin, and the median arrival of those
// (minutes from now, 0 when overdue).
func ensChance(etas [ensN]float32, lagMin, trigMin float64) (p, eta float64) {
	var hits []float64
	for _, e := range etas {
		if e > 0 && float64(e) <= lagMin+trigMin {
			hits = append(hits, math.Max(0, float64(e)-lagMin))
		}
	}
	if len(hits) == 0 {
		return 0, -1
	}
	sort.Float64s(hits)
	return float64(len(hits)) / float64(ensN), hits[len(hits)/2]
}
