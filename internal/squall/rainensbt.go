package squall

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/ben/ikite-go/internal/store"
)

// Backtest of the rain alert changes of Dec 2026 (-rain-backtest -rain-source
// ens): both radars replayed on one timeline the way the live bot sees them,
// comparing the live set-up, the wet-rule fix, the finer motion and the motion
// ensemble.

var (
	ensDBZs   = [...]int{15, 20}
	ensRadii  = [...]float64{2, 3, 5}
	ensSpread = [...]EnsSpread{{8, 0.1}, {15, 0.2}}
)

const ensMinFrac = 0.3

// detCast is a single-motion forecast with the source's live rule.
type detCast struct {
	ETA  float64
	Peak int
}

// ensFrame is one replayed frame of either radar.
type ensFrame struct {
	IMS              bool
	FrameAt, AvailAt time.Time
	Wet              bool // the live rule sees rain over the spot now
	Old, New         detCast
	OldMo, NewMo     Motion
	Ens              [len(ensDBZs)][len(ensRadii)][len(ensSpread)][ensN]float32
	Near             [len(nearKm)]int
}

// obsLag is how much older than its time stamp the rain a frame shows is.
func (f *ensFrame) obsLag() time.Duration {
	if f.IMS {
		return 0
	}
	return rainViewerLagMin * time.Minute
}

func liveRule(ims bool) RainRule {
	if ims {
		return IMSRainRule()
	}
	return DefaultRainRule()
}

func det(g *Grid, mo Motion, r RainRule, geo Geometry) detCast {
	c := RainNowcast(g, mo, r, geo)
	return detCast{ETA: c.ETAMin, Peak: c.PeakDBZ()}
}

// buildEnsFrames replays one radar's frames (oldest first).
func buildEnsFrames(ims bool, times, avail []time.Time, load func(i int) *Grid, geo Geometry) []ensFrame {
	r := liveRule(ims)
	out := make([]ensFrame, 0, len(times))
	var hist []timedGrid
	for i, at := range times {
		f := ensFrame{IMS: ims, FrameAt: at, AvailAt: avail[i]}
		for a := range f.Ens {
			for b := range f.Ens[a] {
				for c := range f.Ens[a][b] {
					for k := range f.Ens[a][b][c] {
						f.Ens[a][b][c][k] = -1
					}
				}
			}
		}
		f.Old.ETA, f.New.ETA = -1, -1
		g := load(i)
		hist = append(hist, timedGrid{at, g})
		for len(hist) > 0 && at.Sub(hist[0].At) > fineMaxBaseMin*time.Minute {
			hist = hist[1:]
		}
		if g == nil {
			hist = hist[:0]
			out = append(out, f)
			continue
		}
		f.setNearOf(g, geo)
		if g.MaxDBZ() >= rainMotionDBZ {
			if n := len(hist); n >= 2 && hist[n-2].G != nil {
				if dt := at.Sub(hist[n-2].At).Minutes(); dt > 0 && dt <= 20 {
					f.OldMo, _ = baseRainMotion(hist[n-2].G, g, geo, dt)
				}
			}
			f.NewMo = RainMotionFine(hist, geo)
			f.Old = det(g, f.OldMo, r, geo)
			f.New = det(g, f.NewMo, r, geo)
			f.Wet = f.Old.ETA == 0
			for a, dbz := range ensDBZs {
				for b, rad := range ensRadii {
					for c, sp := range ensSpread {
						f.Ens[a][b][c] = ensETAs(g, f.NewMo, sp, dbz, rad, ensMinFrac, geo, rainMaxMin)
					}
				}
			}
		}
		out = append(out, f)
	}
	return out
}

func (f *ensFrame) setNearOf(g *Grid, geo Geometry) {
	for i, km := range nearKm {
		f.Near[i] = g.maxWithin(geo, km)
	}
}

// ensCfg is one alert set-up.
type ensCfg struct {
	Name      string
	NewMotion bool // FineMotion instead of the whole-pixel pair motion
	LagFix    bool // count RainViewer's ~10 min lag in the arrival time
	Ens       bool
	DBZ, Rad  int // ensemble rule: indices into ensDBZs, ensRadii, ensSpread
	Spread    int
	PMin      float64 // chance that alerts…
	Confirm   bool    // …when the frame before (same radar) had it too…
	PHigh     float64 // …or this chance alone (0: off)
	Trig      float64 // minutes ahead the ensemble looks
	RVWet     bool    // RainViewer rain over the spot blocks alerts too
	DryFor    time.Duration
	Quiet     time.Duration
}

