package collector

import (
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/ben/ikite-go/internal/config"
	"github.com/ben/ikite-go/internal/estimate"
	"github.com/ben/ikite-go/internal/models"
	"github.com/ben/ikite-go/internal/sources/windguru"
	"github.com/ben/ikite-go/internal/store"
)

const (
	// Calibrate on the last estimateHistoryDays of same-day forecasts vs the meter.
	// 30 days, not 60, since 9 Nov 2026: walk-forward over 45 days, 11 spots,
	// 5,316 hours (`estimate -backtest 45`), error 1.94 → 1.92 kt, Kiryat Yam
	// 2.32 → 2.24, Kiryat Haim 2.11 → 2.09, 77% of hours in the range instead of
	// 75%. The models' errors change with the season (summer sea breeze →
	// autumn fronts) and two months averaged the old regime in. 21 days and a
	// 14-day half-life weighting were no better.
	estimateHistoryDays = 30
	// Kiting hours — the same window the forecast overview shows, and the only
	// hours the meters reliably cover.
	estimateFromHour = 6
	estimateToHour   = 21
)

// estimateSetup is how much history calibrates the estimate and whether the
// Windguru archive (wind_forecast_archive) fills hours ikite saved no forecast for.
type estimateSetup struct {
	historyDays int
	archive     bool
	opt         estimate.Options
}

// defaultSetup is what the daily run uses.
var defaultSetup = estimateSetup{historyDays: estimateHistoryDays, archive: false, opt: estimate.DefaultOptions}

// EstimateService writes ikite's blended best-estimate wind for every spot that
// has both a meter and enough model history to calibrate against. It runs after
// each forecast source lands (07:30 and 09:30), so the estimate always reflects
// the newest models.
type EstimateService struct {
	Cfg   *config.Config
	Store *store.Store
	Log   *slog.Logger
}

// Run estimates today-and-forward for each spot. With backfillDays > 0 it first
// replays the previous days one at a time, calibrating each only on days before
// it and estimating from the forecasts stored for it — exactly what the daily
// run would have produced then. Backfilled rows carry today's issued_at, so they
// are distinguishable from ones issued on the day.
func (s *EstimateService) Run(now time.Time, backfillDays int) error {
	now = now.In(s.Cfg.Timezone)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.Cfg.Timezone)

	spots, err := s.Store.CollectSpots()
	if err != nil {
		return fmt.Errorf("collect spots: %w", err)
	}

	var done, skipped, failed int
	for _, sp := range spots {
		n, err := s.runSpot(sp.ID, today, now, backfillDays)
		switch {
		case err != nil:
			failed++
			s.Log.Error("estimate failed", "spot", sp.ID, "err", err)
		case n == 0:
			skipped++
		default:
			done++
		}
	}
	s.Log.Info("estimate done", "spots", done, "skipped", skipped, "failed", failed, "backfill_days", backfillDays)
	if failed > 0 && done == 0 {
		return fmt.Errorf("estimate: all %d attempted spots failed", failed)
	}
	return nil
}

// calibrationMeter: the models' bias at the calibrating spot is applied to
// the meterless spot's own forecasts.
var calibrationMeter = models.CalibrationMeter

