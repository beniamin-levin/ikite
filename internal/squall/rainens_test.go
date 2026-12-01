package squall

import (
	"math"
	"testing"
	"time"
)

// blobs paints smooth showers centred at (cx+dx, cy+dy) for each centre, so a
// fractional shift moves the rain by a fraction of a pixel.
func blobs(centres [][2]float64, dx, dy float64) *Grid {
	g := emptyGrid()
	for y := 0; y < g.H; y++ {
		for x := 0; x < g.W; x++ {
			v := 0.0
			for _, c := range centres {
				r2 := math.Pow(float64(x)-c[0]-dx, 2) + math.Pow(float64(y)-c[1]-dy, 2)
				v = math.Max(v, 45*math.Exp(-r2/(2*12*12)))
			}
			if v >= 10 {
				g.DBZ[y*g.W+x] = int8(v)
			}
		}
	}
	return g
}

func TestFineMotionSubPixelHeading(t *testing.T) {
	geo := GeometryFor(KiryatHaim)
	cs := [][2]float64{{150, 300}, {200, 360}, {120, 400}, {230, 280}}
	// 58 km/h toward 18° for 20 min: 19.3 km → 37.6 px; east 11.6 px, north 35.8 px.
	head, km := 18.0, 58.0/60*20
	dx := km * math.Sin(head*math.Pi/180) / geo.KmPerPx
	dy := -km * math.Cos(head*math.Pi/180) / geo.KmPerPx
	old, cur := blobs(cs, 0, 0), blobs(cs, dx, dy)
	guess := storedMotion(55, 25) // the whole-pixel pair motion, 7° off
	m := FineMotion(old, cur, geo, 20, guess, 25)
	if !m.OK {
		t.Fatalf("no motion: %+v", m)
	}
	if math.Abs(m.HeadingDeg-head) > 1.5 || math.Abs(m.SpeedKmh-58) > 2 {
		t.Fatalf("got %.1f° %.1f km/h, want %.0f° 58 km/h", m.HeadingDeg, m.SpeedKmh, head)
	}
}

func TestRainMotionFineUsesLongBaseline(t *testing.T) {
	geo := GeometryFor(KiryatHaim)
	cs := [][2]float64{{150, 300}, {200, 360}, {120, 400}, {230, 280}}
	head, v := 18.0, 58.0/60 // km/min
	at := func(min float64) timedGrid {
		km := v * min
		return timedGrid{
			At: time.Date(2026, 11, 30, 21, 0, 0, 0, time.UTC).Add(time.Duration(min) * time.Minute),
			G:  blobs(cs, km*math.Sin(head*math.Pi/180)/geo.KmPerPx, -km*math.Cos(head*math.Pi/180)/geo.KmPerPx),
		}
	}
	hist := []timedGrid{at(0), at(5), at(10), at(15), at(20)}
	m := RainMotionFine(hist, geo)
	if !m.OK || math.Abs(m.HeadingDeg-head) > 1.5 {
		t.Fatalf("got %+v, want heading %.0f°", m, head)
	}
}

func TestTurnedAndEnsMotions(t *testing.T) {
	mo := storedMotion(60, 20)
	r := turned(mo, 15, 1.2)
	if math.Abs(r.HeadingDeg-35) > 1e-9 || math.Abs(r.SpeedKmh-72) > 1e-9 {
		t.Fatalf("turned: %.3f° %.3f km/h", r.HeadingDeg, r.SpeedKmh)
	}
	ms := ensMotions(mo, EnsSpread{HeadDeg: 15, SpeedFrac: 0.2})
	if mid := ms[ensN/2]; math.Abs(mid.HeadingDeg-20) > 1e-9 || math.Abs(mid.SpeedKmh-60) > 1e-9 {
		t.Fatalf("middle member is not the measured motion: %+v", mid)
	}
}

func TestEnsChance(t *testing.T) {
	var e [ensN]float32
	for i := range e {
		e[i] = -1
	}
	// 7 of 21 motions bring rain 20–32 min after the scan; read 10 min late.
	for i, v := range []float32{20, 22, 24, 26, 28, 30, 32} {
		e[i] = v
	}
	p, eta := ensChance(e, 10, 45)
	if math.Abs(p-1.0/3) > 1e-9 || eta != 16 {
		t.Fatalf("p %.3f eta %.0f, want 0.333 and 16", p, eta)
	}
	if p, _ := ensChance(e, 10, 12); math.Abs(p-2.0/21) > 1e-9 { // only 20 and 22 within 22 min of the scan
		t.Fatalf("p %.3f within 12 min, want 2/21", p)
	}
}

// The ensemble turns a near miss into a chance instead of a "no": a shower
// passing 3 km beside the spot.
func TestEnsETAsNearMiss(t *testing.T) {
	geo := GeometryFor(KiryatHaim)
	mo := storedMotion(58, 18)
	// A 2 km shower 30 min upstream, 3 km to the side of the track.
	g := emptyGrid()
	e, n := upstream(mo, 30)
	side := 3.0
	e += side * math.Cos(18*math.Pi/180)
	n -= side * math.Sin(18*math.Pi/180)
	cx, cy := geo.TX+e/geo.KmPerPx, geo.TY-n/geo.KmPerPx
	r := 2 / geo.KmPerPx
	for y := int(cy - r); y <= int(cy+r); y++ {
		for x := int(cx - r); x <= int(cx+r); x++ {
			if math.Hypot(float64(x)-cx, float64(y)-cy) <= r {
				g.DBZ[y*g.W+x] = 35
			}
		}
	}
	single := castCurve(g, mo, 15, 2, geo)
	if eta, _ := single.eta(0.3); eta >= 0 {
		t.Fatalf("the single motion should miss, got eta %.0f", eta)
	}
	p, eta := ensChance(ensETAs(g, mo, EnsSpread{HeadDeg: 15, SpeedFrac: 0.2}, 15, 2, 0.3, geo, rainMaxMin), 0, 60)
	if p <= 0 || p >= 0.7 || eta < 20 || eta > 40 {
		t.Fatalf("ensemble p %.2f eta %.0f, want a partial chance ~30 min out", p, eta)
	}
}
