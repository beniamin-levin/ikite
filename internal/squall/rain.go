package squall

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ben/ikite-go/internal/store"
)

// Rain alerts: any rain, not only squall cores. The newest radar frame is
// moved along the measured motion, and the first time rain covers enough of a
// small disk around the spot is the forecast start. The rule was chosen by
// replaying the radar archive against the IMS Refineries rain gauge (ims41),
// about 2 km from the Kiryat Haim meter (see RainBacktest).

// RainRule decides what counts as rain reaching the spot.
type RainRule struct {
	// DBZ is the weakest radar return counted as rain. Universal Blue starts
	// at 15 dBZ (drizzle); 20 dBZ is roughly 0.5–1 mm/h.
	DBZ int
	// RadiusKm is the disk around the spot the rain must cover…
	RadiusKm float64
	// …by at least this share.
	MinFrac float64
	// TriggerMin: warn once rain is projected this close.
	TriggerMin float64
	// Confirm: the frame before must have forecast the same arrival. The
	// measured motion jumps on single frames (a 60 km/h "southward" drift
	// for one frame), which alone caused most false alarms in the replay.
	Confirm bool
	// NearMin, NearDBZ: rain this close (minutes) and this strong (peak
	// dBZ of the coming spell) is sent without confirmation. On 29 Nov 2026
	// the 14:20 frame forecast 35 dBZ rain for ~14:34; the 14:10 frame had
	// none in reach and the 14:30 frame shifted the time by 20 min (the
	// motion fell from 52 to 24 km/h), so nothing was sent and the heavy rain
	// hit at 14:30 unannounced. 0 turns it off.
	NearMin float64
	NearDBZ int
}

// DefaultRainRule is the live rule. Replayed over 6 Oct – 6 Nov 2026 against
// the Refineries gauge it warned 7 of 10 rain spells (median 39 min ahead)
// with 2 false alarms; without Confirm the same rule sent ~25 false alarms.
// The near-rain bypass (29 Nov 2026), replayed over 7 Oct – 29 Nov at
// 07–21 h, added two alerts in eight weeks, one of them false (3 → 4), and
// sends the 29 Nov 14:20 alert that the confirmation held back; without
// Confirm at all there were 24 false alarms.
func DefaultRainRule() RainRule {
	return RainRule{DBZ: 15, RadiusKm: 3, MinFrac: 0.3, TriggerMin: 60, Confirm: true, NearMin: 20, NearDBZ: 30}
}

// IMSRainRule is the rule run on the IMS radar frames (imsRainStep). Chosen
// by replaying 7 Oct – 29 Nov 2026 alongside the RainViewer rule, with the
// rain starts Ben reported counted as rain: together they warned 6 of 10
// daytime spells (RainViewer alone 4) with 2 false alarms either way (lone
// 0.1 mm gauge tips with dry radar not counted, see cleanGauge). It
// would have sent the 29 Nov rain at 13:52, 38 min ahead. The near-rain
// bypass added a false alarm here and no warning, so it is off.
func IMSRainRule() RainRule {
	return RainRule{DBZ: 15, RadiusKm: 5, MinFrac: 0.3, TriggerMin: 45, Confirm: true}
}

const (
	// Rain alerts are sent 06:00–21:00 (Ben, 6 Nov 2026; from 06:00 since 29 Nov:
	// in the backtest it warned the 18 Oct dawn rain 47 min ahead, for one
	// more false alarm).
	rainFromHour, rainToHour = 6, 21
	rainStepMin              = 2
	rainMaxMin               = 90
	// rainMotionDBZ: when the squall motion (25 dBZ and up) cannot be
	// measured, track the lighter rain instead.
	rainMotionDBZ = 15
	// One alert per rain spell: none while the radar showed rain over the spot
	// within rainDryFor, and at most one per rainQuiet.
	rainDryFor = 60 * time.Minute
	rainQuiet  = 3 * time.Hour
	// rainGaugeLoc is the IMS station whose rain gauge the rule is checked against.
	rainGaugeLoc = "ims41"
	// rainWetKey holds when the radar last showed rain over the spot.
	rainWetKey = "squall_rain_wet_at"
	// rainLastKey holds the newest frame's forecast ("2006-01-02 15:04:05 eta").
	rainLastKey = "squall_rain_last"
	// imsRainLastKey is the same for the IMS radar; imsRainDoneKey the newest
	// IMS frame read.
	imsRainLastKey = "squall_rain_ims_last"
	imsRainDoneKey = "squall_rain_ims_done"
)

