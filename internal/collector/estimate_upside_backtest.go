package collector

import (
	"fmt"
	"io"
	"math"
	"sort"
	"time"

	"github.com/ben/ikite-go/internal/estimate"
	"github.com/ben/ikite-go/internal/models"
)

// upsideRule turns one hour's corrected model values into a "could reach" wind.
type upsideRule struct {
	name string
	f    func(p estimate.Point, parts []estimate.Part) float64
}

// weightedQuantile of the corrected values, by blend weight.
func weightedQuantile(parts []estimate.Part, q float64) float64 {
	s := append([]estimate.Part(nil), parts...)
	sort.Slice(s, func(i, j int) bool { return s[i].Value < s[j].Value })
	var cum float64
	for _, p := range s {
		cum += p.Weight
		if cum >= q {
			return p.Value
		}
	}
	return s[len(s)-1].Value
}

func nthHighest(parts []estimate.Part, n int) float64 {
	v := make([]float64, len(parts))
	for i, p := range parts {
		v[i] = p.Value
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(v)))
	if n > len(v) {
		n = len(v)
	}
	return v[n-1]
}

var upsideRules = []upsideRule{
	{"range top (now)", func(p estimate.Point, _ []estimate.Part) float64 { return p.High }},
	{"weighted p75   ", func(_ estimate.Point, ps []estimate.Part) float64 { return weightedQuantile(ps, 0.75) }},
	{"weighted p85   ", func(_ estimate.Point, ps []estimate.Part) float64 { return weightedQuantile(ps, 0.85) }},
	{"2nd highest    ", func(_ estimate.Point, ps []estimate.Part) float64 { return nthHighest(ps, 2) }},
	{"3rd highest    ", func(_ estimate.Point, ps []estimate.Part) float64 { return nthHighest(ps, 3) }},
	{"highest        ", func(_ estimate.Point, ps []estimate.Part) float64 { return nthHighest(ps, 1) }},
}

type upsideHour struct {
	spot, day  string
	hour       int
	meter, est float64
	up         []float64
}

