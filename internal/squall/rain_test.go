package squall

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/ben/ikite-go/internal/store"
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
	for _, want := range []string{"Rain expected at Kiryat Haim around 16:48 (in ~28 min)", "until about 17:08", "Heavy rain, up to", "km W", "toward E at 30 km/h (16 kt)", "Reply with the time"} {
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
	for h, want := range map[int]bool{5: false, 6: true, 7: true, 18: true, 20: true, 21: false} {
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

// 29 Nov 2026: the 14:20 frame forecast 35 dBZ rain in 16 min; the frame
// before had none in reach, so it could not be confirmed, and heavy rain hit
// at 14:30 with no alert.
func TestRainAlertNearHeavyRainNeedsNoConfirmation(t *testing.T) {
	r := DefaultRainRule()
	heavy := RainCast{ETAMin: 16, MaxDBZ: 20, HasSpell: true, Spell: Spell{StartMin: 16, EndMin: 28, PeakDBZ: 35}}
	if eta, ok := RainAlert(heavy, at(14, 20, 0), at(14, 20, 42), r, false); !ok || eta > 16 {
		t.Fatalf("near heavy rain unconfirmed: eta %.1f ok %v, want an alert", eta, ok)
	}
	light := heavy
	light.Spell.PeakDBZ = 25
	if _, ok := RainAlert(light, at(14, 20, 0), at(14, 20, 42), r, false); ok {
		t.Error("alerted on near light rain without confirmation")
	}
	far := heavy
	far.ETAMin, far.Spell.StartMin = 40, 40
	if _, ok := RainAlert(far, at(14, 20, 0), at(14, 20, 42), r, false); ok {
		t.Error("alerted on heavy rain 40 min out without confirmation")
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

// band paints a north–south band of rain eastKm from the spot, widthKm wide.
func band(eastKm, widthKm float64, dbz int8) *Grid {
	geo := GeometryFor(KiryatHaim)
	g := emptyGrid()
	x0 := int(geo.TX + eastKm/geo.KmPerPx)
	x1 := int(geo.TX + (eastKm+widthKm)/geo.KmPerPx)
	for y := 0; y < g.H; y++ {
		for x := x0; x < x1 && x < g.W; x++ {
			if x >= 0 {
				g.DBZ[y*g.W+x] = dbz
			}
		}
	}
	return g
}

func TestRainSpellStartEndStrength(t *testing.T) {
	geo := GeometryFor(KiryatHaim)
	// A 15 km band of 30 dBZ (2.7 mm/h) from 20 to 5 km west, drifting east at
	// 30 km/h: it covers 30% of the 3 km disk ~10 min on and leaves ~35 min later.
	c := RainNowcast(band(-20, 15, 30), eastward, DefaultRainRule(), geo)
	if !c.HasSpell {
		t.Fatal("no spell")
	}
	sp := c.Spell
	if sp.StartMin < 6 || sp.StartMin > 14 || sp.EndOpen || sp.EndMin-sp.StartMin < 30 || sp.EndMin-sp.StartMin > 42 {
		t.Fatalf("spell %+v, want start ~10, ~35 min long", sp)
	}
	if math.Abs(sp.PeakMMH-2.7) > 0.1 || sp.PeakDBZ != 30 || sp.TotalMM < 1 || sp.TotalMM > 1.8 {
		t.Fatalf("strength %+v, want 2.7 mm/h peak, ~1.4 mm", sp)
	}
	if strengthWord(sp.PeakMMH) != "Moderate rain" {
		t.Fatalf("word %q", strengthWord(sp.PeakMMH))
	}
	// A band wider than the radar's 3-hour reach never ends.
	if c := RainNowcast(band(-110, 105, 30), eastward, DefaultRainRule(), geo); !c.HasSpell || !c.Spell.EndOpen {
		t.Fatalf("wide band: %+v", c.Spell)
	}
	// Raining now: start 0, the end still forecast.
	if c := RainNowcast(band(-10, 13, 30), eastward, DefaultRainRule(), geo); !c.Raining() || c.Spell.StartMin != 0 || c.Spell.EndOpen || c.Spell.EndMin < 20 || c.Spell.EndMin > 32 {
		t.Fatalf("raining now: %+v", c.Spell)
	}
	// The tuned correction stretches the times.
	if sc := c.Scaled(0.5); math.Abs(sc.ETAMin-c.ETAMin/2) > 1e-9 || math.Abs(sc.Spell.EndMin-c.Spell.EndMin/2) > 1e-9 {
		t.Fatalf("scaled %+v", sc)
	}
}

func TestRainRate(t *testing.T) {
	for dbz, want := range map[int]float64{15: 0.32, 30: 2.73, 40: 11.5, 50: 48.6} {
		if got := RainRate(dbz); math.Abs(got-want)/want > 0.03 {
			t.Errorf("RainRate(%d) = %.2f, want %.2f", dbz, got, want)
		}
	}
	if durText(42) != "~40 min" || durText(80) != "~1 h 20 min" || durText(120) != "~2 h" {
		t.Error(durText(42), durText(80), durText(120))
	}
	if mmText(0.34) != "0.3" || mmText(12.4) != "12" {
		t.Error(mmText(0.34), mmText(12.4))
	}
}

func TestParseRainReply(t *testing.T) {
	sent := at(14, 2, 0)
	cases := []struct {
		text, kind string
		at         time.Time
	}{
		{"13:45", "start", at(13, 45, 0)},
		{"started at 13.45", "start", at(13, 45, 0)},
		{"1345", "start", at(13, 45, 0)},
		{"now", "start", sent},
		{"it's raining", "start", sent},
		{"10 min ago", "start", at(13, 52, 0)},
		{"100 minutes ago", "start", at(12, 22, 0)},
		{"stopped 14:00", "end", at(14, 0, 0)},
		{"rain ended", "end", sent},
		{"no rain", "none", sent},
		{"/start", "help", time.Time{}},
		{"hello", "help", time.Time{}},
		{"status", "status", time.Time{}},
	}
	for _, c := range cases {
		r, err := ParseRainReply(c.text, sent)
		if err != nil || r.Kind != c.kind || !r.At.Equal(c.at) {
			t.Errorf("%q: %+v %v, want %s %s", c.text, r, err, c.kind, c.at.Format("15:04"))
		}
	}
	// 23:50 sent at 00:10 means yesterday.
	r, err := ParseRainReply("23:50", time.Date(2026, 10, 7, 0, 10, 0, 0, tz))
	if err != nil || !r.At.Equal(time.Date(2026, 10, 6, 23, 50, 0, 0, tz)) {
		t.Errorf("past midnight: %+v %v", r, err)
	}
	// Sent at 04:00, "15:30" is yesterday, 12.5 h back: too old to be this rain.
	if _, err := ParseRainReply("15:30", at(4, 0, 0)); err == nil {
		t.Error("15:30 sent at 04:00: want an error")
	}
}

func TestRainTuneFit(t *testing.T) {
	// 7 Nov 2026: the 13:10 frame forecast 48 min, rain came 35 min later.
	casts := []store.RainCast{
		{FrameAt: at(12, 50, 0), StartMin: ptr(72.0)},
		{FrameAt: at(13, 0, 0), StartMin: ptr(78.0)},
		{FrameAt: at(13, 10, 0), StartMin: ptr(48.0)},
		{FrameAt: at(13, 20, 0), StartMin: ptr(58.0)},
		{FrameAt: at(13, 30, 0), StartMin: ptr(64.0)},
		{FrameAt: at(13, 40, 0), StartMin: ptr(38.0)}, // under 10 min before: ignored
		{FrameAt: at(13, 0, 0)},                       // no rain forecast: ignored
	}
	r, ok := onsetRatio(at(13, 45, 0), casts)
	if !ok || math.Abs(r-0.58) > 0.01 {
		t.Fatalf("ratio %.3f %v, want 0.58", r, ok)
	}
	// A lone 0.1 mm gauge tip is no rain start; 0.2 + 0.2 mm is.
	tips := []GaugeRain{{At: at(11, 50, 0), MM: 0.1}, {At: at(15, 0, 0), MM: 0.2}, {At: at(15, 10, 0), MM: 0.2}}
	if got := tuneOnsets(tips); len(got) != 1 || !got[0].Equal(at(14, 50, 0)) {
		t.Fatalf("tune onsets %v", got)
	}
	if tr := fitScale([]float64{r}); tr.N != 1 || math.Abs(tr.K-0.834) > 0.005 {
		t.Fatalf("one report: %+v, want k ≈ 0.83 (shrunk toward 1)", tr)
	}
	if tr := fitScale([]float64{0.3, 0.3, 0.3, 0.3, 0.3, 0.3}); tr.K != rainScaleMin {
		t.Fatalf("clamp: %+v", tr)
	}
	if tr := fitScale(nil); tr.K != 1 || tr.N != 0 {
		t.Fatalf("no data: %+v", tr)
	}
	if got := ParseCurve(curveText([]float64{0, 0.04, 1.26, 3, 0, 0.01})); len(got) != 4 || got[2] != 1.3 || got[3] != 3 {
		t.Fatalf("curve %v", got)
	}
}

func TestRainStatus(t *testing.T) {
	now := at(14, 5, 0)
	if got := RainStatus(nil, now, tz); !strings.Contains(got, "No radar forecast") {
		t.Error(got)
	}
	if got := RainStatus(&store.RainCast{FrameAt: at(14, 0, 0), Scale: 1}, now, tz); !strings.Contains(got, "No rain heading") {
		t.Error(got)
	}
	c := &store.RainCast{FrameAt: at(14, 0, 0), StartMin: ptr(40.0), EndMin: ptr(100.0), PeakMMH: ptr(6.0), TotalMM: ptr(3.0), Scale: 0.5}
	got := RainStatus(c, now, tz)
	for _, want := range []string{"Rain expected around 14:20", "until about 14:50", "Moderate rain, up to 6 mm/h; about 1.5 mm"} {
		if !strings.Contains(got, want) {
			t.Errorf("status lacks %q:\n%s", want, got)
		}
	}
	if got := RainStatus(&store.RainCast{FrameAt: at(13, 0, 0)}, now, tz); !strings.Contains(got, "old") {
		t.Error(got)
	}
}

func TestIMSRate(t *testing.T) {
	for _, c := range []struct {
		col  color.NRGBA
		want float64
	}{
		{color.NRGBA{0x01, 0x65, 0xef, 255}, 0.1},
		{color.NRGBA{0x00, 0xb0, 0x2c, 255}, 2},
		{color.NRGBA{0xfe, 0xfd, 0x19, 255}, 13},
		{color.NRGBA{0xe1, 0x0a, 0x12, 255}, 50},
		{color.NRGBA{0, 0, 0, 0}, 0},
	} {
		if got := IMSRate(c.col); math.Abs(got-c.want) > c.want*0.05+1e-9 {
			t.Errorf("IMSRate(%v) = %.2f, want %.2f", c.col, got, c.want)
		}
	}
	// A blend halfway between 13 and 18 mm/h reads between them.
	if got := IMSRate(color.NRGBA{0xfe, 0xe6, 0x0c, 255}); got < 13 || got > 18 {
		t.Errorf("blend read as %.1f mm/h", got)
	}
	for _, mmh := range []float64{0.3, 2.7, 11.5, 49} {
		if d := RateDBZ(mmh); math.Abs(RainRate(d)-mmh) > mmh*0.2 {
			t.Errorf("RateDBZ(%.1f) = %d, back %.1f", mmh, d, RainRate(d))
		}
	}
}

func TestDecodeIMSPlacesRain(t *testing.T) {
	// One heavy pixel block at the IMS image centre (the Bet Dagan radar)
	// lands on the tile near 34.82°E 32.04°N.
	pal := color.Palette{color.NRGBA{}, color.NRGBA{0xe1, 0x0a, 0x12, 255}}
	im := image.NewPaletted(image.Rect(0, 0, 940, 940), pal)
	for y := 468; y < 472; y++ {
		for x := 468; x < 472; x++ {
			im.SetColorIndex(x, y, 1)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, im); err != nil {
		t.Fatal(err)
	}
	g, err := DecodeIMS(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	tx, ty := imsSX*470+imsOX, imsSY*470+imsOY
	if d := g.At(int(tx), int(ty)); d < 45 {
		t.Fatalf("centre pixel (%.0f, %.0f) = %d dBZ, want ~50", tx, ty, d)
	}
	if g.MaxDBZ() != g.At(int(tx), int(ty)) {
		t.Error("rain away from the centre")
	}
	world := float64(tileSize) * math.Exp2(tileZoom)
	lon := (float64(tileX*tileSize)+tx)/world*360 - 180
	lat := math.Atan(math.Sinh(math.Pi*(1-2*(float64(tileY*tileSize)+ty)/world))) * 180 / math.Pi
	if math.Abs(lon-34.82) > 0.05 || math.Abs(lat-32.0) > 0.08 {
		t.Errorf("IMS centre at %.3f°N %.3f°E, want the Bet Dagan radar (32.0°N 34.82°E)", lat, lon)
	}
}

func TestCleanGaugeDropsLoneTipWithDryRadar(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 11, 8, h, m, 0, 0, time.UTC) }
	gauge := []GaugeRain{
		{At: at(10, 0), MM: 0.1}, // radar wet nearby: kept
		{At: at(16, 0), MM: 0.1}, // radar dry: dropped
	}
	wet := rainFrame{FrameAt: at(9, 30)}
	wet.Near[nearIdx(10)] = 35
	dry := rainFrame{FrameAt: at(15, 30)}
	kept, dropped := cleanGauge(gauge, []rainFrame{wet, dry})
	if len(kept) != 1 || !kept[0].At.Equal(at(10, 0)) || len(dropped) != 1 {
		t.Fatalf("kept %v dropped %v", kept, dropped)
	}
	// More than one tip is rain whatever the radar says.
	gauge = []GaugeRain{{At: at(16, 0), MM: 0.1}, {At: at(16, 10), MM: 0.1}}
	if kept, _ := cleanGauge(gauge, []rainFrame{dry}); len(kept) != 2 {
		t.Fatalf("two tips dropped: %v", kept)
	}
}

func TestSimulatePopNeedsNewRain(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 11, 8, h, m, 0, 0, time.UTC) }
	i := nearIdx(10)
	mk := func(h, m, dbz int) rainFrame {
		f := rainFrame{FrameAt: at(h, m), AvailAt: at(h, m).Add(9 * time.Minute)}
		f.Near[i] = dbz
		return f
	}
	p := PopRule{DBZ: 30, RadiusKm: 10, BackMin: 20}
	got := simulatePop([]rainFrame{mk(9, 0, 0), mk(9, 5, 15), mk(9, 10, 31), mk(9, 15, 40)}, IMSRainRule(), p)
	if len(got) != 1 || !got[0].FrameAt.Equal(at(9, 10)) {
		t.Fatalf("got %v", got)
	}
	// Rain already there 20 min before: not new.
	got = simulatePop([]rainFrame{mk(9, 0, 35), mk(9, 5, 35), mk(9, 10, 35)}, IMSRainRule(), p)
	if len(got) != 0 {
		t.Fatalf("old rain alerted: %v", got)
	}
}

func TestRainStatusTextShowsBothRadars(t *testing.T) {
	now := at(14, 35, 0)
	ims := &store.RainCast{FrameAt: at(14, 25, 0), StartMin: ptr(0.0), EndMin: ptr(30.0), PeakMMH: ptr(49.0), TotalMM: ptr(12.0), Scale: 1}
	rv := &store.RainCast{FrameAt: at(14, 30, 0), Scale: 0.84}
	got := rainStatusText(ims, rv, now, tz)
	for _, want := range []string{"IMS: Raining now, until about 14:55.", "(frame 14:25)", "\nRainViewer: No rain heading for the spot in the next 3 hours (frame 14:30)."} {
		if !strings.Contains(got, want) {
			t.Errorf("status lacks %q:\n%s", want, got)
		}
	}
	if got := rainStatusText(nil, rv, now, tz); !strings.HasPrefix(got, "IMS: No radar forecast yet.") {
		t.Error(got)
	}
}
