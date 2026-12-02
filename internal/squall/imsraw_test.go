package squall

import (
	"math"
	"os"
	"testing"
	"time"
)

// aeqd against PROJ (pyproj, the scan's projdef): the spot, KY, two of the
// corners the scan states (which do not agree with each other or with a grid
// centred on the radar, so the grid is placed from projdef and xscale; the
// corners in IMS's radar PDF sit within 1.8 km of that grid, ~0.4 km at the
// spot) and two other points, all within 10 m.
func TestAEQDMatchesPROJ(t *testing.T) {
	for _, c := range []struct{ lat, lon, e, n float64 }{
		{32.8300, 35.0700, 23918.2, 91294.4},
		{32.8512, 35.0616, 23126.2, 93643.6},
		{34.4865, 31.7628, -280366.0, 279048.5},
		{29.6135, 37.7079, 280292.9, -261690.2},
		{33.5000, 36.5000, 156626.4, 166811.9},
		{31.0000, 34.0000, -77797.2, -111364.0},
	} {
		e, n := aeqd(32.007, 34.81456, c.lat, c.lon)
		if math.Abs(e-c.e) > 10 || math.Abs(n-c.n) > 10 {
			t.Errorf("%.4f %.4f: %.1f %.1f m, PROJ %.1f %.1f", c.lat, c.lon, e, n, c.e, c.n)
		}
	}
}

func TestIMSRawGuesses(t *testing.T) {
	last, ok := parseIMSRawName("iltlv.20261202102503.PPI.5598.h5")
	if !ok || last.Seq != 5598 || !last.Scan.Equal(time.Date(2026, 12, 2, 10, 25, 3, 0, time.UTC)) {
		t.Fatalf("parse: %+v %v", last, ok)
	}
	g := imsRawGuesses(last, time.Date(2026, 12, 2, 10, 30, 0, 0, time.UTC))
	if len(g) != 12 || g[0] != "iltlv.20261202103003.PPI.5604.h5" || g[1] != "iltlv.20261202103002.PPI.5604.h5" {
		t.Fatalf("guesses %v", g[:2])
	}
	// The counter wraps at 10000.
	w, _ := parseIMSRawName("iltlv.20261108004003.PPI.9998.h5")
	if g := imsRawGuesses(w, time.Date(2026, 11, 8, 0, 45, 0, 0, time.UTC)); g[0] != "iltlv.20261108004503.PPI.0004.h5" {
		t.Fatalf("wrap: %s", g[0])
	}
}

// IMS_RAW_SAMPLE=<a raw .h5> checks a real scan decodes onto the tile.
func TestDecodeIMSRawSample(t *testing.T) {
	path := os.Getenv("IMS_RAW_SAMPLE")
	if path == "" {
		t.Skip("IMS_RAW_SAMPLE not set")
	}
	g, err := DecodeIMSRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, d := range g.DBZ {
		if d > 0 {
			n++
		}
	}
	t.Logf("rain pixels on the tile: %d, max %d dBZ", n, g.MaxDBZ())
}