func (c ensCfg) String() string {
	if c.Name != "" {
		return c.Name
	}
	conf := "no confirm"
	if c.Confirm {
		conf = "confirm"
		if c.PHigh > 0 {
			conf = fmt.Sprintf("confirm unless ≥%.0f%%", c.PHigh*100)
		}
	}
	return fmt.Sprintf("ens %d dBZ %.0f km ±%.0f°/±%.0f%%, ≥%.0f%% within %.0f min, %s, dry %.0f min, quiet %.0f min",
		ensDBZs[c.DBZ], ensRadii[c.Rad], ensSpread[c.Spread].HeadDeg, ensSpread[c.Spread].SpeedFrac*100,
		c.PMin*100, c.Trig, conf, c.DryFor.Minutes(), c.Quiet.Minutes())
}

// simulateEns replays both radars and Ben's reports on one timeline with the
// live gating: alert hours, no alert within DryFor of rain at the spot, one
// per Quiet.
func simulateEns(frames []ensFrame, reports []time.Time, c ensCfg) []SimAlert {
	type ev struct {
		at  time.Time
		f   *ensFrame
		rep bool
	}
	evs := make([]ev, 0, len(frames)+len(reports))
	for i := range frames {
		evs = append(evs, ev{at: frames[i].AvailAt, f: &frames[i]})
	}
	for _, r := range reports {
		evs = append(evs, ev{at: r, rep: true})
	}
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].at.Before(evs[j].at) })
	var out []SimAlert
	var lastWet time.Time
	type prevState struct {
		at  time.Time
		eta float64
		p   float64
	}
	prev := map[bool]prevState{false: {eta: -1}, true: {eta: -1}}
	for _, e := range evs {
		if e.rep {
			if e.at.After(lastWet) {
				lastWet = e.at
			}
			continue
		}
		f := e.f
		if f.Wet && (f.IMS || c.RVWet) && f.FrameAt.After(lastWet) {
			lastWet = f.FrameAt
		}
		scanAt := f.FrameAt
		if c.LagFix {
			scanAt = scanAt.Add(-f.obsLag())
		}
		lag := f.AvailAt.Sub(scanAt).Minutes()
		pv := prev[f.IMS]
		var fire bool
		var eta float64
		if c.Ens {
			p, m := ensChance(f.Ens[c.DBZ][c.Rad][c.Spread], lag, c.Trig)
			if f.Wet {
				p = 0
			}
			confirmed := !pv.at.IsZero() && f.FrameAt.Sub(pv.at) <= 20*time.Minute && pv.p >= c.PMin
			prev[f.IMS] = prevState{at: f.FrameAt, p: p, eta: -1}
			fire = p >= c.PMin && (!c.Confirm || confirmed || (c.PHigh > 0 && p >= c.PHigh))
			eta = m
		} else {
			d := f.Old
			if c.NewMotion {
				d = f.New
			}
			r := liveRule(f.IMS)
			rc := RainCast{ETAMin: d.ETA, MaxDBZ: d.Peak}
			confirmed := confirms(pv.at, pv.eta, f.FrameAt, d.ETA)
			prev[f.IMS] = prevState{at: f.FrameAt, eta: d.ETA}
			eta, fire = RainAlert(rc, scanAt, f.AvailAt, r, confirmed)
		}
		if !fire || f.Wet {
			continue
		}
		if !lastWet.IsZero() && f.FrameAt.Sub(lastWet) < c.DryFor {
			continue
		}
		if n := len(out); n > 0 && f.AvailAt.Sub(out[n-1].At) < c.Quiet {
			continue
		}
		if !simHour(f.AvailAt) {
			continue
		}
		out = append(out, SimAlert{At: f.AvailAt, FrameAt: f.FrameAt, ETAMin: eta})
	}
	return out
}

// dayScores scores alerts against the gauge per local day (the day of the
// rain start, or of the alert for false alarms).
func dayScores(alerts []SimAlert, gauge []GaugeRain) map[string]*RainScore {
	out := map[string]*RainScore{}
	day := func(t time.Time) *RainScore {
		k := t.Format("2006-01-02")
		if out[k] == nil {
			out[k] = &RainScore{}
		}
		return out[k]
	}
	for _, a := range alerts {
		s := day(a.At)
		s.Alerts++
		wet := false
		for _, g := range gauge {
			if g.MM > 0 && g.At.After(a.At) && !g.At.After(a.At.Add(2*time.Hour)) {
				wet = true
				break
			}
		}
		if !wet {
			s.FalseAlarms++
		}
	}
	for _, o := range rainOnsets(gauge) {
		if !simHour(o) {
			continue
		}
		s := day(o)
		s.Onsets++
		for _, a := range alerts {
			if lead := o.Sub(a.At).Minutes(); lead >= -10 && lead <= 120 {
				if lead >= 10 {
					s.Warned++
					s.Leads = append(s.Leads, lead)
				} else {
					s.Late++
				}
				break
			}
		}
	}
	return out
}