// RainCast is the forecast from one frame.
type RainCast struct {
	// ETAMin is when rain covers the spot, from the frame time: 0 when it
	// already does, -1 when none is coming within rainMaxMin.
	ETAMin float64
	MaxDBZ int // heaviest rain in the disk when it arrives
	// Where that rain is at frame time, from the spot.
	DistKm, BearingDeg float64
	Motion             Motion
	// Spell is the coming (or current) rain spell up to spellMaxMin ahead:
	// start, end and strength. HasSpell is false when none is in reach.
	Spell    Spell
	HasSpell bool
	// MMH is the disk-mean rain rate every rainStepMin from the frame.
	MMH []float64
}

// Raining reports whether the radar shows rain over the spot now.
func (c RainCast) Raining() bool { return c.ETAMin == 0 }

// rainCurve is, for every step of rainStepMin, the share of the disk wet at
// the rule's dBZ, the heaviest rain in it and the disk's mean rain rate.
type rainCurve struct {
	frac []float64
	max  []int
	mmh  []float64 // mean over the whole disk, dry pixels counting 0
}

// diskOffsets lists the pixel offsets within r pixels of the centre.
func diskOffsets(r float64) [][2]int {
	n := int(math.Ceil(r))
	var out [][2]int
	for dy := -n; dy <= n; dy++ {
		for dx := -n; dx <= n; dx++ {
			if float64(dx*dx+dy*dy) <= r*r {
				out = append(out, [2]int{dx, dy})
			}
		}
	}
	return out
}

// upstream is where rain must be now to be over the spot in t minutes, in km
// east and north of the spot.
func upstream(mo Motion, t float64) (east, north float64) {
	if !mo.OK {
		return 0, 0
	}
	return -mo.VE * t, -mo.VN * t
}

// RainRate turns radar reflectivity into a rain rate in mm/h (Marshall–Palmer,
// Z = 200 R^1.6): 15 dBZ ≈ 0.3, 30 ≈ 2.7, 40 ≈ 11.5, 50 ≈ 49 mm/h.
func RainRate(dbz int) float64 {
	if dbz <= 0 {
		return 0
	}
	return math.Pow(math.Pow(10, float64(dbz)/10)/200, 1/1.6)
}

func castCurve(g *Grid, mo Motion, dbz int, radiusKm float64, geo Geometry) rainCurve {
	return castCurveTo(g, mo, dbz, radiusKm, geo, rainMaxMin)
}

// castCurveTo follows the rain backwards along the motion for maxMin minutes.
func castCurveTo(g *Grid, mo Motion, dbz int, radiusKm float64, geo Geometry, maxMin int) rainCurve {
	disk := diskOffsets(radiusKm / geo.KmPerPx)
	steps := 0
	if mo.OK {
		steps = maxMin / rainStepMin
	}
	c := rainCurve{frac: make([]float64, steps+1), max: make([]int, steps+1), mmh: make([]float64, steps+1)}
	for k := 0; k <= steps; k++ {
		e, n := upstream(mo, float64(k*rainStepMin))
		cx := int(math.Round(geo.TX + e/geo.KmPerPx))
		cy := int(math.Round(geo.TY - n/geo.KmPerPx))
		wet := 0
		var sum float64
		for _, o := range disk {
			d := g.At(cx+o[0], cy+o[1])
			if d >= dbz {
				wet++
				sum += RainRate(d)
				if d > c.max[k] {
					c.max[k] = d
				}
			}
		}
		c.frac[k] = float64(wet) / float64(len(disk))
		c.mmh[k] = sum / float64(len(disk))
	}
	return c
}

// eta is the first step at which the curve reaches minFrac, in minutes.
func (c rainCurve) eta(minFrac float64) (float64, int) {
	return c.etaWithin(minFrac, rainMaxMin)
}

func (c rainCurve) etaWithin(minFrac float64, maxMin int) (float64, int) {
	for k, f := range c.frac {
		if k*rainStepMin > maxMin {
			break
		}
		if f >= minFrac && f > 0 {
			return float64(k * rainStepMin), c.max[k]
		}
	}
	return -1, 0
}

const (
	// spellMaxMin: how far ahead the start, end and strength are followed.
	// At a typical 20–40 km/h that is 60–120 km upstream, well inside the
	// tile (~120 km west of the spot).
	spellMaxMin = 180
	// A spell ends when under endFrac of the disk stays wet for endDryMin.
	endFrac   = 0.1
	endDryMin = 10
)

// Spell is the rain forecast over the spot, in minutes from the frame.
type Spell struct {
	StartMin, EndMin float64
	// EndOpen: still raining at the end of the radar's reach, so EndMin is
	// a lower bound.
	EndOpen bool
	// PeakMMH is the heaviest rain over the disk, MeanMMH the average rain
	// rate over the disk while it rains, TotalMM what a gauge would collect.
	PeakMMH, MeanMMH, TotalMM float64
	PeakDBZ                   int
}

