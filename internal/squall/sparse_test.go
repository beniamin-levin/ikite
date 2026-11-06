package squall

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"reflect"
	"sort"
	"testing"
	"time"
)

// A replay from sparse frames with the stored (rounded) motion must give the
// same alerts, observation and tuning as one from full grids.
func TestSparseReplayMatchesFullGrids(t *testing.T) {
	geo := GeometryFor(KiryatHaim)
	full, hit := syntheticStorm(geo)
	// Light rain far off that sparse frames drop: it must not matter.
	for i := range full {
		blob(full[i].Grid, 40, 40, 6, 20)
	}
	sparse := make([]ReplayFrame, len(full))
	for i, f := range full {
		s := ReplayFrame{FrameAt: f.FrameAt, AvailAt: f.AvailAt, Sparse: f.Grid.Sparse(motionDBZ)}
		if f.Motion.OK { // as stored in squall_frame: speed to 0.1 km/h, heading to 1°
			s.Motion = storedMotion(round1(f.Motion.SpeedKmh), math.Round(f.Motion.HeadingDeg))
		}
		sparse[i] = s
	}
	p := DefaultParams()
	for _, dbz := range probeDBZ {
		q := p
		q.DBZ = dbz
		for i := range full {
			a, b := full[i].analyse(q, geo), sparse[i].analyse(q, geo)
			if len(a.Cells) != len(b.Cells) || a.StrongPx != b.StrongPx ||
				(a.Threat == nil) != (b.Threat == nil) ||
				(a.Threat != nil && math.Abs(a.Threat.ETAMin-b.Threat.ETAMin) > 1) {
				t.Fatalf("dbz %d frame %d: full %+v, sparse %+v", dbz, i, a, b)
			}
		}
	}
	if a, b := Simulate(full, p, geo), Simulate(sparse, p, geo); len(a) != len(b) {
		t.Fatalf("alerts: full %v, sparse %v", a, b)
	}
	oa, ob := Observe(full, hit, p, geo), Observe(sparse, hit, p, geo)
	if oa.Storm != ob.Storm || oa.LeadKm != ob.LeadKm || !reflect.DeepEqual(oa.FirstSeen, ob.FirstSeen) {
		t.Fatalf("observe: full %+v, sparse %+v", oa, ob)
	}
	ra := Tune(full, nil, []time.Time{hit}, p, []float64{oa.LeadKm}, nil, geo)
	rb := Tune(sparse, nil, []time.Time{hit}, p, []float64{ob.LeadKm}, nil, geo)
	if ra.After != rb.After {
		t.Fatalf("tune: full %+v, sparse %+v", ra.After, rb.After)
	}
	// The scratch grid is left clean for the next frame.
	g := emptyGrid()
	sparse[0].Sparse.Analyse(Motion{}, p, geo)
	if s := (&SparseGrid{W: g.W, H: g.H}).Analyse(Motion{}, p, geo); s.MaxDBZ != 0 || len(s.Cells) != 0 {
		t.Fatalf("scratch grid kept rain: %+v", s)
	}
}

func TestSparseGridIsSmall(t *testing.T) {
	g := cellAt(-30, 0)
	blob(g, 40, 40, 6, 20) // below the threshold: dropped
	s := g.Sparse(motionDBZ)
	want := 0
	for _, d := range g.DBZ {
		if int(d) >= motionDBZ {
			want++
		}
	}
	if want == 0 || len(s.idx) != want || len(s.dbz) != want {
		t.Fatalf("kept %d pixels, want %d", len(s.idx), want)
	}
}

func TestDecodeNRGBAMatchesGeneric(t *testing.T) {
	im := image.NewNRGBA(image.Rect(0, 0, 64, 48))
	var cols []uint32
	for c := range universalBlue {
		cols = append(cols, c)
	}
	sort.Slice(cols, func(i, j int) bool { return cols[i] < cols[j] })
	for y := 0; y < 48; y++ {
		for x := 0; x < 64; x++ {
			k := y*64 + x
			c := cols[k%len(cols)]
			a := uint8(255)
			switch k % 7 {
			case 3:
				a = 128 // semi-transparent: not rain
			case 5:
				c ^= 0x010101 // not a palette colour
			}
			im.SetNRGBA(x, y, color.NRGBA{uint8(c >> 16), uint8(c >> 8), uint8(c), a})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, im); err != nil {
		t.Fatal(err)
	}
	fast, err := Decode(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	slow := decodeImage(im)
	if !reflect.DeepEqual(fast.DBZ, slow.DBZ) {
		t.Fatal("fast NRGBA decode differs from the generic one")
	}
	rain := 0
	for _, d := range fast.DBZ {
		if d > 0 {
			rain++
		}
	}
	if rain == 0 {
		t.Fatal("no rain decoded")
	}
}

// Analyse reuses its seen buffer: an earlier call must not leak into the next.
func TestAnalyseReuseIsClean(t *testing.T) {
	geo := GeometryFor(KiryatHaim)
	p := DefaultParams()
	b := cellAt(-20, 0)
	want := Analyse(b, Motion{}, p, geo)
	for i := 0; i < 3; i++ {
		a := cellAt(-20, 0)    // same rain: every pixel marked seen
		blob(a, 30, 30, 1, 45) // and a cell too small to keep
		Analyse(a, Motion{}, p, geo)
		if got := Analyse(b, Motion{}, p, geo); len(got.Cells) != len(want.Cells) || got.StrongPx != want.StrongPx {
			t.Fatalf("after reuse: %+v, want %+v", got, want)
		}
	}
}