func sumScores(m map[string]*RainScore, skip string) RainScore {
	var t RainScore
	for k, s := range m {
		if k == skip {
			continue
		}
		t.Onsets += s.Onsets
		t.Warned += s.Warned
		t.Late += s.Late
		t.Alerts += s.Alerts
		t.FalseAlarms += s.FalseAlarms
		t.Leads = append(t.Leads, s.Leads...)
	}
	return t
}

func ensLine(s RainScore) string {
	return fmt.Sprintf("%d/%d warned ≥10 min ahead (median %.0f min), %d late, %d alerts, %d false",
		s.Warned, s.Onsets, median(s.Leads), s.Late, s.Alerts, s.FalseAlarms)
}

// ensCandidates is the ensemble set-ups the backtest compares.
func ensCandidates() []ensCfg {
	var out []ensCfg
	for a := range ensDBZs {
		for b := range ensRadii {
			for c := range ensSpread {
				for _, p := range []float64{0.3, 0.5, 0.7} {
					for _, conf := range [][2]float64{{0, 0}, {1, 0}, {1, 0.8}} {
						for _, trig := range []float64{45, 60} {
							for _, dry := range []float64{30, 60} {
								for _, q := range []float64{90, 180} {
									out = append(out, ensCfg{NewMotion: true, LagFix: true, Ens: true, DBZ: a, Rad: b, Spread: c,
										PMin: p, Confirm: conf[0] == 1, PHigh: conf[1], Trig: trig,
										DryFor: time.Duration(dry) * time.Minute, Quiet: time.Duration(q) * time.Minute})
								}
							}
						}
					}
				}
			}
		}
	}
	return out
}

// motionJitter is the median frame-to-frame change of heading and speed.
func motionJitter(frames []ensFrame, ims bool, fine bool) (dHead, dSpeed float64, n int) {
	var hs, ss []float64
	var last *Motion
	var lastAt time.Time
	for i := range frames {
		f := &frames[i]
		if f.IMS != ims {
			continue
		}
		m := f.OldMo
		if fine {
			m = f.NewMo
		}
		if !m.OK || m.SpeedKmh < 15 {
			last = nil
			continue
		}
		if last != nil && f.FrameAt.Sub(lastAt) <= 10*time.Minute+time.Second {
			d := math.Abs(m.HeadingDeg - last.HeadingDeg)
			if d > 180 {
				d = 360 - d
			}
			hs = append(hs, d)
			ss = append(ss, math.Abs(m.SpeedKmh-last.SpeedKmh))
		}
		mm := m
		last, lastAt = &mm, f.FrameAt
	}
	return median(hs), median(ss), len(hs)
}