// runSpot returns the number of hours estimated for today-and-forward.
func (s *EstimateService) runSpot(spot string, today, now time.Time, backfillDays int) (int, error) {
	setup := defaultSetup
	calSpot := spot
	if m := calibrationMeter[spot]; m != "" {
		// Its past forecasts would pair with another spot's meter, so there is
		// nothing to replay.
		calSpot, backfillDays = m, 0
	}
	histFrom := today.AddDate(0, 0, -(setup.historyDays + backfillDays))

	obs, err := s.Store.HourlyObserved(calSpot, histFrom, today, estimateFromHour, estimateToHour)
	if err != nil {
		return 0, fmt.Errorf("observed: %w", err)
	}
	if len(obs) == 0 {
		s.Log.Info("estimate skipped", "spot", spot, "reason", "no meter data")
		return 0, nil
	}
	past, err := s.Store.ListWindForecastByLocationRange(calSpot, histFrom, today.AddDate(0, 0, -1))
	if err != nil {
		return 0, fmt.Errorf("past forecasts: %w", err)
	}
	future, err := s.Store.ListWindForecastByLocationRange(spot, today, time.Time{})
	if err != nil {
		return 0, fmt.Errorf("forecasts: %w", err)
	}

	past = models.FreshForecasts(past, today)
	future = models.FreshForecasts(future, today)

	pastByHour := groupForecasts(past)
	calHours := pastByHour
	if setup.archive {
		arch, err := s.Store.ListForecastArchive(calSpot, histFrom, today)
		if err != nil {
			return 0, fmt.Errorf("archive: %w", err)
		}
		calHours = withArchive(pastByHour, arch)
	}
	history := pairHistory(obs, calHours)

	// Replay earlier days first, oldest to newest.
	for d := backfillDays; d >= 1; d-- {
		day := today.AddDate(0, 0, -d)
		pts := estimateHours(fitBeforeWith(history, day, setup), pastByHour, day, day.AddDate(0, 0, 1), now)
		if err := s.Store.ReplaceWindEstimate(spot, day, day.AddDate(0, 0, 1), pts); err != nil {
			return 0, fmt.Errorf("backfill %s: %w", day.Format("2006-01-02"), err)
		}
	}

	cal := fitBeforeWith(history, today, setup)
	if !cal.Usable() {
		s.Log.Info("estimate skipped", "spot", spot, "reason", "fewer than two models with enough history",
			"models", len(cal.Models))
		return 0, nil
	}
	pts := estimateHours(cal, groupForecasts(future), today, time.Time{}, now)
	if err := s.Store.ReplaceWindEstimate(spot, today, time.Time{}, pts); err != nil {
		return 0, fmt.Errorf("save: %w", err)
	}
	s.Log.Info("estimate saved", "spot", spot, "calibrated_on", calSpot, "hours", len(pts), "models", cal.ModelNames(),
		"sigma_kt", fmt.Sprintf("%.2f", cal.Sigma))
	return len(pts), nil
}

// hourForecasts is every model's forecast for one wall-clock hour.
type hourForecasts struct {
	period    time.Time
	forecasts []estimate.Forecast
}

// groupForecasts keys on-the-hour forecasts within kiting hours by wall-clock
// hour. Half-hourly rows (openWRF) are dropped: the meter buckets are centred
// on the hour, so a :30 value would be scored against the wrong window.
func groupForecasts(rows []models.WindForecastRow) map[string]*hourForecasts {
	out := map[string]*hourForecasts{}
	for _, r := range rows {
		if r.Wind == nil || r.Period.Minute() != 0 || r.Period.Second() != 0 {
			continue
		}
		if h := r.Period.Hour(); h < estimateFromHour || h > estimateToHour {
			continue
		}
		f := estimate.Forecast{
			Model: windguru.DisplayModelName(r.IDModel, r.Model),
			Wind:  *r.Wind,
			Dir:   -1,
		}
		if r.Gust != nil {
			f.Gust = *r.Gust
		}
		if r.WindDir != nil {
			f.Dir = *r.WindDir
		}
		k := wallHour(r.Period)
		h := out[k]
		if h == nil {
			h = &hourForecasts{period: r.Period}
			out[k] = h
		}
		h.forecasts = append(h.forecasts, f)
	}
	return out
}

type datedPast struct {
	day  string
	past estimate.Past
}

// deadMeterDays finds days the meter reported (near) zero all day: a dead
// sensor, not calm. KH's meter sent only zeros for most of 2025; calibrating on
// those hours taught the estimate that KH blows 5–9 kt less than it does.
func deadMeterDays(obs []models.ObservedHour) map[string]bool {
	peak := map[string]float64{}
	hours := map[string]int{}
	for _, o := range obs {
		d := o.Hour.Format("2006-01-02")
		hours[d]++
		if o.Wind > peak[d] {
			peak[d] = o.Wind
		}
	}
	dead := map[string]bool{}
	for d, n := range hours {
		if n >= 6 && peak[d] < 0.5 {
			dead[d] = true
		}
	}
	return dead
}

// stuckZeroHours finds runs of stuckZeroRun or more consecutive hours with the
// meter at 0 kt while the models' median says at least stuckModelWind. A whole
// dead day is caught by deadMeterDays; this catches a meter that drops out for
// part of a windy day, which would otherwise teach the estimate that the
// models over-forecast.
const (
	stuckZeroWind  = 0.5
	stuckModelWind = 7.0
)

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

