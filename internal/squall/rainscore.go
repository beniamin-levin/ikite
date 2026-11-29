package squall

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// nearKm are the radii (km round the spot) whose heaviest rain each replayed
// frame keeps, for the gauge check and the pop-up rule.
var nearKm = [...]float64{5, 8, 10}

// nearIdx returns the index in nearKm of km, or -1.
func nearIdx(km float64) int {
	for i, k := range nearKm {
		if k == km {
			return i
		}
	}
	return -1
}

// maxWithin is the heaviest rain (dBZ) within km of the spot.
func (g *Grid) maxWithin(geo Geometry, km float64) int {
	r := km / geo.KmPerPx
	ri := int(r)
	m := 0
	for dy := -ri; dy <= ri; dy++ {
		for dx := -ri; dx <= ri; dx++ {
			if math.Hypot(float64(dx), float64(dy)) > r {
				continue
			}
			if v := g.At(int(geo.TX)+dx, int(geo.TY)+dy); v > m {
				m = v
			}
		}
	}
	return m
}

// setNear fills f.Near from the frame's grid (nil: dry).
func (f *rainFrame) setNear(g *Grid, geo Geometry) {
	if g == nil {
		return
	}
	for i, km := range nearKm {
		f.Near[i] = g.maxWithin(geo, km)
	}
}

// simFromHour is the first hour the backtest lets alerts out (and scores rain
// from). It is rainFromHour unless a test of another start hour sets it.
var simFromHour = rainFromHour

func simHour(t time.Time) bool { return t.Hour() >= simFromHour && t.Hour() < rainToHour }

// gaugeSpell is one gauge rain spell: readings with gaps of at most two hours.
type gaugeSpell struct {
	Start, End time.Time // interval start of the first reading, last reading
	MM         float64
}

func gaugeSpells(gauge []GaugeRain) []gaugeSpell {
	var out []gaugeSpell
	for _, g := range gauge {
		if g.MM <= 0 {
			continue
		}
		if n := len(out); n > 0 && g.At.Sub(out[n-1].End) <= 2*time.Hour {
			out[n-1].End = g.At
			out[n-1].MM += g.MM
			continue
		}
		out = append(out, gaugeSpell{Start: g.At.Add(-10 * time.Minute), End: g.At, MM: g.MM})
	}
	return out
}

// cleanGauge drops gauge "spells" that are a single 0.1 mm tip while no radar
// showed rain (15 dBZ) within 10 km of the spot from an hour before to ten
// minutes after. Those are the bucket draining after earlier rain, not rain
// (five of fourteen Oct–Nov 2026 spells: Refineries 0.1 mm, Afeq dry, both
// radars dry). It returns the kept readings and the dropped spells.
func cleanGauge(gauge []GaugeRain, radars ...[]rainFrame) ([]GaugeRain, []gaugeSpell) {
	i10 := nearIdx(10)
	wetNear := func(from, to time.Time) bool {
		for _, frames := range radars {
			for _, f := range frames {
				if !f.FrameAt.Before(from) && !f.FrameAt.After(to) && f.Near[i10] >= 15 {
					return true
				}
			}
		}
		return false
	}
	var dropped []gaugeSpell
	drop := map[time.Time]bool{}
	for _, sp := range gaugeSpells(gauge) {
		if sp.MM > 0.15 || wetNear(sp.Start.Add(-time.Hour), sp.End.Add(10*time.Minute)) {
			continue
		}
		dropped = append(dropped, sp)
		for _, g := range gauge {
			if g.MM > 0 && !g.At.Before(sp.Start) && !g.At.After(sp.End) {
				drop[g.At] = true
			}
		}
	}
	var out []GaugeRain
	for _, g := range gauge {
		if !drop[g.At] {
			out = append(out, g)
		}
	}
	return out, dropped
}

// PopRule is the "rain forming nearby" test: rain of DBZ or more within
// RadiusKm of the spot where none was in the BackMin before. It catches
// showers that form close by, which the motion forecast cannot see coming.
type PopRule struct {
	DBZ      int
	RadiusKm float64
	BackMin  float64
}

func (p PopRule) String() string {
	return fmt.Sprintf("%d dBZ within %.0f km, none in the %.0f min before", p.DBZ, p.RadiusKm, p.BackMin)
}

// popCandidates are the pop-up rules the backtest tries.
func popCandidates() []PopRule {
	var out []PopRule
	for _, d := range []int{20, 25, 30, 35, 40} {
		for _, km := range nearKm {
			for _, b := range []float64{20, 30} {
				out = append(out, PopRule{DBZ: d, RadiusKm: km, BackMin: b})
			}
		}
	}
	return out
}

