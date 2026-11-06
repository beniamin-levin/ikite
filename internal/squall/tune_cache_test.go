package squall

import (
	"reflect"
	"testing"
	"time"
)

// tuneReference is the tuner's search before the ETA cache: Simulate per
// candidate. Tune must pick exactly the same rules.
func tuneReference(frames []ReplayFrame, lightning []LightningSample, storms []time.Time, cur Params, leadKms, speedFactors []float64, geo Geometry) Params {
	cur = cur.Sane()
	best := Evaluate(mergeAlerts(Simulate(frames, cur, geo), SimulateLightning(lightning, cur)), storms)
	after := cur
	leads := []float64{cur.LeadKm}
	if len(leadKms) > 0 {
		leads = appendUnique(leads, round1(median(leadKms)))
	}
	speeds := []float64{cur.SpeedFactor}
	if len(speedFactors) > 0 {
		speeds = appendUnique(speeds, round1(median(speedFactors)))
	}
	for _, dbz := range []int{30, 35, 40, 45} {
		for _, hit := range []float64{5, 8, 12} {
			for _, trig := range []float64{30, 40, 50} {
				for _, lead := range leads {
					for _, sp := range speeds {
						p := cur
						p.DBZ, p.HitKm, p.TriggerMin, p.LeadKm, p.SpeedFactor = dbz, hit, trig, lead, sp
						radar := Simulate(frames, p, geo)
						for _, lk := range []float64{cur.LightningKm, -1, 15, 20, 30, 40} {
							q := p
							q.LightningKm = lk
							q = q.Sane()
							if q == cur {
								continue
							}
							if sc := Evaluate(mergeAlerts(radar, SimulateLightning(lightning, q)), storms); sc.Points > best.Points+1e-9 {
								after, best = q, sc
							}
						}
					}
				}
			}
		}
	}
	return after
}

func TestTuneETACacheMatchesSimulate(t *testing.T) {
	geo := GeometryFor(KiryatHaim)
	storm, hit := syntheticStorm(geo)
	var miss []ReplayFrame // passes 9 km south: a false alarm for loose rules
	for i := 0; i <= 9; i++ {
		ft := at(14, 0, 0).Add(time.Duration(i*10) * time.Minute)
		miss = append(miss, ReplayFrame{FrameAt: ft, AvailAt: ft.Add(7 * time.Minute),
			Grid: cellAt(-50+40.0/60*float64(i*10), -9)})
	}
	LinkMotion(miss, geo)
	both := append(append([]ReplayFrame{}, storm...), miss...)
	cases := []struct {
		name   string
		frames []ReplayFrame
		storms []time.Time
		leads  []float64
		speeds []float64
	}{
		{"storm", storm, []time.Time{hit}, []float64{3}, []float64{1.1}},
		{"false alarm", miss, nil, nil, nil},
		{"both", both, []time.Time{hit}, []float64{3}, nil},
	}
	for _, c := range cases {
		for _, cur := range []Params{DefaultParams(), {DBZ: 45, HitKm: 12, LeadKm: 2, TriggerMin: 30, SpeedFactor: 1.3, MinCellPx: 4, LightningKm: 20}} {
			want := tuneReference(c.frames, nil, c.storms, cur, c.leads, c.speeds, geo)
			got := Tune(c.frames, nil, c.storms, cur, c.leads, c.speeds, geo)
			// When the search finds nothing better, Tune may still adopt the
			// measured lead/speed afterwards (not part of the search).
			searchMoved := want != cur.Sane()
			if (searchMoved || len(c.leads)+len(c.speeds) == 0) && got.After != want {
				t.Errorf("%s from %+v: tuned %+v, reference %+v", c.name, cur, got.After, want)
			}
		}
		for _, trig := range []float64{30, 40, 50} {
			p := DefaultParams()
			p.TriggerMin = trig
			if a, b := Simulate(c.frames, p, geo), simulateETAs(c.frames, threatETAs(c.frames, p, geo), p.Sane().TriggerMin); !reflect.DeepEqual(a, b) {
				t.Errorf("%s trig %.0f: Simulate %v, cached %v", c.name, trig, a, b)
			}
		}
	}
}

func TestTuneETACacheSearchMoves(t *testing.T) {
	// Guard the test above: at least one case must actually move the rules.
	geo := GeometryFor(KiryatHaim)
	var miss []ReplayFrame
	for i := 0; i <= 9; i++ {
		ft := at(14, 0, 0).Add(time.Duration(i*10) * time.Minute)
		miss = append(miss, ReplayFrame{FrameAt: ft, AvailAt: ft.Add(7 * time.Minute), Grid: cellAt(-50+40.0/60*float64(i*10), -9)})
	}
	LinkMotion(miss, geo)
	if want := tuneReference(miss, nil, nil, DefaultParams(), nil, nil, geo); want == DefaultParams().Sane() {
		t.Fatal("reference search did not move: the equivalence test proves little")
	}
}
