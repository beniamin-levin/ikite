package collector

import (
	"fmt"
	"io"
	"math"
	"time"

	"github.com/ben/ikite-go/internal/estimate"
	"github.com/ben/ikite-go/internal/models"
)

// backtestScore accumulates how one calibration method did over held-out hours.
type backtestScore struct {
	n, nStrong, inRange, ng int
	absErr, err, absStrong  float64
	strongErr, gustAbs      float64
	above, below            int // measured above the range's top / below its bottom
	// Hours the estimate itself called ≥ 11 kt: judged by what was forecast,
	// so unlike the ≥15 kt-measured figures they carry no selection bias.
	nCalled              int
	absCalled, errCalled float64
}

func (b *backtestScore) add(p estimate.Point, obs, gustPeak float64) {
	e := p.Wind - obs
	b.n++
	b.absErr += math.Abs(e)
	b.err += e
	switch {
	case obs > p.High:
		b.above++
	case obs < p.Low:
		b.below++
	default:
		b.inRange++
	}
	if p.Wind >= 11 {
		b.nCalled++
		b.absCalled += math.Abs(e)
		b.errCalled += e
	}
	if obs >= 15 {
		b.nStrong++
		b.absStrong += math.Abs(e)
		b.strongErr += e
	}
	if gustPeak > 0 && p.Gust > 0 {
		b.ng++
		b.gustAbs += math.Abs(p.Gust - gustPeak)
	}
}

func (b *backtestScore) merge(o backtestScore) {
	b.n += o.n
	b.nStrong += o.nStrong
	b.inRange += o.inRange
	b.ng += o.ng
	b.absErr += o.absErr
	b.err += o.err
	b.absStrong += o.absStrong
	b.strongErr += o.strongErr
	b.gustAbs += o.gustAbs
	b.above += o.above
	b.below += o.below
	b.nCalled += o.nCalled
	b.absCalled += o.absCalled
	b.errCalled += o.errCalled
}

func (b backtestScore) String() string {
	div := func(x float64, n int) float64 {
		if n == 0 {
			return math.NaN()
		}
		return x / float64(n)
	}
	return fmt.Sprintf("hours %4d  MAE %.2f  bias %+.2f  in-range %3.0f%% (above %2.0f%% below %2.0f%%)  called≥11: %3d h MAE %.2f bias %+.2f  meas≥15: %3d h MAE %.2f bias %+.2f  gust MAE %.2f",
		b.n, div(b.absErr, b.n), div(b.err, b.n), 100*div(float64(b.inRange), b.n),
		100*div(float64(b.above), b.n), 100*div(float64(b.below), b.n),
		b.nCalled, div(b.absCalled, b.nCalled), div(b.errCalled, b.nCalled),
		b.nStrong, div(b.absStrong, b.nStrong), div(b.strongErr, b.nStrong), div(b.gustAbs, b.ng))
}

// Backtest replays the last `days` days (today included) for every spot, each
// day calibrated only on the days before it, exactly as the daily run would
// have, and scores calibration setups against each other. Every setup is
// scored on the same hours with the forecasts ikite really had that day; the
// setups differ only in what they calibrate on. Nothing is written.
func (s *EstimateService) Backtest(w io.Writer, now time.Time, days int) error {
	now = now.In(s.Cfg.Timezone)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.Cfg.Timezone)
	spots, err := s.Store.CollectSpots()
	if err != nil {
		return fmt.Errorf("collect spots: %w", err)
	}
	cur := defaultSetup.opt
	with := func(f func(*estimate.Options)) estimateSetup {
		o := cur
		f(&o)
		return estimateSetup{historyDays: estimateHistoryDays, opt: o}
	}
	withDays := func(n int) estimateSetup {
		return estimateSetup{historyDays: n, opt: cur}
	}
	methods := []struct {
		name  string
		setup estimateSetup
	}{
		{"no direction, no strength", with(func(o *estimate.Options) { *o = estimate.Options{} })},
		{"direction only           ", with(func(o *estimate.Options) { o.ByStrength = false })},
		{"current                  ", defaultSetup},
		{"21 days                  ", withDays(21)},
		{"60 days                  ", withDays(60)},
	}
	maxDays := 0
	for _, m := range methods {
		maxDays = max(maxDays, m.setup.historyDays)
	}
	totals := make([]backtestScore, len(methods))
	for _, sp := range spots {
		histFrom := today.AddDate(0, 0, -(maxDays + days))
		end := today.AddDate(0, 0, 1)
		obs, err := s.Store.HourlyObserved(sp.ID, histFrom, end, estimateFromHour, estimateToHour)
		if err != nil {
			return fmt.Errorf("%s observed: %w", sp.ID, err)
		}
		past, err := s.Store.ListWindForecastByLocationRange(sp.ID, histFrom, today)
		if err != nil {
			return fmt.Errorf("%s forecasts: %w", sp.ID, err)
		}
		arch, err := s.Store.ListForecastArchive(sp.ID, histFrom, end)
		if err != nil {
			return fmt.Errorf("%s archive: %w", sp.ID, err)
		}
		saved := groupForecasts(models.FreshForecasts(past, today))
		history := pairHistory(obs, saved)
		if len(history) == 0 {
			continue
		}
		withArch := history
		if len(arch) > 0 {
			withArch = pairHistory(obs, withArchive(saved, arch))
		}
		scores := make([]backtestScore, len(methods))
		for d := days - 1; d >= 0; d-- {
			day := today.AddDate(0, 0, -d)
			dayS := day.Format("2006-01-02")
			for i, m := range methods {
				train := history
				if m.setup.archive {
					train = withArch
				}
				cal := fitBeforeWith(train, day, m.setup)
				if !cal.Usable() {
					continue
				}
				for _, h := range history {
					if h.day != dayS {
						continue
					}
					if p, ok := cal.Estimate(h.past.Hour, h.past.Forecasts); ok {
						scores[i].add(p, h.past.Wind, h.past.GustPeak)
					}
				}
			}
		}
		if scores[2].n == 0 {
			continue
		}
		fmt.Fprintf(w, "%s (%s), archive hours %d\n", sp.Name, sp.ID, len(arch))
		for i, m := range methods {
			fmt.Fprintf(w, "  %s %s\n", m.name, scores[i])
			totals[i].merge(scores[i])
		}
	}
	fmt.Fprintf(w, "ALL SPOTS\n")
	for i, m := range methods {
		fmt.Fprintf(w, "  %s %s\n", m.name, totals[i])
	}
	return nil
}