// spell reads the rain spell that starts at the first step reaching
// minFrac within spellMaxMin.
func (c rainCurve) spell(minFrac float64) (Spell, bool) {
	start, _ := c.etaWithin(minFrac, spellMaxMin)
	if start < 0 {
		return Spell{}, false
	}
	k0 := int(start) / rainStepMin
	sp := Spell{StartMin: start, EndOpen: true}
	dry := 0
	k := k0
	for ; k < len(c.frac); k++ {
		if c.frac[k] < endFrac {
			dry++
			if dry*rainStepMin >= endDryMin {
				k -= dry - 1
				sp.EndOpen = false
				break
			}
			continue
		}
		dry = 0
	}
	if k >= len(c.frac) {
		k = len(c.frac) - 1
	}
	end := k
	if end <= k0 {
		end = k0 + 1
	}
	sp.EndMin = float64(end * rainStepMin)
	n := 0
	for j := k0; j < end && j < len(c.frac); j++ {
		sp.TotalMM += c.mmh[j] * rainStepMin / 60
		sp.MeanMMH += c.mmh[j]
		n++
		if c.max[j] > sp.PeakDBZ {
			sp.PeakDBZ = c.max[j]
		}
	}
	if n > 0 {
		sp.MeanMMH /= float64(n)
	}
	sp.PeakMMH = RainRate(sp.PeakDBZ)
	return sp, true
}

// scaled stretches the spell's times by k (the tuned ETA correction).
func (sp Spell) scaled(k float64) Spell {
	if k <= 0 || k == 1 {
		return sp
	}
	sp.StartMin *= k
	sp.EndMin *= k
	sp.TotalMM *= k
	return sp
}

// RainNowcast projects the frame's rain over the spot.
func RainNowcast(g *Grid, mo Motion, r RainRule, geo Geometry) RainCast {
	cv := castCurveTo(g, mo, r.DBZ, r.RadiusKm, geo, spellMaxMin)
	eta, max := cv.eta(r.MinFrac)
	c := RainCast{ETAMin: eta, MaxDBZ: max, Motion: mo, MMH: cv.mmh}
	c.Spell, c.HasSpell = cv.spell(r.MinFrac)
	if c.HasSpell && c.Spell.StartMin > 0 {
		e, n := upstream(mo, c.Spell.StartMin)
		c.DistKm = math.Hypot(e, n)
		c.BearingDeg = math.Mod(math.Atan2(e, n)*180/math.Pi+360, 360)
	}
	return c
}

// Scaled applies the tuned ETA correction k (see rainScale) to the forecast.
func (c RainCast) Scaled(k float64) RainCast {
	if k <= 0 || k == 1 {
		return c
	}
	if c.ETAMin > 0 {
		c.ETAMin *= k
	}
	c.Spell = c.Spell.scaled(k)
	return c
}

// rainMotion is the motion to project rain with: the squall motion when it
// was measured, else the drift of the lighter rain.
func rainMotion(mo Motion, prev, cur *Grid, geo Geometry, dtMin float64) Motion {
	if mo.OK || prev == nil || dtMin <= 0 || dtMin > 20 {
		return mo
	}
	return measureMotionAt(prev, cur, geo, dtMin, rainMotionDBZ)
}

// confirms reports whether the previous frame's forecast (ETA from its own
// time, -1 for none) agrees with this one's.
func confirms(prevAt time.Time, prevETA float64, at time.Time, eta float64) bool {
	dt := at.Sub(prevAt).Minutes()
	if prevETA < 0 || eta < 0 || dt <= 0 || dt > 20 {
		return false
	}
	return math.Abs(prevETA-dt-eta) <= math.Max(15, eta/2)
}

// RainAlert is the alert rule: rain is coming but has not started, and is due
// within the trigger. eta is measured from now. confirmed: the frame before
// forecast the same (see confirms).
func RainAlert(c RainCast, frameAt, now time.Time, r RainRule, confirmed bool) (float64, bool) {
	if c.ETAMin <= 0 {
		return 0, false
	}
	eta := c.ETAMin - now.Sub(frameAt).Minutes()
	if r.Confirm && !confirmed && !r.near(c, eta) {
		return 0, false
	}
	return eta, eta <= r.TriggerMin && eta >= 0
}

// near reports whether the rain is close and strong enough to send without
// waiting for the next frame to confirm it.
func (r RainRule) near(c RainCast, eta float64) bool {
	return r.NearMin > 0 && eta <= r.NearMin && c.PeakDBZ() >= r.NearDBZ
}