// simulatePop replays the pop-up rule with the live gating: not while it rains
// at the spot (r's disk) or within rainDryFor of it, one per rainQuiet, alert
// hours only.
func simulatePop(frames []rainFrame, r RainRule, p PopRule) []SimAlert {
	key := [2]float64{float64(r.DBZ), r.RadiusKm}
	ni := nearIdx(p.RadiusKm)
	var out []SimAlert
	var lastWet time.Time
	for i, f := range frames {
		if cv, ok := f.curves[key]; ok {
			if eta, _ := cv.eta(r.MinFrac); eta == 0 {
				lastWet = f.FrameAt
				continue
			}
		}
		if f.Near[ni] < p.DBZ {
			continue
		}
		if !lastWet.IsZero() && f.FrameAt.Sub(lastWet) < rainDryFor {
			continue
		}
		if n := len(out); n > 0 && f.AvailAt.Sub(out[n-1].At) < rainQuiet {
			continue
		}
		if !simHour(f.AvailAt) {
			continue
		}
		// New: the frames of the BackMin before (at least one) had none.
		seen, fresh := 0, true
		for j := i - 1; j >= 0 && f.FrameAt.Sub(frames[j].FrameAt).Minutes() <= p.BackMin; j-- {
			seen++
			if frames[j].Near[ni] >= p.DBZ {
				fresh = false
				break
			}
		}
		if seen > 0 && fresh {
			out = append(out, SimAlert{At: f.AvailAt, FrameAt: f.FrameAt})
		}
	}
	return out
}

// mergeAll merges several alert lists the way the live bot sends them.
func mergeAll(lists ...[]SimAlert) []SimAlert {
	var out []SimAlert
	for _, l := range lists {
		out = mergeRainAlerts(out, l)
	}
	return out
}

// spellReport prints, per rain spell, the alert that warned it, and the false
// alarms.
func spellReport(alerts []SimAlert, gauge []GaugeRain) {
	var lines []string
	for _, o := range rainOnsets(gauge) {
		if !simHour(o) {
			continue
		}
		warned := "no alert"
		for _, a := range alerts {
			if lead := o.Sub(a.At).Minutes(); lead >= -10 && lead <= 120 {
				warned = fmt.Sprintf("alert %s, %.0f min ahead", a.At.Format("15:04"), lead)
				break
			}
		}
		lines = append(lines, fmt.Sprintf("    rain %s: %s", o.Format("Mon 2 Jan 15:04"), warned))
	}
	var falses []string
	for _, a := range alerts {
		wet := false
		for _, g := range gauge {
			if g.MM > 0 && g.At.After(a.At) && !g.At.After(a.At.Add(2*time.Hour)) {
				wet = true
				break
			}
		}
		if !wet {
			falses = append(falses, a.At.Format("Mon 2 Jan 15:04"))
		}
	}
	fmt.Println(strings.Join(lines, "\n"))
	fmt.Printf("    false alarms: %s\n", strings.Join(falses, ", "))
}

// printExtras runs the start-hour and pop-up tests on top of the live set-up
// (RainViewer live rule + IMS rule).
func printExtras(rv, ims []rainFrame, gauge []GaugeRain) {
	def, ir := DefaultRainRule(), IMSRainRule()
	defer func() { simFromHour = rainFromHour }()
	for _, h := range []int{6, 7} { // the live start and the one before
		simFromHour = h
		live := mergeAll(simulateRain(rv, def), simulateRain(ims, ir))
		sc := scoreRain(live, gauge, ir)
		fmt.Printf("\n== alerts from %02d:00, live set-up: %d/%d warned ≥10 min ahead, %d late, %d alerts, %d false\n",
			h, sc.Warned, sc.Onsets, sc.Late, sc.Alerts, sc.FalseAlarms)
		spellReport(live, gauge)
		type popScore struct {
			src    string
			p      PopRule
			sc     RainScore
			alerts []SimAlert
		}
		var all []popScore
		for _, p := range popCandidates() {
			for _, src := range []string{"ims", "rv", "both"} {
				var pops []SimAlert
				switch src {
				case "ims":
					pops = simulatePop(ims, ir, p)
				case "rv":
					pops = simulatePop(rv, def, p)
				default:
					pops = mergeAll(simulatePop(ims, ir, p), simulatePop(rv, def, p))
				}
				// Whichever alert comes first is sent, then rainQuiet.
				a := mergeAll(live, pops)
				all = append(all, popScore{src, p, scoreRain(a, gauge, ir), a})
			}
		}
		sort.SliceStable(all, func(i, j int) bool { return rainPoints(all[i].sc) > rainPoints(all[j].sc) })
		for i, x := range all {
			if i == 8 {
				break
			}
			fmt.Printf("  + pop-up (%s) %s: %d/%d warned, %d late, %d alerts, %d false\n",
				x.src, x.p, x.sc.Warned, x.sc.Onsets, x.sc.Late, x.sc.Alerts, x.sc.FalseAlarms)
		}
		if len(all) > 0 {
			fmt.Printf("  best pop-up in detail (%s, %s):\n", all[0].src, all[0].p)
			spellReport(all[0].alerts, gauge)
		}
	}
}
