package web

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/ben/ikite-go/internal/squall"
	"github.com/ben/ikite-go/internal/store"
)

// rainBar is one bar of a rain chart.
type rainBar struct {
	Pct   int    // height, % of the chart
	CSS   string // strength class
	Label string // axis label, or ""
	Title string // hover text
	Dim   bool   // low chance (model) or past (radar)
}

type rainPeriod struct {
	Day, Start, End, Dur string
	Strength, Peak       string
	Total                string
	Chance               string
	CSS                  string
}

type rainDay struct {
	Label string
	Bars  []rainBar
	Total string
}

type rainEvent struct {
	When, Kind, Text string
	Report           bool
}

const (
	rainRadarFreshMin = 40  // older radar forecasts are not shown as current
	rainBarMin        = 10  // radar chart bar width, minutes
	rainRadarMin      = 180 // radar chart reach
	rainModelDays     = 3
	rainHistoryDays   = 7
)

// rainCSS is the strength class for a rate in mm/h.
func rainCSS(mmh float64) string {
	switch {
	case mmh >= 50:
		return "r5"
	case mmh >= 10:
		return "r4"
	case mmh >= 2.5:
		return "r3"
	case mmh >= 0.5:
		return "r2"
	case mmh > 0.05:
		return "r1"
	}
	return "r0"
}

// rainPct maps a rate to a bar height: square-root scale, 50 mm/h fills the chart.
func rainPct(mmh float64) int {
	if mmh <= 0.05 {
		return 0
	}
	return int(math.Max(4, math.Min(100, math.Round(math.Sqrt(mmh/50)*100))))
}