// PeakDBZ is the heaviest rain the forecast brings: the coming spell's peak,
// or the rain at arrival when no spell was read.
func (c RainCast) PeakDBZ() int {
	if c.HasSpell && c.Spell.PeakDBZ > c.MaxDBZ {
		return c.Spell.PeakDBZ
	}
	return c.MaxDBZ
}

func rainHour(t time.Time) bool { return t.Hour() >= rainFromHour && t.Hour() < rainToHour }

// rainMessage is the alert. c is the scaled forecast, eta minutes from now.
func rainMessage(c RainCast, eta float64, now time.Time, t Target) string {
	var b strings.Builder
	arrive := now.Add(minutes(eta))
	if eta < 5 {
		fmt.Fprintf(&b, "🌧 Rain about to start at %s (within ~5 min)", t.Name)
	} else {
		fmt.Fprintf(&b, "🌧 Rain expected at %s around %s (in ~%.0f min)", t.Name, arrive.Format("15:04"), eta)
	}
	if c.HasSpell {
		sp := c.Spell
		end := arrive.Add(minutes(sp.EndMin - sp.StartMin))
		if sp.EndOpen {
			fmt.Fprintf(&b, ", lasting past %s (the radar sees no end to it yet).\n", end.Format("15:04"))
		} else {
			fmt.Fprintf(&b, ", until about %s (%s).\n", end.Format("15:04"), durText(sp.EndMin-sp.StartMin))
		}
		fmt.Fprintf(&b, "%s, up to %s mm/h; about %s mm in all.\n", strengthWord(sp.PeakMMH), mmText(sp.PeakMMH), mmText(sp.TotalMM))
	} else {
		fmt.Fprintf(&b, ".\n%s (%d dBZ).\n", rainWord(c.MaxDBZ), c.MaxDBZ)
	}
	fmt.Fprintf(&b, "Now %.0f km %s", c.DistKm, compass(c.BearingDeg))
	if c.Motion.OK {
		fmt.Fprintf(&b, ", moving %s at %s", toward(c.Motion.HeadingDeg), speedText(c.Motion.SpeedKmh))
	}
	b.WriteString(".\nReply with the time it starts (e.g. 13:45) and the forecast tunes itself.\n")
	b.WriteString("Forecast: " + rainPageURL)
	return b.String()
}

const rainPageURL = "https://ikite.fyi/rain"

// strengthWord names a rain rate (mm/h) the usual way.
func strengthWord(mmh float64) string {
	switch {
	case mmh >= 50:
		return "Very heavy rain, possibly hail"
	case mmh >= 10:
		return "Heavy rain"
	case mmh >= 2.5:
		return "Moderate rain"
	case mmh >= 0.5:
		return "Light rain"
	}
	return "Drizzle"
}

// mmText prints rain amounts: one decimal under 10, whole numbers above.
func mmText(v float64) string {
	if v < 10 {
		return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64)
	}
	return fmt.Sprintf("%.0f", v)
}

// durText prints a duration in minutes: "~40 min", "~1 h 20 min".
func durText(m float64) string {
	r := int(math.Round(m/10)) * 10
	if r < 10 {
		r = 10
	}
	if r < 60 {
		return fmt.Sprintf("~%d min", r)
	}
	if r%60 == 0 {
		return fmt.Sprintf("~%d h", r/60)
	}
	return fmt.Sprintf("~%d h %d min", r/60, r%60)
}

// ---- backtest ----

// GaugeRain is one 10-minute rain-gauge reading, stamped at the interval end.
type GaugeRain = store.GaugeReading

// rainFrame is a replayed frame's curves for every candidate rule.
type rainFrame struct {
	FrameAt, AvailAt time.Time
	curves           map[[2]float64]rainCurve // {dbz, radius}
	Motion           Motion
	MaxDBZ           int              // whole scan range
	Near             [len(nearKm)]int // heaviest rain within each nearKm
}

// RainScore is how a rule did against the gauge.
type RainScore struct {
	Rule                RainRule
	Onsets, Warned      int // rain spells; those warned 10+ min ahead
	Late                int // warned less than 10 min ahead
	Alerts, FalseAlarms int
	Leads               []float64
}

func (s RainScore) String() string {
	return fmt.Sprintf("dbz %d r %.0f km frac %.2f trig %.0f confirm %v near %.0f/%d: %d/%d spells warned ≥10 min ahead (median %.0f min), %d late, %d alerts, %d false",
		s.Rule.DBZ, s.Rule.RadiusKm, s.Rule.MinFrac, s.Rule.TriggerMin, s.Rule.Confirm, s.Rule.NearMin, s.Rule.NearDBZ, s.Warned, s.Onsets, median(s.Leads), s.Late, s.Alerts, s.FalseAlarms)
}