// UpsideBacktest scores candidate "could reach" figures over the last `days`
// days, each day calibrated only on the days before it. Afternoon hours
// (11:00–18:00) only: that is when a strong day shows. Nothing is written.
func (s *EstimateService) UpsideBacktest(w io.Writer, now time.Time, days int) error {
	now = now.In(s.Cfg.Timezone)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.Cfg.Timezone)
	spots, err := s.Store.CollectSpots()
	if err != nil {
		return fmt.Errorf("collect spots: %w", err)
	}
	var rows []upsideHour
	for _, sp := range spots {
		histFrom := today.AddDate(0, 0, -(defaultSetup.historyDays + days))
		obs, err := s.Store.HourlyObserved(sp.ID, histFrom, today, estimateFromHour, estimateToHour)
		if err != nil {
			return fmt.Errorf("%s observed: %w", sp.ID, err)
		}
		past, err := s.Store.ListWindForecastByLocationRange(sp.ID, histFrom, today)
		if err != nil {
			return fmt.Errorf("%s forecasts: %w", sp.ID, err)
		}
		history := pairHistory(obs, groupForecasts(models.FreshForecasts(past, today)))
		for d := days; d >= 1; d-- {
			day := today.AddDate(0, 0, -d)
			dayS := day.Format("2006-01-02")
			cal := fitBeforeWith(history, day, defaultSetup)
			if !cal.Usable() {
				continue
			}
			for _, h := range history {
				if h.day != dayS || h.past.Hour < 11 || h.past.Hour > 18 {
					continue
				}
				p, ok := cal.Estimate(h.past.Hour, h.past.Forecasts)
				if !ok {
					continue
				}
				parts := cal.Parts(h.past.Hour, h.past.Forecasts)
				r := upsideHour{spot: sp.ID, day: dayS, hour: h.past.Hour, meter: h.past.Wind, est: p.Wind}
				for _, u := range upsideRules {
					r.up = append(r.up, math.Max(u.f(p, parts), p.Wind))
				}
				rows = append(rows, r)
			}
		}
	}
	report := func(title string, keep func(upsideHour) bool) {
		var sel []upsideHour
		for _, r := range rows {
			if keep(r) {
				sel = append(sel, r)
			}
		}
		fmt.Fprintf(w, "%s: %d afternoon hours\n", title, len(sel))
		for i, u := range upsideRules {
			scoreUpside(w, u.name, sel, i)
		}
	}
	report("ALL SPOTS", func(upsideHour) bool { return true })
	report("KY + KH", func(r upsideHour) bool { return r.spot == "ky" || r.spot == "kh" })

	// Day by day for KY and KH: the day's highest hour of each figure.
	type dayMax struct {
		meter, est float64
		up         []float64
	}
	var keys []string
	byDay := map[string]*dayMax{}
	for _, r := range rows {
		if r.spot != "ky" && r.spot != "kh" {
			continue
		}
		k := r.day + " " + r.spot
		d := byDay[k]
		if d == nil {
			d = &dayMax{up: make([]float64, len(upsideRules))}
			byDay[k] = d
			keys = append(keys, k)
		}
		d.meter = math.Max(d.meter, r.meter)
		d.est = math.Max(d.est, r.est)
		for i, u := range r.up {
			d.up[i] = math.Max(d.up[i], u)
		}
	}
	sort.Strings(keys)
	fmt.Fprintf(w, "day           spot meter  est  top  p75  p85  2nd  3rd  max\n")
	for _, k := range keys {
		d := byDay[k]
		if d.meter < 12 && d.up[2] < 13 {
			continue
		}
		fmt.Fprintf(w, "%s  %4.1f %4.1f", k, d.meter, d.est)
		for _, u := range d.up {
			fmt.Fprintf(w, " %4.1f", u)
		}
		fmt.Fprintln(w)
	}
	return nil
}

// scoreUpside: hour level, how often the meter went above the figure (want
// ~10–20%: it is an upside, not a promise) and how far above it the estimate
// sat. Day level, per spot-day, the day's highest figure against the meter's
// highest hour: of the days that reached 15 kt, how many were flagged (figure
// ≥ 15), and of the flagged days, how many reached 15 and how many stayed
// under 12 (a false alarm).
func scoreUpside(w io.Writer, name string, rows []upsideHour, i int) {
	var above int
	var lift float64
	type dayAgg struct{ meter, up, est float64 }
	byDay := map[string]*dayAgg{}
	for _, r := range rows {
		if r.meter > r.up[i] {
			above++
		}
		lift += r.up[i] - r.est
		k := r.spot + " " + r.day
		d := byDay[k]
		if d == nil {
			d = &dayAgg{}
			byDay[k] = d
		}
		d.meter = math.Max(d.meter, r.meter)
		d.up = math.Max(d.up, r.up[i])
		d.est = math.Max(d.est, r.est)
	}
	var strong, caught, estCaught, flagged, flaggedOK, flaggedBad int
	for _, d := range byDay {
		if d.meter >= 15 {
			strong++
			if d.up >= 15 {
				caught++
			}
			if d.est >= 15 {
				estCaught++
			}
		}
		if d.up >= 15 {
			flagged++
			if d.meter >= 15 {
				flaggedOK++
			}
			if d.meter < 12 {
				flaggedBad++
			}
		}
	}
	n := float64(max(len(rows), 1))
	fmt.Fprintf(w, "  %s meter above it %3.0f%%  +%.1f kt over estimate | days ≥15: %d, flagged %d (estimate alone %d) | flagged days %d: reached 15 %d, under 12 %d\n",
		name, 100*float64(above)/n, lift/n, strong, caught, estCaught, flagged, flaggedOK, flaggedBad)
}
