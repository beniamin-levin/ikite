package squall

import (
	"math"
	"strings"
	"testing"
	"time"
)

// eastward is rain drifting east at 30 km/h, as on 6 Nov 2026.
var eastward = storedMotion(30, 90)

func TestRainNowcastProjectsArrival(t *testing.T) {
	geo := GeometryFor(KiryatHaim)
	c := RainNowcast(cellAt(-20, 0), eastward, DefaultRainRule(), geo)
	// The shower's edge is ~16 km west; 30% of a 3 km disk around the spot
	// is wet ~14 km of travel later, at 0.5 km/min.
	if c.ETAMin < 24 || c.ETAMin > 36 {
		t.Fatalf("eta %.0f min, want ~30", c.ETAMin)
	}
	if c.Raining() || c.MaxDBZ < 28 {
		t.Fatalf("cast %+v", c)
	}
	if math.Abs(c.DistKm-c.ETAMin*0.5) > 0.5 || compass(c.BearingDeg) != "W" {
		t.Fatalf("rain now %.1f km %s, want %.0f km W", c.DistKm, compass(c.BearingDeg), c.ETAMin*0.5)
	}
	msg := rainMessage(c, 28, at(16, 20, 0), KiryatHaim)
	for _, want := range []string{"Rain expected at Kiryat Haim in ~28 min (around 16:48)", "km W", "toward E at 30 km/h (16 kt)"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
}

func TestRainNowcastNoRainComing(t *testing.T) {
	geo := GeometryFor(KiryatHaim)
	r := DefaultRainRule()
	if c := RainNowcast(cellAt(-20, 0), storedMotion(30, 270), r, geo); c.ETAMin != -1 {
		t.Fatalf("rain moving away: eta %.0f, want -1", c.ETAMin)
	}
	if c := RainNowcast(cellAt(-20, 0), Motion{}, r, geo); c.ETAMin != -1 {
		t.Fatalf("no motion: eta %.0f, want -1", c.ETAMin)
	}
	if c := RainNowcast(cellAt(0, 1), eastward, r, geo); !c.Raining() {
		t.Fatalf("rain over the spot: %+v", c)
	}
	if _, ok := RainAlert(RainNowcast(cellAt(0, 1), eastward, r, geo), at(16, 0, 0), at(16, 1, 0), r, true); ok {
		t.Fatal("alerted while it is already raining")
	}
}

func TestRainMotionTracksLightRain(t *testing.T) {
	geo := GeometryFor(KiryatHaim)
	light := func(eastKm float64) *Grid {
		g := emptyGrid()
		cx, cy := geo.TX+eastKm/geo.KmPerPx, geo.TY
		for y := int(cy) - 12; y <= int(cy)+12; y++ {
			for x := int(cx) - 12; x <= int(cx)+12; x++ {
				g.DBZ[y*g.W+x] = 18
			}
		}
		return g
	}
	prev, cur := light(-30), light(-25)
	if MeasureMotion(prev, cur, geo, 10).OK {
		t.Fatal("squall motion should not see 18 dBZ rain")
	}
	mo := rainMotion(Motion{}, prev, cur, geo, 10)
	if !mo.OK || math.Abs(mo.SpeedKmh-30) > 4 || compass(mo.HeadingDeg) != "E" {
		t.Fatalf("light-rain motion %+v, want ~30 km/h toward E", mo)
	}
}

func TestRainOnsets(t *testing.T) {
	g := []GaugeRain{{At: at(10, 0, 0), MM: 0}, {At: at(10, 10, 0), MM: 0.2}, {At: at(10, 20, 0), MM: 0}, {At: at(11, 30, 0), MM: 0.1}, {At: at(14, 0, 0), MM: 0.3}}
	got := rainOnsets(g)
	if len(got) != 2 || !got[0].Equal(at(10, 0, 0)) || !got[1].Equal(at(13, 50, 0)) {
		t.Fatalf("onsets %v", got)
	}
}

// showerFrames replays a shower drifting east over the spot, frames every
// 10 min from 15:00, the shower 40 km west at the first.
func showerFrames(geo Geometry) []rainFrame {
	var out []rainFrame
	for k := 0; k <= 12; k++ {
		ft := at(15, 0, 0).Add(time.Duration(k*10) * time.Minute)
		g := cellAt(-40+5*float64(k), 0)
		out = append(out, rainFrame{FrameAt: ft, AvailAt: ft.Add(time.Minute), curves: rainCurves(g, eastward, geo)})
	}
	return out
}

func TestSimulateRainWarnsOncePerSpell(t *testing.T) {
	geo := GeometryFor(KiryatHaim)
	r := DefaultRainRule()
	frames := showerFrames(geo)
	alerts := simulateRain(frames, r)
	if len(alerts) != 1 {
		t.Fatalf("%d alerts, want 1: %+v", len(alerts), alerts)
	}
	// The shower covers the spot around 15:00 + (40-5)/0.5 = 16:10.
	gauge := []GaugeRain{{At: at(16, 10, 0), MM: 0}, {At: at(16, 20, 0), MM: 1.2}, {At: at(16, 30, 0), MM: 0.4}}
	sc := scoreRain(alerts, gauge, r)
	if sc.Onsets != 1 || sc.Warned != 1 || sc.FalseAlarms != 0 || sc.Leads[0] < 20 {
		t.Fatalf("score %s", sc)
	}
	// The gauge stayed dry: a false alarm.
	if sc := scoreRain(alerts, nil, r); sc.FalseAlarms != 1 || sc.Onsets != 0 {
		t.Fatalf("dry gauge: %s", sc)
	}
	// A frame with no curves (dry) never alerts.
	if a := simulateRain([]rainFrame{{FrameAt: at(15, 0, 0), AvailAt: at(15, 1, 0)}}, r); len(a) != 0 {
		t.Fatalf("dry frame alerted: %+v", a)
	}
}

func TestRainAlertHours(t *testing.T) {
	for h, want := range map[int]bool{6: false, 7: true, 18: true, 20: true, 21: false} {
		if got := rainHour(at(h, 30, 0)); got != want {
			t.Errorf("rainHour(%02d:30) = %v, want %v", h, got, want)
		}
	}
	for h, want := range map[int]bool{6: false, 7: true, 18: true, 19: false} {
		if got := alertHour(at(h, 30, 0)); got != want {
			t.Errorf("alertHour(%02d:30) = %v, want %v", h, got, want)
		}
	}
}

func TestRainAlertNeedsConfirmation(t *testing.T) {
	r := DefaultRainRule()
	c := RainCast{ETAMin: 30}
	if _, ok := RainAlert(c, at(16, 10, 0), at(16, 11, 0), r, false); ok {
		t.Fatal("alerted on a single frame")
	}
	if _, ok := RainAlert(c, at(16, 10, 0), at(16, 11, 0), r, confirms(at(16, 0, 0), 42, at(16, 10, 0), 30)); !ok {
		t.Fatal("no alert on two agreeing frames")
	}
	for _, prev := range []float64{-1, 0, 90} {
		if confirms(at(16, 0, 0), prev, at(16, 10, 0), 30) {
			t.Errorf("previous forecast %.0f confirmed 30 min ten minutes later", prev)
		}
	}
	if confirms(at(15, 30, 0), 40, at(16, 10, 0), 30) {
		t.Error("a 40-minute-old frame confirmed")
	}
}

func TestFrontPathUsesStormMotion(t *testing.T) {
	st, bg := Upwind[1], Upwind[0]
	gust := &Confirmation{Loc: "st", Name: "Shavei Tzion", Wind: 17, Gust: 28, Dir: 276}
	// 6 Nov 2026 17:10: Shavei Tzion gusted 28 kt from W while the radar had
	// the storm moving toward ENE at 26 km/h. The front went inland, north of
	// Kiryat Haim, which stayed calm.
	if fp := frontPath(st, gust, storedMotion(26, 65), KiryatHaim); !fp.Known || !fp.FromRadar || fp.Hits {
		t.Fatalf("ENE storm through Shavei Tzion: %+v, want a miss", fp)
	}
	// The same front moving south reaches Kiryat Haim, 17 km away, in ~34 min.
	fp := frontPath(st, gust, storedMotion(30, 180), KiryatHaim)
	if !fp.Hits || fp.ETAMin < 30 || fp.ETAMin > 38 {
		t.Fatalf("southward front: %+v, want a hit in ~34 min", fp)
	}
	msg := stationMessage(gust, fp, at(17, 10, 0), KiryatHaim)
	if !strings.Contains(msg, "moving toward S at 30 km/h (16 kt)") || !strings.Contains(msg, "Kiryat Haim in ~34 min") {
		t.Errorf("message:\n%s", msg)
	}
	// From Bat Galim, across the bay, an ENE storm comes straight over.
	if fp := frontPath(bg, nil, storedMotion(26, 65), KiryatHaim); !fp.Hits || fp.ETAMin < 12 || fp.ETAMin > 22 {
		t.Fatalf("Bat Galim front: %+v", fp)
	}
	// No radar motion: the station's wind says where the outflow goes.
	if fp := frontPath(st, gust, Motion{}, KiryatHaim); !fp.Known || fp.FromRadar || fp.Hits {
		t.Fatalf("W wind at Shavei Tzion: %+v, want a miss", fp)
	}
	nw := *gust
	nw.Dir = 330
	if fp := frontPath(st, &nw, Motion{}, KiryatHaim); !fp.Hits {
		t.Fatalf("NNW wind at Shavei Tzion: %+v, want a hit", fp)
	}
}
