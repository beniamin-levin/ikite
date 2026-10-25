package models

import (
	"strings"
	"testing"
	"time"
)

func TestCardinalDirection(t *testing.T) {
	cases := map[float64]string{
		0:   "N",
		45:  "NE",
		90:  "E",
		180: "S",
		270: "W",
		360: "N",
	}
	for angle, want := range cases {
		if got := CardinalDirection(angle); got != want {
			t.Fatalf("CardinalDirection(%v)=%q want %q", angle, got, want)
		}
	}
}

func TestWindCSSClass(t *testing.T) {
	cases := map[float64]string{
		5:  "level0",
		7:  "level1",
		10: "level2",
		14: "level3",
		16: "level3",
		18: "level4",
		25: "level4",
	}
	for wind, want := range cases {
		if got := WindCSSClass(wind); got != want {
			t.Fatalf("WindCSSClass(%v)=%q want %q", wind, got, want)
		}
	}
}

func TestFreshForecasts(t *testing.T) {
	tz, _ := time.LoadLocation("Asia/Jerusalem")
	today := time.Date(2026, 10, 25, 0, 0, 0, 0, tz)
	at := func(d, h int) time.Time { return time.Date(2026, 10, d, h, 0, 0, 0, tz) }
	rows := []WindForecastRow{
		{Model: "same day", Period: at(23, 15), FetchedAt: at(23, 7)},
		{Model: "evening before", Period: at(23, 15), FetchedAt: at(22, 18)},
		{Model: "two days old", Period: at(23, 15), FetchedAt: at(21, 7)},
		{Model: "today, fetched four days ago", Period: at(25, 15), FetchedAt: at(21, 7)},
		{Model: "tomorrow, fetched this morning", Period: at(26, 15), FetchedAt: at(25, 7)},
		{Model: "tomorrow, fetched yesterday morning", Period: at(26, 15), FetchedAt: at(24, 7)},
		{Model: "unknown fetch time", Period: at(23, 15)},
	}
	var got []string
	for _, r := range FreshForecasts(rows, today) {
		got = append(got, r.Model)
	}
	want := []string{"same day", "evening before", "tomorrow, fetched this morning", "unknown fetch time"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("fresh = %q, want %q", got, want)
	}
}