func stuckZeroHours(obs []models.ObservedHour, fc map[string]*hourForecasts) map[string]bool {
	const stuckZeroRun = 3
	sorted := append([]models.ObservedHour(nil), obs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Hour.Before(sorted[j].Hour) })
	out := map[string]bool{}
	var run []string
	flush := func() {
		if len(run) >= stuckZeroRun {
			for _, k := range run {
				out[k] = true
			}
		}
		run = run[:0]
	}
	var prev time.Time
	for _, o := range sorted {
		k := wallHour(o.Hour)
		h, ok := fc[k]
		windy := false
		if ok {
			var w []float64
			for _, f := range h.forecasts {
				w = append(w, f.Wind)
			}
			windy = len(w) > 0 && median(w) >= stuckModelWind
		}
		if o.Wind > stuckZeroWind || !windy || (len(run) > 0 && o.Hour.Sub(prev) != time.Hour) {
			flush()
		}
		if o.Wind <= stuckZeroWind && windy {
			run = append(run, k)
		}
		prev = o.Hour
	}
	flush()
	return out
}

func pairHistory(obs []models.ObservedHour, fc map[string]*hourForecasts) []datedPast {
	var out []datedPast
	dead := deadMeterDays(obs)
	stuck := stuckZeroHours(obs, fc)
	for _, o := range obs {
		if dead[o.Hour.Format("2006-01-02")] || stuck[wallHour(o.Hour)] {
			continue
		}
		h, ok := fc[wallHour(o.Hour)]
		if !ok {
			continue
		}
		out = append(out, datedPast{
			day:  o.Hour.Format("2006-01-02"),
			past: estimate.Past{Hour: o.Hour.Hour(), Forecasts: h.forecasts, Wind: o.Wind, GustPeak: o.GustPeak},
		})
	}
	return out
}

// fitBefore calibrates on the estimateHistoryDays before day — never on day
// itself or later, so no estimate is fitted on what it is trying to predict.
func fitBeforeWith(history []datedPast, day time.Time, setup estimateSetup) estimate.Calibration {
	from := day.AddDate(0, 0, -setup.historyDays).Format("2006-01-02")
	to := day.Format("2006-01-02")
	var train []estimate.Past
	for _, h := range history {
		if h.day >= from && h.day < to {
			train = append(train, h.past)
		}
	}
	return estimate.FitWith(train, setup.opt)
}

// withArchive adds archived forecasts to the hours ikite saved, for models
// missing at that hour; a forecast ikite saved itself always wins.
func withArchive(saved map[string]*hourForecasts, arch []models.WindForecastRow) map[string]*hourForecasts {
	out := make(map[string]*hourForecasts, len(saved))
	for k, h := range saved {
		out[k] = &hourForecasts{period: h.period, forecasts: append([]estimate.Forecast(nil), h.forecasts...)}
	}
	for k, a := range groupForecasts(arch) {
		h := out[k]
		if h == nil {
			out[k] = a
			continue
		}
		have := map[string]bool{}
		for _, f := range h.forecasts {
			have[f.Model] = true
		}
		for _, f := range a.forecasts {
			if !have[f.Model] {
				h.forecasts = append(h.forecasts, f)
			}
		}
	}
	return out
}

// estimateHours estimates every grouped hour whose day is in [from, to); a zero
// `to` is open-ended.
func estimateHours(cal estimate.Calibration, fc map[string]*hourForecasts, from, to, issued time.Time) []models.WindEstimate {
	if !cal.Usable() {
		return nil
	}
	fromS := from.Format("2006-01-02")
	toS := ""
	if !to.IsZero() {
		toS = to.Format("2006-01-02")
	}
	var out []models.WindEstimate
	for _, h := range fc {
		day := h.period.Format("2006-01-02")
		if day < fromS || (toS != "" && day >= toS) {
			continue
		}
		p, ok := cal.Estimate(h.period.Hour(), h.forecasts)
		if !ok {
			continue
		}
		out = append(out, models.WindEstimate{
			Period: h.period, Wind: p.Wind, Gust: p.Gust, Low: p.Low, High: p.High,
			Dir: p.Dir, Models: p.Models, IssuedAt: issued,
		})
	}
	return out
}

// wallHour compares hours by their stored wall-clock digits; see ObservedHour.
func wallHour(t time.Time) string { return t.Format("2006-01-02 15") }
