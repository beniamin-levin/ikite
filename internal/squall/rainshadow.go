package squall

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// The motion ensemble runs beside the live rain alert in shadow mode (Ben,
// 1 Dec 2026): each frame's chance of rain is worked out and the alerts it
// would send are logged to ens-shadow.log in the archive dir, nothing is sent.
// Replayed over 16 Oct – 1 Dec 2026 it warned 7 of 11 daytime rain spells with
// 1 false alarm (6 of 11 and 2 left one day out), against 7 of 11 with 4 for
// the single-motion rule; compare it live before it replaces that rule.

const (
	ensLiveDBZ      = 15
	ensLiveRadiusKm = 5
	ensLivePMin     = 0.3
	ensLiveTrigMin  = 45
	ensLiveDryFor   = time.Hour
	ensLiveQuiet    = 90 * time.Minute
	// ensShadowSentKey holds the last shadow alert; ensShadowLastKey+"rv"/"ims"
	// each radar's last frame and chance ("2006-01-02 15:04:05 p").
	ensShadowSentKey = "squall_ens_shadow_at"
	ensShadowLastKey = "squall_ens_last_"
	ensShadowLog     = "ens-shadow.log"
)

var ensLiveSpread = EnsSpread{HeadDeg: 8, SpeedFrac: 0.1}

// ensHistory is the radar's frames from fineMaxBaseMin before at up to at
// (oldest first), with g as the frame at at.
func (s *Service) ensHistory(ims bool, at time.Time, g *Grid) []timedGrid {
	from := at.Add(-fineMaxBaseMin * time.Minute)
	var hist []timedGrid
	if ims {
		rows, err := s.Store.ListIMSRadarFrames(from, at.Add(-time.Second))
		if err != nil {
			return nil
		}
		for _, r := range rows {
			hist = append(hist, timedGrid{r.FrameAt.In(s.TZ), s.loadIMSGrid(r.PNGFile)})
		}
	} else {
		rows, err := s.Store.ListSquallFrames(from, at.Add(-time.Second))
		if err != nil {
			return nil
		}
		for _, r := range rows {
			hist = append(hist, timedGrid{r.FrameAt.In(s.TZ), s.loadGrid(r.PNGFile)})
		}
	}
	// A gap breaks the history, as in the replay.
	for i := len(hist) - 1; i >= 0; i-- {
		if hist[i].G == nil {
			hist = hist[i+1:]
			break
		}
	}
	return append(hist, timedGrid{at, g})
}

// ensShadow works out the ensemble's chance of rain for a fresh frame and logs
// the alert it would send. wet: the live rule sees rain over the spot now.
// Errors are only logged: the shadow must never stop the live alerts.
func (s *Service) ensShadow(ims bool, at, now time.Time, g *Grid, wet bool) {
	if s.ArchiveDir == "" || g == nil {
		return
	}
	src, scanAt := "rv", at.Add(-rainViewerLagMin*time.Minute)
	if ims {
		src, scanAt = "ims", at
	}
	var p, eta float64
	var mo Motion
	if !wet && g.MaxDBZ() >= rainMotionDBZ {
		geo := s.geo()
		mo = RainMotionFine(s.ensHistory(ims, at, g), geo)
		etas := ensETAs(g, mo, ensLiveSpread, ensLiveDBZ, ensLiveRadiusKm, ensMinFrac, geo, rainMaxMin)
		p, eta = ensChance(etas, now.Sub(scanAt).Minutes(), ensLiveTrigMin)
	}
	prevAt, prevP := s.lastRainCast(ensShadowLastKey + src)
	_ = s.Store.SetSetting(ensShadowLastKey+src, fmt.Sprintf("%s %g", at.Format(time.DateTime), p))
	if p == 0 {
		return
	}
	confirmed := !prevAt.IsZero() && at.Sub(prevAt) <= 20*time.Minute && prevP >= ensLivePMin
	verdict := "no alert: below the chance"
	switch {
	case p < ensLivePMin:
	case !confirmed:
		verdict = "no alert: not confirmed yet"
	case !rainHour(now):
		verdict = "no alert: outside alert hours"
	case s.wetWithin(at, ensLiveDryFor):
		verdict = "no alert: rain at the spot within the hour"
	case s.settingWithin(ensShadowSentKey, now, ensLiveQuiet):
		verdict = "no alert: one sent within 90 min"
	default:
		verdict = "WOULD ALERT"
		_ = s.Store.SetSetting(ensShadowSentKey, now.Format(time.DateTime))
		s.Log.Info("rain ensemble shadow alert", "radar", src, "frame", at.Format("15:04"), "chance", round1(p*100), "eta", eta)
	}
	line := fmt.Sprintf("%s %-3s frame %s chance %3.0f%% rain in %2.0f min, motion %3.0f° %2.0f km/h: %s\n",
		now.Format(time.DateTime), src, at.Format("15:04"), p*100, eta, mo.HeadingDeg, mo.SpeedKmh, verdict)
	if f, err := os.OpenFile(filepath.Join(s.ArchiveDir, ensShadowLog), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		_, _ = f.WriteString(line)
		_ = f.Close()
	}
}

// wetWithin: rain at the spot (IMS radar or a report) within d before at.
func (s *Service) wetWithin(at time.Time, d time.Duration) bool {
	v, _ := s.Store.GetSetting(rainWetKey)
	t, err := time.ParseInLocation(time.DateTime, v, s.TZ)
	return err == nil && at.Sub(t) < d
}

// settingWithin: the time stored under key is within d before now.
func (s *Service) settingWithin(key string, now time.Time, d time.Duration) bool {
	v, _ := s.Store.GetSetting(key)
	t, err := time.ParseInLocation(time.DateTime, v, s.TZ)
	return err == nil && now.Sub(t) < d
}

// imsStale: no fresh IMS frame has been read, so RainViewer's rain over the
// spot has to stand in for it.
func (s *Service) imsStale(at time.Time) bool {
	if s.ArchiveDir == "" {
		return true
	}
	v, _ := s.Store.GetSetting(imsRainDoneKey)
	t, err := time.ParseInLocation(time.DateTime, v, s.TZ)
	return err != nil || at.Sub(t) > 30*time.Minute
}