// rainOnsets are the starts of gauge rain spells: the first wet interval after
// at least two dry hours. The interval start is used (rain fell within it).
func rainOnsets(gauge []GaugeRain) []time.Time {
	var out []time.Time
	var lastWet time.Time
	for _, g := range gauge {
		if g.MM <= 0 {
			continue
		}
		if lastWet.IsZero() || g.At.Sub(lastWet) > 2*time.Hour {
			out = append(out, g.At.Add(-10*time.Minute))
		}
		lastWet = g.At
	}
	return out
}

// simulateRain replays the alert rule over the frames.
func simulateRain(frames []rainFrame, r RainRule) []SimAlert {
	key := [2]float64{float64(r.DBZ), r.RadiusKm}
	var out []SimAlert
	var lastWet, prevAt time.Time
	prevETA := -1.0
	for _, f := range frames {
		var c RainCast
		if cv, ok := f.curves[key]; ok {
			c.ETAMin, c.MaxDBZ = cv.eta(r.MinFrac)
			c.Spell, c.HasSpell = cv.spell(r.MinFrac)
		} else {
			c.ETAMin = -1
		}
		confirmed := confirms(prevAt, prevETA, f.FrameAt, c.ETAMin)
		prevAt, prevETA = f.FrameAt, c.ETAMin
		if c.Raining() {
			lastWet = f.FrameAt
			continue
		}
		if !lastWet.IsZero() && f.FrameAt.Sub(lastWet) < rainDryFor {
			continue
		}
		if n := len(out); n > 0 && f.AvailAt.Sub(out[n-1].At) < rainQuiet {
			continue
		}
		if !simHour(f.AvailAt) {
			continue // the live bot is quiet at night
		}
		if eta, ok := RainAlert(c, f.FrameAt, f.AvailAt, r, confirmed); ok {
			out = append(out, SimAlert{At: f.AvailAt, FrameAt: f.FrameAt, ETAMin: eta})
		}
	}
	return out
}

// scoreRain checks alerts against the gauge. An alert is false when the gauge
// stays dry for the next two hours; a spell is warned when an alert came
// within the two hours before it.
func scoreRain(alerts []SimAlert, gauge []GaugeRain, r RainRule) RainScore {
	sc := RainScore{Rule: r, Alerts: len(alerts)}
	for _, a := range alerts {
		wet := false
		for _, g := range gauge {
			if g.MM > 0 && g.At.After(a.At) && !g.At.After(a.At.Add(2*time.Hour)) {
				wet = true
				break
			}
		}
		if !wet {
			sc.FalseAlarms++
		}
	}
	for _, o := range rainOnsets(gauge) {
		if !simHour(o) {
			continue // no alert is sent for night rain
		}
		sc.Onsets++
		for _, a := range alerts {
			if lead := o.Sub(a.At).Minutes(); lead >= -10 && lead <= 120 {
				if lead >= 10 {
					sc.Warned++
					sc.Leads = append(sc.Leads, lead)
				} else {
					sc.Late++
				}
				break
			}
		}
	}
	return sc
}

// rainCandidates are the rules the backtest compares.
func rainCandidates() []RainRule {
	var out []RainRule
	for _, d := range []int{15, 20, 25} {
		for _, rad := range []float64{2, 3, 5} {
			for _, f := range []float64{0.05, 0.15, 0.3, 0.5} {
				for _, t := range []float64{30, 45, 60} {
					out = append(out, RainRule{DBZ: d, RadiusKm: rad, MinFrac: f, TriggerMin: t})
					for _, n := range [][2]float64{{0, 0}, {20, 30}, {20, 35}, {30, 30}, {30, 35}} {
						out = append(out, RainRule{DBZ: d, RadiusKm: rad, MinFrac: f, TriggerMin: t, Confirm: true, NearMin: n[0], NearDBZ: int(n[1])})
					}
				}
			}
		}
	}
	return out
}

// rainCurves computes a frame's curves for every candidate dbz/radius.
func rainCurves(g *Grid, mo Motion, geo Geometry) map[[2]float64]rainCurve {
	out := map[[2]float64]rainCurve{}
	for _, r := range rainCandidates() {
		k := [2]float64{float64(r.DBZ), r.RadiusKm}
		if _, ok := out[k]; !ok {
			out[k] = castCurve(g, mo, r.DBZ, r.RadiusKm, geo)
		}
	}
	return out
}