func (s *Server) handleRain(w http.ResponseWriter, r *http.Request) {
	tz := s.Cfg.Timezone
	now := time.Now().In(tz)
	data := map[string]any{"Active": "rain", "Now": now.Format("15:04")}

	if c, err := s.Store.LatestRainCast(); err != nil {
		s.Log.Error("rain cast", "err", err)
	} else {
		v := rainRadarView(c, now, tz)
		v["Source"], v["Every"] = "RainViewer", 10
		data["Radar"] = v
	}
	if c, err := s.Store.LatestIMSRainCast(); err != nil {
		s.Log.Error("ims rain cast", "err", err)
	} else {
		v := rainRadarView(c, now, tz)
		v["Source"], v["Every"] = "IMS", 5
		data["IMS"] = v
	}

	from := now.Truncate(time.Hour)
	to := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, tz).AddDate(0, 0, rainModelDays+1)
	if hours, fetched, err := s.Store.ListRainModel(from, to); err != nil {
		s.Log.Error("rain model", "err", err)
	} else {
		periods, days := rainModelView(hours, now, tz)
		data["Periods"] = periods
		data["Days"] = days
		if !fetched.IsZero() {
			data["ModelAt"] = fetched.In(tz).Format("15:04")
		}
	}

	data["Events"] = s.rainEvents(now, tz)
	if v, err := s.Store.GetSetting(squall.RainScaleKey); err == nil {
		k, n := squall.RainScaleText(v)
		if n > 0 {
			data["Tune"] = fmt.Sprintf("RainViewer times are scaled ×%.2f, learned from %d reported rain start%s.", k, n, plural(n))
		}
	}
	if err := s.render(w, r, "rain.html", data); err != nil {
		s.Log.Error("render rain", "err", err)
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// rainRadarView is the radar nowcast card: the spell, its strength and a chart.
func rainRadarView(c *store.RainCast, now time.Time, tz *time.Location) map[string]any {
	if c == nil {
		return map[string]any{"Missing": true}
	}
	frame := c.FrameAt.In(tz)
	v := map[string]any{"Frame": frame.Format("15:04")}
	if now.Sub(frame).Minutes() > rainRadarFreshMin {
		v["Stale"] = true
		return v
	}
	if c.StartMin == nil || c.EndMin == nil {
		v["Dry"] = true
		return v
	}
	k := c.Scale
	if k <= 0 {
		k = 1
	}
	start := frame.Add(time.Duration(*c.StartMin * k * float64(time.Minute)))
	end := frame.Add(time.Duration(*c.EndMin * k * float64(time.Minute)))
	if !end.After(now) && !c.EndOpen {
		v["Dry"] = true
		v["Ended"] = end.Format("15:04")
		return v
	}
	v["Raining"] = !start.After(now)
	v["Start"] = start.Format("15:04")
	v["End"] = end.Format("15:04")
	v["EndOpen"] = c.EndOpen
	v["Dur"] = squall.DurText(end.Sub(start).Minutes())
	if !start.After(now) {
		v["Dur"] = squall.DurText(end.Sub(now).Minutes())
	} else {
		v["In"] = squall.DurText(start.Sub(now).Minutes())
	}
	if c.PeakMMH != nil {
		v["Strength"] = squall.StrengthWord(*c.PeakMMH)
		v["Peak"] = squall.MMText(*c.PeakMMH)
		v["CSS"] = rainCSS(*c.PeakMMH)
	}
	if c.TotalMM != nil {
		v["Total"] = squall.MMText(*c.TotalMM * k)
	}
	v["Where"] = squall.RainWhere(*c)

	// Chart: 10-min bars on the clock from now on, each the highest forecast rate in it.
	curve := squall.ParseCurve(c.Curve)
	t0 := now.Truncate(rainBarMin * time.Minute)
	offset := t0.Sub(frame).Minutes()
	n := rainRadarMin / rainBarMin
	peak := make([]float64, n)
	for i, mmh := range curve {
		m := float64(i)*squall.CurveStepMin*k - offset
		if m < 0 {
			continue
		}
		if j := int(m / rainBarMin); j < n && mmh > peak[j] {
			peak[j] = mmh
		}
	}
	bars := make([]rainBar, n)
	for j, mmh := range peak {
		t := t0.Add(time.Duration(j*rainBarMin) * time.Minute)
		b := rainBar{Pct: rainPct(mmh), CSS: rainCSS(mmh), Title: t.Format("15:04") + "  " + rateTitle(mmh)}
		if t.Minute() == 0 {
			b.Label = t.Format("15:04")
		}
		bars[j] = b
	}
	v["Bars"] = bars
	return v
}

func rateTitle(mmh float64) string {
	if mmh <= 0.05 {
		return "dry"
	}
	return squall.MMText(mmh) + " mm/h"
}

// rainModelView groups the model hours into rain periods and per-day charts.
// An Open-Meteo hour stamped HH:00 holds the rain of the hour before it.
func rainModelView(hours []store.RainModelHour, now time.Time, tz *time.Location) ([]rainPeriod, []rainDay) {
	const wetMM = 0.1
	var periods []rainPeriod
	var cur []store.RainModelHour
	flush := func() {
		if len(cur) == 0 {
			return
		}
		start := cur[0].Period.In(tz).Add(-time.Hour)
		end := cur[len(cur)-1].Period.In(tz)
		var total, peak float64
		chance := -1
		for _, h := range cur {
			total += h.MM
			peak = math.Max(peak, h.MM)
			if h.Prob != nil && *h.Prob > chance {
				chance = *h.Prob
			}
		}
		p := rainPeriod{
			Day:      dayLabel(start, now),
			Start:    start.Format("15:04"),
			End:      end.Format("15:04"),
			Dur:      squall.DurText(end.Sub(start).Minutes()),
			Strength: squall.StrengthWord(peak),
			Peak:     squall.MMText(peak),
			Total:    squall.MMText(total),
			CSS:      rainCSS(peak),
		}
		if chance >= 0 {
			p.Chance = fmt.Sprintf("%d%%", chance)
		}
		periods = append(periods, p)
		cur = nil
	}
	byDay := map[string]*rainDay{}
	var order []string
	for _, h := range hours {
		at := h.Period.In(tz)
		if !at.After(now) {
			continue
		}
		if h.MM >= wetMM {
			cur = append(cur, h)
		} else {
			flush()
		}
		startH := at.Add(-time.Hour)
		key := startH.Format("2006-01-02")
		d := byDay[key]
		if d == nil {
			d = &rainDay{Label: dayLabel(startH, now)}
			byDay[key] = d
			order = append(order, key)
		}
		b := rainBar{Pct: rainPct(h.MM), CSS: rainCSS(h.MM), Title: startH.Format("15:04") + "  " + mmTitle(h.MM, h.Prob)}
		if h.Prob != nil && *h.Prob < 40 {
			b.Dim = true
		}
		if startH.Hour()%6 == 0 {
			b.Label = startH.Format("15")
		}
		d.Bars = append(d.Bars, b)
	}
	flush()
	sort.Strings(order)
	var days []rainDay
	for _, k := range order {
		d := byDay[k]
		var total float64
		for _, h := range hours {
			if h.Period.In(tz).Add(-time.Hour).Format("2006-01-02") == k && h.Period.After(now) {
				total += h.MM
			}
		}
		if total >= wetMM {
			d.Total = squall.MMText(total) + " mm"
		} else {
			d.Total = "dry"
		}
		days = append(days, *d)
	}
	return periods, days
}

func mmTitle(mm float64, prob *int) string {
	s := "dry"
	if mm >= 0.05 {
		s = squall.MMText(mm) + " mm"
	}
	if prob != nil {
		s += fmt.Sprintf(", %d%% chance", *prob)
	}
	return s
}

func dayLabel(t, now time.Time) string {
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	switch int(math.Floor(t.Sub(today).Hours() / 24)) {
	case 0:
		return "Today"
	case 1:
		return "Tomorrow"
	}
	return t.Format("Mon 2 Jan")
}

// rainEvents lists the last week's rain alerts and rain reports, newest first.
func (s *Server) rainEvents(now time.Time, tz *time.Location) []rainEvent {
	from := now.AddDate(0, 0, -rainHistoryDays)
	type ev struct {
		at time.Time
		e  rainEvent
	}
	var all []ev
	if alerts, err := s.Store.ListSquallAlerts(from, now, "rain"); err != nil {
		s.Log.Error("rain alerts", "err", err)
	} else {
		for _, a := range alerts {
			text, _, _ := strings.Cut(a.Message, "\n")
			text = strings.TrimSpace(strings.TrimPrefix(text, "🌧"))
			all = append(all, ev{a.SentAt, rainEvent{Kind: "Alert", Text: text}})
		}
	}
	if reps, err := s.Store.ListRainReports(from, now); err != nil {
		s.Log.Error("rain reports", "err", err)
	} else {
		for _, r := range reps {
			var text string
			switch r.Kind {
			case "start":
				text = "Rain started at " + r.At.In(tz).Format("15:04")
			case "end":
				text = "Rain stopped at " + r.At.In(tz).Format("15:04")
			case "none":
				text = "No rain came"
			default:
				continue
			}
			all = append(all, ev{r.At, rainEvent{Kind: "Report", Text: text, Report: true}})
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].at.After(all[j].at) })
	if len(all) > 20 {
		all = all[:20]
	}
	out := make([]rainEvent, len(all))
	for i, e := range all {
		e.e.When = dayLabel(e.at.In(tz), now) + " " + e.at.In(tz).Format("15:04")
		out[i] = e.e
	}
	return out
}
