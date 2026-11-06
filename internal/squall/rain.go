package squall

import (
	"fmt"
	"math"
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
}

// DefaultRainRule is the live rule. Replayed over 6 Oct – 6 Nov 2026 against
// the Refineries gauge it warned 7 of 10 rain spells (median 39 min ahead)
// with 2 false alarms; without Confirm the same rule sent ~25 false alarms.
func DefaultRainRule() RainRule {
	return RainRule{DBZ: 15, RadiusKm: 3, MinFrac: 0.3, TriggerMin: 60, Confirm: true}
}

const (
	// Rain alerts are sent 07:00–21:00 (Ben, 6 Nov 2026).
	rainFromHour, rainToHour = 7, 21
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
}

// Raining reports whether the radar shows rain over the spot now.
func (c RainCast) Raining() bool { return c.ETAMin == 0 }

// rainCurve is, for every step of rainStepMin, the share of the disk wet at
// the rule's dBZ and the heaviest rain in it.
type rainCurve struct {
	frac []float64
	max  []int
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

func castCurve(g *Grid, mo Motion, dbz int, radiusKm float64, geo Geometry) rainCurve {
	disk := diskOffsets(radiusKm / geo.KmPerPx)
	steps := 0
	if mo.OK {
		steps = rainMaxMin / rainStepMin
	}
	c := rainCurve{frac: make([]float64, steps+1), max: make([]int, steps+1)}
	for k := 0; k <= steps; k++ {
		e, n := upstream(mo, float64(k*rainStepMin))
		cx := int(math.Round(geo.TX + e/geo.KmPerPx))
		cy := int(math.Round(geo.TY - n/geo.KmPerPx))
		wet := 0
		for _, o := range disk {
			d := g.At(cx+o[0], cy+o[1])
			if d >= dbz {
				wet++
				if d > c.max[k] {
					c.max[k] = d
				}
			}
		}
		c.frac[k] = float64(wet) / float64(len(disk))
	}
	return c
}

// eta is the first step at which the curve reaches minFrac, in minutes.
func (c rainCurve) eta(minFrac float64) (float64, int) {
	for k, f := range c.frac {
		if f >= minFrac && f > 0 {
			return float64(k * rainStepMin), c.max[k]
		}
	}
	return -1, 0
}

// RainNowcast projects the frame's rain over the spot.
func RainNowcast(g *Grid, mo Motion, r RainRule, geo Geometry) RainCast {
	eta, max := castCurve(g, mo, r.DBZ, r.RadiusKm, geo).eta(r.MinFrac)
	c := RainCast{ETAMin: eta, MaxDBZ: max, Motion: mo}
	if eta > 0 {
		e, n := upstream(mo, eta)
		c.DistKm = math.Hypot(e, n)
		c.BearingDeg = math.Mod(math.Atan2(e, n)*180/math.Pi+360, 360)
	}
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
	if c.ETAMin <= 0 || (r.Confirm && !confirmed) {
		return 0, false
	}
	eta := c.ETAMin - now.Sub(frameAt).Minutes()
	return eta, eta <= r.TriggerMin && eta >= 0
}

func rainHour(t time.Time) bool { return t.Hour() >= rainFromHour && t.Hour() < rainToHour }

func rainMessage(c RainCast, eta float64, now time.Time, t Target) string {
	var b strings.Builder
	if eta < 5 {
		fmt.Fprintf(&b, "🌧 Rain about to start at %s (within ~5 min).\n", t.Name)
	} else {
		arrive := now.Add(time.Duration(eta * float64(time.Minute)))
		fmt.Fprintf(&b, "🌧 Rain expected at %s in ~%.0f min (around %s).\n", t.Name, eta, arrive.Format("15:04"))
	}
	fmt.Fprintf(&b, "%s (%d dBZ), now %.0f km %s", rainWord(c.MaxDBZ), c.MaxDBZ, c.DistKm, compass(c.BearingDeg))
	if c.Motion.OK {
		fmt.Fprintf(&b, ", moving %s at %s", toward(c.Motion.HeadingDeg), speedText(c.Motion.SpeedKmh))
	}
	b.WriteString(".\nRadar (RainViewer): " + radarMapURL)
	return b.String()
}

// ---- backtest ----

// GaugeRain is one 10-minute rain-gauge reading, stamped at the interval end.
type GaugeRain = store.GaugeReading

// rainFrame is a replayed frame's curves for every candidate rule.
type rainFrame struct {
	FrameAt, AvailAt time.Time
	curves           map[[2]float64]rainCurve // {dbz, radius}
	Motion           Motion
	MaxDBZ           int // whole scan range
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
	return fmt.Sprintf("dbz %d r %.0f km frac %.2f trig %.0f confirm %v: %d/%d spells warned ≥10 min ahead (median %.0f min), %d late, %d alerts, %d false",
		s.Rule.DBZ, s.Rule.RadiusKm, s.Rule.MinFrac, s.Rule.TriggerMin, s.Rule.Confirm, s.Warned, s.Onsets, median(s.Leads), s.Late, s.Alerts, s.FalseAlarms)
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
					for _, c := range []bool{false, true} {
						out = append(out, RainRule{DBZ: d, RadiusKm: rad, MinFrac: f, TriggerMin: t, Confirm: c})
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