// ensBacktest runs the comparison. rv are the RainViewer frame rows.
func (s *Service) ensBacktest(rv []store.SquallFrame, from, now time.Time, raw []GaugeRain, starts []time.Time) error {
	geo := s.geo()
	t0 := time.Now()
	times, avail := make([]time.Time, len(rv)), make([]time.Time, len(rv))
	for i, r := range rv {
		times[i], avail[i] = r.FrameAt, r.FetchedAt
		if avail[i].Sub(times[i]) > 15*time.Minute {
			avail[i] = times[i].Add(10 * time.Minute)
		}
	}
	rvF := buildEnsFrames(false, times, avail, func(i int) *Grid {
		if rv[i].MaxDBZ < rainMotionDBZ {
			return &Grid{W: 1, H: 1, DBZ: []int8{0}} // dry: no need to read it
		}
		return s.loadGrid(rv[i].PNGFile)
	}, geo)
	s.Log.Info("ens backtest: RainViewer frames", "frames", len(rvF), "took_s", round1(time.Since(t0).Seconds()))
	rows, err := s.Store.ListIMSRadarFrames(from.Add(-2*time.Hour), now)
	if err != nil {
		return err
	}
	times, avail = make([]time.Time, len(rows)), make([]time.Time, len(rows))
	for i, r := range rows {
		times[i], avail[i] = r.FrameAt.In(s.TZ), r.FetchedAt.In(s.TZ)
		if d := avail[i].Sub(times[i]); d < 0 || d > 20*time.Minute {
			avail[i] = times[i].Add(imsPublishMin * time.Minute)
		}
	}
	imsF := buildEnsFrames(true, times, avail, func(i int) *Grid { return s.loadIMSGrid(rows[i].PNGFile) }, geo)
	s.Log.Info("ens backtest: IMS frames", "frames", len(imsF), "took_s", round1(time.Since(t0).Seconds()))

	// Gauge tips with no radar rain near the spot are not rain (cleanGauge).
	asRain := func(fs []ensFrame) []rainFrame {
		out := make([]rainFrame, len(fs))
		for i, f := range fs {
			out[i] = rainFrame{FrameAt: f.FrameAt, Near: f.Near}
		}
		return out
	}
	g, dropped := cleanGauge(raw, asRain(rvF), asRain(imsF))
	for _, sp := range dropped {
		fmt.Printf("scoring: not rain: %s, %.1f mm at the gauge, no radar rain within 10 km\n", sp.Start.Format("Mon 2 Jan 15:04"), sp.MM)
	}
	gauge := withReports(g, starts)
	all := append(append([]ensFrame(nil), rvF...), imsF...)
	sort.SliceStable(all, func(i, j int) bool { return all[i].AvailAt.Before(all[j].AvailAt) })

	for _, ims := range []bool{false, true} {
		name := "RainViewer"
		if ims {
			name = "IMS"
		}
		oh, os, on := motionJitter(all, ims, false)
		nh, ns, nn := motionJitter(all, ims, true)
		fmt.Printf("motion %s, median change frame to frame: whole-pixel %.1f° %.1f km/h (%d pairs); fine %.1f° %.1f km/h (%d pairs)\n",
			name, oh, os, on, nh, ns, nn)
	}

	h3, h1 := 3*time.Hour, time.Hour
	steps := []ensCfg{
		{Name: "A live now (whole-pixel motion, any radar's rain blocks 60 min, 1 per 3 h)", RVWet: true, DryFor: h1, Quiet: h3},
		{Name: "B + item 1: only IMS rain or a report blocks", DryFor: h1, Quiet: h3},
		{Name: "B' item 1 with a 30 min block", DryFor: 30 * time.Minute, Quiet: h3},
		{Name: "C + item 2: fine motion", NewMotion: true, DryFor: h1, Quiet: h3},
		{Name: "C' fine motion + RainViewer lag counted", NewMotion: true, LagFix: true, DryFor: h1, Quiet: h3},
	}
	report := func(c ensCfg) {
		a := simulateEns(all, starts, c)
		fmt.Printf("\n== %s: %s\n", c, ensLine(sumScores(dayScores(a, gauge), "")))
		spellReport(a, gauge)
	}
	for _, c := range steps {
		report(c)
	}

	// Ensemble set-ups: in-sample ranking, then leave-one-day-out (choose on
	// the other days, score the day left out) for an honest estimate.
	cands := ensCandidates()
	type res struct {
		c    ensCfg
		days map[string]*RainScore
		tot  RainScore
	}
	rs := make([]res, len(cands))
	daySet := map[string]bool{}
	for i, c := range cands {
		d := dayScores(simulateEns(all, starts, c), gauge)
		rs[i] = res{c, d, sumScores(d, "")}
		for k := range d {
			daySet[k] = true
		}
	}
	s.Log.Info("ens backtest: candidates scored", "n", len(cands), "took_s", round1(time.Since(t0).Seconds()))
	sort.SliceStable(rs, func(i, j int) bool { return rainPoints(rs[i].tot) > rainPoints(rs[j].tot) })
	fmt.Printf("\n== ensemble, best in-sample of %d set-ups (overfit: see the day-out estimate)\n", len(cands))
	for i := 0; i < 12 && i < len(rs); i++ {
		fmt.Printf("#%d %s: %s\n", i+1, rs[i].c, ensLine(rs[i].tot))
	}
	var days []string
	for k := range daySet {
		days = append(days, k)
	}
	sort.Strings(days)
	var cv RainScore
	picked := map[string]int{}
	for _, d := range days {
		bi, bp := 0, math.Inf(-1)
		for i, r := range rs {
			if p := rainPoints(sumScores(r.days, d)); p > bp {
				bi, bp = i, p
			}
		}
		if s := rs[bi].days[d]; s != nil {
			cv.Onsets += s.Onsets
			cv.Warned += s.Warned
			cv.Late += s.Late
			cv.Alerts += s.Alerts
			cv.FalseAlarms += s.FalseAlarms
			cv.Leads = append(cv.Leads, s.Leads...)
		}
		picked[rs[bi].c.String()]++
	}
	fmt.Printf("\n== ensemble, leave-one-day-out over %d days: %s\n", len(days), ensLine(cv))
	for k, n := range picked {
		fmt.Printf("  chosen %d×: %s\n", n, k)
	}
	fmt.Printf("\n== best ensemble in detail\n")
	report(rs[0].c)
	return nil
}
