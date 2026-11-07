package web

import (
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ben/ikite-go/internal/config"
	"github.com/ben/ikite-go/internal/store"
)

func fp(v float64) *float64 { return &v }
func ip(v int) *int         { return &v }

func TestRainPageRenders(t *testing.T) {
	tz, _ := time.LoadLocation("Asia/Jerusalem")
	now := time.Date(2026, 11, 7, 13, 15, 0, 0, tz)
	c := &store.RainCast{
		FrameAt: time.Date(2026, 11, 7, 13, 10, 0, 0, tz), StartMin: fp(40), EndMin: fp(100),
		PeakMMH: fp(12), TotalMM: fp(4), DistKm: fp(16), BearingDeg: fp(270), SpeedKmh: fp(30), HeadingDeg: fp(90),
		Scale: 0.8, Curve: "0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,1.5,4,12,8,3,1",
	}
	radar := rainRadarView(c, now, tz)
	if radar["Start"] != "13:42" || radar["End"] != "14:30" || radar["Strength"] != "Heavy rain" || radar["Total"] != "3.2" {
		t.Fatalf("radar view %v", radar)
	}
	var hours []store.RainModelHour
	for h := 14; h < 24; h++ {
		mm := 0.0
		if h >= 16 && h <= 18 {
			mm = float64(h - 15)
		}
		hours = append(hours, store.RainModelHour{Period: time.Date(2026, 11, 7, h, 0, 0, 0, tz), MM: mm, Prob: ip(70)})
	}
	periods, days := rainModelView(hours, now, tz)
	if len(periods) != 1 || periods[0].Start != "15:00" || periods[0].End != "18:00" || periods[0].Total != "6" || periods[0].Chance != "70%" {
		t.Fatalf("periods %+v", periods)
	}
	if len(days) != 1 || days[0].Label != "Today" || len(days[0].Bars) != 10 {
		t.Fatalf("days %+v", days)
	}

	s, err := New(&config.Config{Timezone: tz}, nil, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	data := map[string]any{"Active": "rain", "Radar": radar, "Periods": periods, "Days": days,
		"Events": []rainEvent{{When: "Today 13:45", Text: "Rain started at 13:45", Report: true}}, "Tune": "Radar times are scaled ×0.83."}
	if err := s.render(rr, httptest.NewRequest("GET", "/rain", nil), "rain.html", data); err != nil {
		t.Fatal(err)
	}
	body := rr.Body.String()
	for _, want := range []string{"Rain from 13:42 to 14:30", "Heavy rain", "16 km W of the spot", "15:00–18:00", "Rain started at 13:45", `href="/rain" class="active"`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// Dry and stale states render too.
	for _, v := range []map[string]any{{"Missing": true}, rainRadarView(&store.RainCast{FrameAt: now.Add(-time.Hour)}, now, tz), rainRadarView(&store.RainCast{FrameAt: now}, now, tz)} {
		rr := httptest.NewRecorder()
		if err := s.render(rr, httptest.NewRequest("GET", "/rain", nil), "rain.html", map[string]any{"Active": "rain", "Radar": v}); err != nil {
			t.Fatal(err)
		}
	}
}
