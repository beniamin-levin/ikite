package squall

import (
	"math"
	"sort"
	"time"

	"github.com/ben/ikite-go/internal/models"
)

// Upwind stations whose readings show a gust front before it reaches Kiryat
// Haim: Bat Galim (SW, 8 km — 12 min ahead on 2026-10-06) and Shavei Tzion
// (N, 17 km — ahead when a storm comes from the north-west).
var Upwind = []Station{{"bg", "Bat Galim", 32.833, 34.984}, {"st", "Shavei Tzion", 32.983, 35.079}}

// Station is an upwind meter and where it stands.
type Station struct {
	Loc, Name string
	Lat, Lon  float64
}

const (
	// frontHalfKm is how far either side of a station a gust front reaches
	// along its line: a front moving through Shavei Tzion toward SE still
	// hits Kiryat Haim, one moving toward E passes north of it.
	frontHalfKm = 15.0
	// frontMinKmh: slower than this, the storm's heading says little.
	frontMinKmh = 5.0
)

// FrontPath says where a gust front seen at a station goes.
type FrontPath struct {
	Known      bool    // a heading was measured
	FromRadar  bool    // the heading is the radar's storm motion, not the station's wind
	HeadingDeg float64 // where it moves to
	SpeedKmh   float64 // 0 when only the wind direction is known
	Hits       bool    // the front reaches the target
	ETAMin     float64 // minutes to the target, when Hits and the speed is known
}

// frontPath carries a gust front from the station along the storm's motion
// (measured by comparing radar frames). With no radar motion it falls back
// to the station's wind: the outflow blows the way the front moves.
func frontPath(u Station, c *Confirmation, mo Motion, t Target) FrontPath {
	fp := FrontPath{}
	switch {
	case mo.OK && mo.SpeedKmh >= frontMinKmh:
		fp = FrontPath{Known: true, FromRadar: true, HeadingDeg: mo.HeadingDeg, SpeedKmh: mo.SpeedKmh}
	case c != nil && c.Dir > 0:
		fp = FrontPath{Known: true, HeadingDeg: math.Mod(c.Dir+180, 360)}
	default:
		return fp
	}
	lat := (u.Lat + t.Lat) / 2 * math.Pi / 180
	dN := (t.Lat - u.Lat) * 111.2
	dE := (t.Lon - u.Lon) * 111.2 * math.Cos(lat)
	h := fp.HeadingDeg * math.Pi / 180
	along := dE*math.Sin(h) + dN*math.Cos(h)
	cross := math.Abs(dE*math.Cos(h) - dN*math.Sin(h))
	fp.Hits = along > 0 && cross <= frontHalfKm
	if fp.Hits && fp.SpeedKmh > 0 {
		fp.ETAMin = along / (fp.SpeedKmh / 60)
	}
	return fp
}

const (
	// A gust front at a station: gusts at least this strong…
	confirmGustKt = 18.0
	// …together with rain-cooled air (on 2026-10-06 Bat Galim fell 30.7 → 24.3 °C
	// in five minutes) or a sudden jump in the wind.
	confirmTempDropC = 3.0
	confirmJumpKt    = 10.0
	confirmWindow    = 30 * time.Minute
	confirmMaxAge    = 8 * time.Minute
)

// Confirmation is a station showing a gust front.
type Confirmation struct {
	Loc, Name string
	At        time.Time
	Wind      float64
	Gust      float64
	Dir       float64
	TempDrop  float64 // °C below the warmest reading in the last 30 min; 0 if unknown
	Jump      float64 // kt above the calmest reading in the last 30 min
}

// Confirm checks one station's recent readings (any order).
func Confirm(loc, name string, rows []models.WindReading, now time.Time) *Confirmation {
	if len(rows) == 0 {
		return nil
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Period.Before(rows[j].Period) })
	last := rows[len(rows)-1]
	if now.Sub(last.Period) > confirmMaxAge || last.Gust < confirmGustKt {
		return nil
	}
	maxTemp, minWind := math.Inf(-1), math.Inf(1)
	for _, r := range rows[:len(rows)-1] {
		if last.Period.Sub(r.Period) > confirmWindow {
			continue
		}
		if r.Temp != nil && *r.Temp > maxTemp {
			maxTemp = *r.Temp
		}
		if r.Wind < minWind {
			minWind = r.Wind
		}
	}
	c := &Confirmation{Loc: loc, Name: name, At: last.Period, Wind: last.Wind, Gust: last.Gust, Dir: last.WindDir}
	if last.Temp != nil && !math.IsInf(maxTemp, -1) {
		c.TempDrop = maxTemp - *last.Temp
	}
	if !math.IsInf(minWind, 1) {
		c.Jump = last.Wind - minWind
	}
	if c.TempDrop >= confirmTempDropC || c.Jump >= confirmJumpKt {
		return c
	}
	return nil
}
