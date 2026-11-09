package collector

import (
	"fmt"
	"io"
	"time"

	"github.com/ben/ikite-go/internal/models"
)

// Explain prints, hour by hour, how the estimate for spot on day was built:
// each model's forecast, the bias it was corrected by, its weight, and what
// the meter then measured. Nothing is written.
func (s *EstimateService) Explain(w io.Writer, spot string, day time.Time) error {
	setup := defaultSetup
	day = time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, s.Cfg.Timezone)
	histFrom := day.AddDate(0, 0, -setup.historyDays)
	end := day.AddDate(0, 0, 1)
	obs, err := s.Store.HourlyObserved(spot, histFrom, end, estimateFromHour, estimateToHour)
	if err != nil {
		return fmt.Errorf("observed: %w", err)
	}
	past, err := s.Store.ListWindForecastByLocationRange(spot, histFrom, end)
	if err != nil {
		return fmt.Errorf("forecasts: %w", err)
	}
	past = models.FreshForecasts(past, day)
	cal := fitBeforeWith(pairHistory(obs, groupForecasts(past)), day, setup)
	if !cal.Usable() {
		return fmt.Errorf("%s: too little history", spot)
	}
	byHour := groupForecasts(past)
	meter := map[string]float64{}
	for _, o := range obs {
		meter[wallHour(o.Hour)] = o.Wind
	}
	for h := 9; h <= 18; h++ {
		t := day.Add(time.Duration(h) * time.Hour)
		fc := byHour[wallHour(t)]
		if fc == nil {
			continue
		}
		p, ok := cal.Estimate(h, fc.forecasts)
		if !ok {
			continue
		}
		m, has := meter[wallHour(t)]
		ms := "  —"
		if has {
			ms = fmt.Sprintf("%4.1f", m)
		}
		fmt.Fprintf(w, "%02d:00 estimate %4.1f  meter %s\n", h, p.Wind, ms)
		for _, pt := range cal.Parts(h, fc.forecasts) {
			fmt.Fprintf(w, "   %-8s %4.1f %+5.1f -> %4.1f  w %3.0f%%\n", pt.Model, pt.Raw, -pt.Bias, pt.Value, 100*pt.Weight)
		}
	}
	return nil
}
