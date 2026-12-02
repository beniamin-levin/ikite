package squall

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ben/ikite-go/internal/models"
	"github.com/ben/ikite-go/internal/notify/telegram"
	"github.com/ben/ikite-go/internal/store"
)

const (
	paramsKey = "squall_params"
	reviewKey = "squall_review_day"
	// analyseTryKey + event id: when its analysis was last started.
	analyseTryKey = "squall_analyse_try_"
	analyseRetry  = time.Hour
	// spotLoc is the meter the alerts are for.
	spotLoc = "kh"
	// Storm alerts are for kiting: 07:00–19:00 only (Ben, 6 Nov 2026). Rain
	// alerts run to 21:00 (rain.go). Frames are archived and storms recorded
	// around the clock regardless.
	alertFromHour, alertToHour = 7, 19
	// Post-storm reports and the daily review are sent in the same hours.
	reportFromHour, reportToHour = alertFromHour, alertToHour
	// Stop archiving frame images when the disk gets this full.
	minFreeBytes = 2 << 30
	// The replay window used for tuning.
	tuneDays    = 60
	radarMapURL = "https://www.rainviewer.com/map.html?loc=32.83,35.07,9"
)

// Service runs one pass: radar, stations, events, reviews.
type Service struct {
	Store *store.Store
	Log   *slog.Logger
	Radar *Client
	TG    *telegram.Client
	// RainTG is the rain bot: rain alerts and Ben's replies. Unset, rain
	// alerts go to TG and no replies are read.
	RainTG     *telegram.Client
	ArchiveDir string
	// IMSData reads the raw radar scans from the IMS data server; nil leaves
	// the IMS rain step on the web images.
	IMSData *IMSData
	TZ      *time.Location
	Target  Target
	// Translate turns IMS's Hebrew warning details into English; nil leaves
	// them out (messages are English only).
	Translate interface {
		HebrewToEnglish(string) (string, error)
	}
}

func (s *Service) geo() Geometry { return GeometryFor(s.Target) }

// Params loads the current rules.
func (s *Service) Params() Params {
	raw, err := s.Store.GetSetting(paramsKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return DefaultParams()
	}
	p := DefaultParams()
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		s.Log.Warn("squall params unreadable; using defaults", "err", err)
		return DefaultParams()
	}
	return p.Sane()
}

func (s *Service) saveParams(p Params) error {
	b, _ := json.Marshal(p.Sane())
	return s.Store.SetSetting(paramsKey, string(b))
}

// Run does one pass. Each step logs its own failure and the rest still run, so
// a radar outage never silences the station alerts.
func (s *Service) Run(now time.Time) error {
	now = now.In(s.TZ)
	p := s.Params()
	var errs []string
	if err := s.rainReplyStep(now); err != nil {
		s.Log.Warn("rain replies", "err", err) // retried next minute
	}
	if err := s.radarStep(now, p); err != nil {
		s.Log.Error("squall radar", "err", err)
		errs = append(errs, "radar: "+err.Error())
	}
	if err := s.lightningStep(now, p); err != nil {
		s.Log.Error("squall lightning", "err", err)
		errs = append(errs, "lightning: "+err.Error())
	}
	if err := s.imsWarningStep(now); err != nil {
		s.Log.Warn("squall ims warnings", "err", err) // a missed IMS fetch is retried next minute
	}
	// The raw scans from the IMS data server first; the web images only while
	// those are missing or stale.
	n, fresh, err := s.archiveIMSRaw(now)
	if err != nil {
		s.Log.Warn("squall ims raw radar", "err", err) // retried next minute; the web images stand in
	} else if n > 0 {
		s.Log.Info("squall ims raw radar archived", "frames", n)
	}
	if !fresh {
		if n, err := s.archiveIMSRadar(now); err != nil {
			s.Log.Warn("squall ims radar archive", "err", err) // a missed IMS fetch is retried in a few minutes
		} else if n > 0 {
			s.Log.Info("squall ims radar archived", "frames", n)
		}
	}
	if err := s.imsRainStep(now); err != nil {
		s.Log.Warn("squall ims rain", "err", err) // RainViewer still covers the rain alerts
	}
	if err := s.stationStep(now); err != nil {
		s.Log.Error("squall stations", "err", err)
		errs = append(errs, "stations: "+err.Error())
	}
	if err := s.eventStep(now); err != nil {
		s.Log.Error("squall events", "err", err)
		errs = append(errs, "events: "+err.Error())
	}
	if err := s.rainModelStep(now); err != nil {
		s.Log.Warn("rain model", "err", err) // retried in half an hour
	}
	if err := s.rainDailyTune(now); err != nil {
		s.Log.Warn("rain tune", "err", err)
	}
	if err := s.dailyReview(now); err != nil {
		s.Log.Error("squall daily review", "err", err)
		errs = append(errs, "review: "+err.Error())
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// ---- radar ----

func (s *Service) radarStep(now time.Time, p Params) error {
	host, frames, err := s.Radar.Frames()
	if err != nil {
		return err
	}
	last, err := s.Store.LatestSquallFrame()
	if err != nil {
		return err
	}
	var prev *Grid
	var prevAt time.Time
	if last != nil {
		prevAt = last.FrameAt
		prev = s.loadGrid(last.PNGFile)
	}
	geo := s.geo()
	rule := DefaultRainRule()
	var newest *ReplayFrame
	var newestScan Scan
	var newestRain RainCast
	var newestConfirmed bool
	lastAt, lastETA := s.lastRainCast(rainLastKey)
	scale := s.rainScale()
	for _, f := range frames {
		at := f.Time.In(s.TZ)
		if last != nil && !at.After(last.FrameAt) {
			continue
		}
		body, err := s.Radar.Tile(host, f)
		if err != nil {
			return err
		}
		g, err := Decode(body)
		if err != nil {
			return err
		}
		rel := s.archive(at, body)
		var mo Motion
		if dt := at.Sub(prevAt).Minutes(); prev != nil && dt > 0 && dt <= 20 {
			mo = MeasureMotion(prev, g, geo, dt)
		}
		sc := Analyse(g, mo, p, geo)
		if err := s.Store.InsertSquallFrame(frameRow(at, now, f.Path, rel, sc)); err != nil {
			return err
		}
		rc := RainNowcast(g, rainMotion(mo, prev, g, geo, at.Sub(prevAt).Minutes()), rule, geo)
		// RainViewer's rain over the spot no longer blocks the alerts while the
		// IMS radar is up: its light echoes blocked the 1 Dec 06:30 rain, and
		// counting only IMS rain and Ben's reports warned 7 of 11 replayed
		// spells against 5, with no more false alarms.
		if rc.Raining() && s.imsStale(at) {
			if err := s.setWet(at); err != nil {
				return err
			}
		}
		if now.Sub(at) <= 25*time.Minute {
			s.ensShadow(false, at, now, g, rc.Raining())
		}
		confirmed := confirms(lastAt, lastETA, at, rc.ETAMin)
		lastAt, lastETA = at, rc.ETAMin
		if err := s.Store.SetSetting(rainLastKey, fmt.Sprintf("%s %g", at.Format(time.DateTime), rc.ETAMin)); err != nil {
			return err
		}
		if err := s.Store.UpsertRainCast(castRow(at, now, rc, scale)); err != nil {
			return err
		}
		prev, prevAt = g, at
		newest = &ReplayFrame{FrameAt: at, AvailAt: now, Grid: g, Motion: mo}
		newestScan, newestRain, newestConfirmed = sc, rc, confirmed
	}
	if newest == nil {
		return nil
	}
	s.Log.Info("squall radar frame", "frame", newest.FrameAt.Format("15:04"), "max_dbz", newestScan.MaxDBZ,
		"cells", len(newestScan.Cells), "motion_ok", newestScan.Motion.OK,
		"speed_kmh", round1(newestScan.Motion.SpeedKmh), "heading", math.Round(newestScan.Motion.HeadingDeg),
		"rain_eta", newestRain.ETAMin)

	// Only the newest frame can raise an alert, and only while it is fresh: the
	// first run backfills two hours of frames that are history, not news.
	if now.Sub(newest.FrameAt) > 25*time.Minute {
		return nil
	}
	if err := s.squallAlert(now, newest, newestScan, p); err != nil {
		return err
	}
	return s.rainAlert(now, newest.FrameAt, newestRain.Scaled(scale), rule, newestConfirmed)
}

// setWet records that rain was over the spot at `at` (the IMS radar, a
// report, or RainViewer while IMS is down); the newest time wins.
func (s *Service) setWet(at time.Time) error {
	if wet, _ := s.Store.GetSetting(rainWetKey); wet >= at.Format(time.DateTime) {
		return nil
	}
	return s.Store.SetSetting(rainWetKey, at.Format(time.DateTime))
}

// imsRainStep runs the rain rule on the IMS frames archived since the last
// run. IMS scans every 5 minutes and its frames are not behind their time
// stamps the way RainViewer's are (rainViewerLagMin), so it often sees the
// rain coming first: replayed over 7 Oct – 29 Nov 2026 with Ben's reported
// starts counted as rain, RainViewer alone warned 4 of 10 daytime spells,
// RainViewer and IMS together 6 of 10, with no more false alarms.
func (s *Service) imsRainStep(now time.Time) error {
	if s.ArchiveDir == "" {
		return nil
	}
	var done time.Time
	if v, _ := s.Store.GetSetting(imsRainDoneKey); v != "" {
		done, _ = time.ParseInLocation(time.DateTime, v, s.TZ)
	}
	from := now.Add(-40 * time.Minute)
	if done.After(from) {
		from = done.Add(-20 * time.Minute) // the frame before, for the motion
	}
	rows, err := s.Store.ListIMSRadarFrames(from, now.Add(time.Hour))
	if err != nil {
		return err
	}
	geo := s.geo()
	rule := IMSRainRule()
	lastAt, lastETA := s.lastRainCast(imsRainLastKey)
	var prev *Grid
	var prevAt, newestAt time.Time
	var newest RainCast
	var newestConfirmed bool
	for _, r := range rows {
		at := r.FrameAt.In(s.TZ)
		g := s.loadIMSGrid(r.PNGFile)
		if !at.After(done) {
			prev, prevAt = g, at
			continue
		}
		newestAt = at
		if g == nil {
			prev = nil
			continue
		}
		var mo Motion
		if dt := at.Sub(prevAt).Minutes(); prev != nil && dt > 0 && dt <= 20 {
			mo = MeasureMotion(prev, g, geo, dt)
		}
		rc := RainNowcast(g, rainMotion(mo, prev, g, geo, at.Sub(prevAt).Minutes()), rule, geo)
		if rc.Raining() {
			if err := s.setWet(at); err != nil {
				return err
			}
		}
		if now.Sub(at) <= 25*time.Minute {
			s.ensShadow(true, at, now, g, rc.Raining())
		}
		newestConfirmed = confirms(lastAt, lastETA, at, rc.ETAMin)
		lastAt, lastETA = at, rc.ETAMin
		// For /rain. IMS times are not scaled: the learned scale is RainViewer's.
		if err := s.Store.UpsertIMSRainCast(castRow(at, r.FetchedAt.In(s.TZ), rc, 1)); err != nil {
			return err
		}
		newest = rc
		prev, prevAt = g, at
	}
	if newestAt.IsZero() {
		return nil
	}
	if err := s.Store.SetSetting(imsRainLastKey, fmt.Sprintf("%s %g", lastAt.Format(time.DateTime), lastETA)); err != nil {
		return err
	}
	if err := s.Store.SetSetting(imsRainDoneKey, newestAt.Format(time.DateTime)); err != nil {
		return err
	}
	s.Log.Info("squall ims rain", "frame", newestAt.Format("15:04"), "rain_eta", newest.ETAMin, "confirmed", newestConfirmed)
	// Only a fresh frame may alert (the first run reads 40 minutes of history).
	if now.Sub(newestAt) > 25*time.Minute {
		return nil
	}
	return s.rainAlert(now, newestAt, newest, rule, newestConfirmed)
}

// lastRainCast reads the previous frame's rain forecast stored under key.
func (s *Service) lastRainCast(key string) (time.Time, float64) {
	v, err := s.Store.GetSetting(key)
	if err != nil || len(v) < len(time.DateTime)+2 {
		return time.Time{}, -1
	}
	at, err := time.ParseInLocation(time.DateTime, v[:len(time.DateTime)], s.TZ)
	if err != nil {
		return time.Time{}, -1
	}
	eta, err := strconv.ParseFloat(v[len(time.DateTime)+1:], 64)
	if err != nil {
		return time.Time{}, -1
	}
	return at, eta
}

// rainAlert warns once per rain spell, 06:00–21:00, when rain is due within
// the trigger, also when a squall alert has just gone out (Ben, 6 Nov 2026).
func (s *Service) rainAlert(now, frameAt time.Time, c RainCast, r RainRule, confirmed bool) error {
	if !rainHour(now) {
		return nil
	}
	eta, ok := RainAlert(c, frameAt, now, r, confirmed)
	if !ok {
		return nil
	}
	if wet, err := s.Store.GetSetting(rainWetKey); err != nil {
		return err
	} else if t, err := time.ParseInLocation(time.DateTime, wet, s.TZ); err == nil && frameAt.Sub(t) < rainDryFor {
		return nil
	}
	if recent, err := s.sentSince("rain", now.Add(-rainQuiet)); err != nil || recent {
		return err
	}
	msg := rainMessage(c, eta, now, s.Target)
	err := s.sendVia(s.rainBot(), "rain", now, &frameAt, &eta, msg)
	if err != nil && s.rainBot() != s.TG {
		// The rain bot failed (not started, token revoked): the storm bot
		// still gets the alert out.
		s.Log.Warn("rain bot send failed; using the storm bot", "err", err)
		return s.send("rain", now, &frameAt, &eta, msg)
	}
	return err
}

// squallAlert sends the radar squall alert when the newest frame calls for it.
func (s *Service) squallAlert(now time.Time, newest *ReplayFrame, newestScan Scan, p Params) error {
	if !alertHour(now) {
		return nil
	}
	eta, ok := ShouldAlert(newestScan, *newest, p)
	if !ok {
		return nil
	}
	if recent, err := s.sentSince("radar", now.Add(-cooldown)); err != nil || recent {
		return err
	}
	msg := radarMessage(newestScan, eta, now, s.Target, s.upwindReporting(now)) + s.imsThunderNote(now)
	frameAt := newest.FrameAt
	return s.send("radar", now, &frameAt, &eta, msg)
}

func frameRow(at, now time.Time, path, rel string, sc Scan) store.SquallFrame {
	f := store.SquallFrame{FrameAt: at, FetchedAt: now, Path: path, PNGFile: rel,
		MaxDBZ: sc.MaxDBZ, StrongPx: sc.StrongPx, Cells: len(sc.Cells), MotionOK: sc.Motion.OK}
	if sc.Motion.OK {
		f.SpeedKmh, f.HeadingDeg = ptr(round1(sc.Motion.SpeedKmh)), ptr(math.Round(sc.Motion.HeadingDeg))
	}
	if len(sc.Cells) > 0 {
		f.NearestKm, f.NearestBearing = ptr(round1(sc.Cells[0].DistKm)), ptr(math.Round(sc.Cells[0].BearingDeg))
	}
	if t := sc.Threat; t != nil {
		f.ThreatETAMin, f.ThreatPassKm = ptr(round1(t.ETAMin)), ptr(round1(t.PassKm))
		d := t.MaxDBZ
		f.ThreatDBZ = &d
	}
	return f
}

// upwindReporting reports whether Bat Galim or Shavei Tzion has sent a reading
// in the last 15 minutes. They are collected 07:00–22:00, so a dawn squall
// (2026-10-18, 06:48) gets no gust-front alert and the radar alert must not
// promise one.
func (s *Service) upwindReporting(now time.Time) bool {
	var locs []string
	for _, u := range Upwind {
		locs = append(locs, u.Loc)
	}
	rows, err := s.Store.ListWindLocationsRange(locs, now.Add(-15*time.Minute), now)
	return err == nil && len(rows) > 0
}

// rainWord names radar reflectivity the way the alert reads it: 36 dBZ is
// moderate rain, not heavy.
func rainWord(dbz int) string {
	switch {
	case dbz >= 50:
		return "Very heavy rain, possibly hail"
	case dbz >= 40:
		return "Heavy rain"
	case dbz >= 30:
		return "Moderate rain"
	}
	return "Light rain"
}

func radarMessage(sc Scan, eta float64, now time.Time, t Target, upwindLive bool) string {
	c := sc.Threat
	arrive := now.Add(time.Duration(math.Max(eta, 0) * float64(time.Minute)))
	var b strings.Builder
	fmt.Fprintf(&b, "⛈ Squall heading for %s\n", t.Name)
	if eta < 3 {
		b.WriteString("It is arriving now.\n")
	} else {
		fmt.Fprintf(&b, "Expected in ~%.0f min (around %s).\n", eta, arrive.Format("15:04"))
	}
	fmt.Fprintf(&b, "%s (%d dBZ) %.0f km %s", rainWord(c.MaxDBZ), c.MaxDBZ, c.DistKm, compass(c.BearingDeg))
	if sc.Motion.OK {
		fmt.Fprintf(&b, ", moving %s at %s", toward(sc.Motion.HeadingDeg), speedText(sc.Motion.SpeedKmh))
	}
	if upwindLive {
		b.WriteString(".\nA second alert follows when Bat Galim or Shavei Tzion feels the gust front.\n")
	} else {
		b.WriteString(".\nBat Galim and Shavei Tzion are not reporting now, so no gust-front alert follows. Watch the radar.\n")
	}
	b.WriteString("Radar (RainViewer): " + radarMapURL)
	return b.String()
}

// archive stores a RainViewer frame image as YYYY/MM/DD/HHMM.png and returns
// the path relative to the archive dir ("" when it was not stored).
func (s *Service) archive(at time.Time, body []byte) string { return s.archiveAs("", at, body) }

func (s *Service) loadGrid(rel string) *Grid {
	if rel == "" || s.ArchiveDir == "" {
		return nil
	}
	body, err := os.ReadFile(filepath.Join(s.ArchiveDir, rel))
	if err != nil {
		return nil
	}
	g, err := Decode(body)
	if err != nil {
		return nil
	}
	return g
}

func freeBytes(dir string) (uint64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, false
	}
	return st.Bavail * uint64(st.Bsize), true
}

// ---- stations ----

func (s *Service) stationStep(now time.Time) error {
	if !alertHour(now) {
		return nil
	}
	locs := []string{spotLoc}
	for _, u := range Upwind {
		locs = append(locs, u.Loc)
	}
	rows, err := s.Store.ListWindLocationsRange(locs, now.Add(-40*time.Minute), now)
	if err != nil {
		return err
	}
	byLoc := map[string][]models.WindReading{}
	for _, r := range rows {
		byLoc[r.Location] = append(byLoc[r.Location], r)
	}
	// Already blowing at the spot: an "arriving" alert would be late news.
	if kh := byLoc[spotLoc]; len(kh) > 0 && kh[len(kh)-1].Wind >= eventMinKt {
		return nil
	}
	var mo Motion
	measured := false
	for _, u := range Upwind {
		c := Confirm(u.Loc, u.Name, byLoc[u.Loc], now)
		if c == nil {
			continue
		}
		if !measured {
			if mo, err = s.recentMotion(now); err != nil {
				return err
			}
			measured = true
		}
		fp := frontPath(u, c, mo, s.Target)
		if fp.Known && !fp.Hits {
			// Moving away from the spot: not worth a ping.
			s.Log.Info("squall: gust front misses the spot, no alert", "station", u.Name, "heading", compass(fp.HeadingDeg), "radar", fp.FromRadar)
			continue
		}
		if recent, err := s.sentSince("station", now.Add(-cooldown)); err != nil || recent {
			return err
		}
		return s.send("station", now, nil, nil, stationMessage(c, fp, now, s.Target))
	}
	return nil
}

// recentMotion is the storm motion over the last 30 min of radar frames: the
// mean of each frame's measured velocity, which smooths the frame-to-frame
// jumps of a single measurement.
func (s *Service) recentMotion(now time.Time) (Motion, error) {
	rows, err := s.Store.ListSquallFrames(now.Add(-30*time.Minute), now)
	if err != nil {
		return Motion{}, err
	}
	var ve, vn float64
	n := 0
	for _, f := range rows {
		if !f.MotionOK || f.SpeedKmh == nil || f.HeadingDeg == nil {
			continue
		}
		m := storedMotion(*f.SpeedKmh, *f.HeadingDeg)
		ve, vn, n = ve+m.VE, vn+m.VN, n+1
	}
	if n < 2 {
		return Motion{}, nil
	}
	ve, vn = ve/float64(n), vn/float64(n)
	head := math.Mod(math.Atan2(ve, vn)*180/math.Pi+360, 360)
	return storedMotion(math.Hypot(ve, vn)*60, head), nil
}

func stationMessage(c *Confirmation, fp FrontPath, now time.Time, t Target) string {
	var b strings.Builder
	fmt.Fprintf(&b, "💨 Gust front at %s: %.0f kt, gusting %.0f, from %s", c.Name, c.Wind, c.Gust, compass(c.Dir))
	if c.TempDrop >= confirmTempDropC {
		fmt.Fprintf(&b, ", %.1f °C colder", c.TempDrop)
	}
	b.WriteString(".\n")
	switch {
	case fp.Known && fp.FromRadar:
		eta := math.Max(fp.ETAMin, 5)
		fmt.Fprintf(&b, "Radar shows the storm moving %s at %s: expected at %s in ~%.0f min (around %s).",
			toward(fp.HeadingDeg), speedText(fp.SpeedKmh), t.Name, eta, now.Add(time.Duration(eta*float64(time.Minute))).Format("15:04"))
	case fp.Known:
		fmt.Fprintf(&b, "No storm motion on the radar; the wind there blows %s, so it should reach %s in 10–20 minutes.",
			toward(fp.HeadingDeg), t.Name)
	default:
		fmt.Fprintf(&b, "Direction unknown; it may reach %s in 10–20 minutes.", t.Name)
	}
	return b.String()
}

// ---- events and post-storm analysis ----

func (s *Service) eventStep(now time.Time) error {
	rows, err := s.Store.ListWindLocationsRange([]string{spotLoc}, now.Add(-6*time.Hour), now)
	if err != nil {
		return err
	}
	for _, e := range FindEvents(rows) {
		ev := store.SquallEvent{Location: spotLoc, StartAt: e.Start, PeakWind: e.PeakWind, PeakGust: e.PeakGust,
			PeakAt: e.PeakAt, Baseline: round1(e.Baseline)}
		if !e.End.IsZero() {
			end := e.End
			ev.EndAt = &end
		}
		if e.DirDeg > 0 {
			ev.DirDeg = ptr(e.DirDeg)
		}
		if err := s.Store.UpsertSquallEvent(ev); err != nil {
			return err
		}
	}
	if h := now.Hour(); h < reportFromHour || h >= reportToHour {
		return nil
	}
	events, err := s.Store.ListSquallEvents(spotLoc, now.AddDate(0, 0, -3), now)
	if err != nil {
		return err
	}
	for _, e := range events {
		if e.AnalyzedAt != nil {
			continue
		}
		if e.EndAt == nil && now.Sub(e.StartAt) < 2*time.Hour {
			continue // still blowing
		}
		// An analysis that fails or is killed must not rerun every minute: the
		// replay is heavy. Note the attempt first and retry at most hourly.
		tryKey := fmt.Sprintf("%s%d", analyseTryKey, e.ID)
		if last, _ := s.Store.GetSetting(tryKey); last != "" {
			if t, err := time.ParseInLocation(time.DateTime, last, s.TZ); err == nil && now.Sub(t) < analyseRetry {
				continue
			}
		}
		if err := s.Store.SetSetting(tryKey, now.Format(time.DateTime)); err != nil {
			return err
		}
		if err := s.analyse(now, e); err != nil {
			return fmt.Errorf("analyse %s: %w", e.StartAt.Format("2006-01-02 15:04"), err)
		}
	}
	return nil
}

// replay loads the stored radar frames (with their images) and lightning
// frames for [from, to].
func (s *Service) replay(from, to time.Time) ([]ReplayFrame, []LightningSample, error) {
	rows, err := s.Store.ListSquallFrames(from, to)
	if err != nil {
		return nil, nil, err
	}
	lrows, err := s.Store.ListSquallLightning(from, to)
	if err != nil {
		return nil, nil, err
	}
	samples := make([]LightningSample, 0, len(lrows))
	for _, l := range lrows {
		ls := LightningSample{FrameAt: l.FrameAt, AvailAt: l.FetchedAt, ThreatKm: math.Inf(1)}
		// Backfilled frames were fetched late; credit the usual ~12 min delay.
		if ls.AvailAt.Sub(ls.FrameAt) > 20*time.Minute {
			ls.AvailAt = ls.FrameAt.Add(12 * time.Minute)
			ls.Backfilled = true
		}
		if l.ThreatKm != nil {
			ls.ThreatKm = *l.ThreatKm
		}
		if l.ThreatBearing != nil {
			ls.ThreatBrg = *l.ThreatBearing
		}
		samples = append(samples, ls)
	}
	out := make([]ReplayFrame, 0, len(rows))
	for _, r := range rows {
		f := ReplayFrame{FrameAt: r.FrameAt, AvailAt: r.FetchedAt}
		// Frames older than the backfill were fetched late; never credit them
		// with being available later than ~10 min after the scan.
		if f.AvailAt.Sub(f.FrameAt) > 15*time.Minute {
			f.AvailAt = f.FrameAt.Add(10 * time.Minute)
		}
		// The motion the live run measured when the frame came in: the same
		// MeasureMotion on the same pair of frames, without redoing it here.
		if r.MotionOK && r.SpeedKmh != nil && r.HeadingDeg != nil {
			f.Motion = storedMotion(*r.SpeedKmh, *r.HeadingDeg)
		}
		// Keep only the rain analysis can use (every threshold is >= motionDBZ),
		// not the full grid: thousands of full grids do not fit in memory.
		if r.MaxDBZ >= motionDBZ {
			if g := s.loadGrid(r.PNGFile); g != nil {
				f.Sparse = g.Sparse(motionDBZ)
			}
		}
		out = append(out, f)
	}
	return out, samples, nil
}

func (s *Service) analyse(now time.Time, e store.SquallEvent) error {
	p := s.Params()
	geo := s.geo()
	frames, lightning, err := s.replay(now.AddDate(0, 0, -tuneDays), now)
	if err != nil {
		return err
	}
	ob := Observe(frames, e.StartAt, p, geo)
	ObserveLightning(&ob, lightning, e.StartAt, p)
	hasLightning := len(lightning) > 0 && lightning[0].FrameAt.Before(e.StartAt.Add(-time.Hour))

	e.Kind = "unknown"
	switch {
	case ob.Storm:
		e.Kind = "storm"
		e.ObsLeadKm = ptr(round1(ob.LeadKm))
		if ob.SpeedFactor > 0 {
			e.ObsSpeedFactor = ptr(round1(ob.SpeedFactor))
		}
	case ob.LightningNearKm <= stormCellKm:
		e.Kind = "storm" // no radar cell on record, but lightning close by: a thunderstorm
	case ob.HasRadar || hasLightning:
		e.Kind = "dry"
	}

	alerts, err := s.Store.ListSquallAlerts(e.StartAt.Add(-alertWindow), e.StartAt, "radar", "lightning", "station")
	if err != nil {
		return err
	}
	leads := map[string]float64{"radar": -1, "lightning": -1, "station": -1}
	for _, a := range alerts {
		if l := e.StartAt.Sub(a.SentAt).Minutes(); l > leads[a.Kind] {
			leads[a.Kind] = l
		}
	}
	if best := math.Max(leads["radar"], math.Max(leads["lightning"], leads["station"])); best >= 0 {
		e.AlertLeadMin = ptr(round1(best))
	}

	// Tune on every storm the archive covers, this one included.
	var tr *TuneResult
	if e.Kind == "storm" && (len(frames) > 0 || len(lightning) > 0) {
		from := now
		if len(frames) > 0 {
			from = frames[0].FrameAt
		}
		if len(lightning) > 0 && lightning[0].FrameAt.Before(from) {
			from = lightning[0].FrameAt
		}
		storms, leadKms, speeds, err := s.stormHistory(now, from, e)
		if err != nil {
			return err
		}
		res := Tune(frames, lightning, storms, p, leadKms, speeds, geo)
		tr = &res
		if res.Changed {
			if err := s.saveParams(res.After); err != nil {
				return err
			}
		}
		before, _ := json.Marshal(res.Before)
		after, _ := json.Marshal(res.After)
		id := e.ID
		if err := s.Store.InsertSquallTuning(now, &id, string(before), string(after),
			res.ScoreBefore.Points, res.ScoreAfter.Points, Diff(res.Before, res.After)); err != nil {
			return err
		}
		one := Evaluate(mergeAlerts(Simulate(frames, res.After, geo), SimulateLightning(lightning, res.After)), []time.Time{e.StartAt})
		if len(one.Leads) == 1 && one.Leads[0] >= 0 {
			e.ReplayLeadMin = ptr(round1(one.Leads[0]))
		}
	}

	e.Report = eventReport(e, ob, leads, tr, p, s.Target)
	e.AnalyzedAt = &now
	if err := s.Store.SaveSquallAnalysis(e); err != nil {
		return err
	}
	return s.send("report", now, nil, nil, e.Report)
}

// stormHistory lists the radar-visible storms since the archive began, with the
// measurements taken from each.
func (s *Service) stormHistory(now, archiveFrom time.Time, cur store.SquallEvent) (starts []time.Time, leadKms, speeds []float64, err error) {
	events, err := s.Store.ListSquallEvents(spotLoc, archiveFrom.Add(2*time.Hour), now)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, ev := range events {
		if ev.ID == cur.ID {
			ev = cur
		}
		if ev.Kind != "storm" {
			continue
		}
		starts = append(starts, ev.StartAt)
		if ev.ObsLeadKm != nil {
			leadKms = append(leadKms, *ev.ObsLeadKm)
		}
		if ev.ObsSpeedFactor != nil {
			speeds = append(speeds, *ev.ObsSpeedFactor)
		}
	}
	return starts, leadKms, speeds, nil
}

func eventReport(e store.SquallEvent, ob Observation, leads map[string]float64, tr *TuneResult, p Params, t Target) string {
	radarLead, lightningLead, stationLead := leads["radar"], leads["lightning"], leads["station"]
	var b strings.Builder
	fmt.Fprintf(&b, "📊 Squall report — %s, %s\n", t.Name, e.StartAt.Format("Mon 2 Jan 15:04"))
	fmt.Fprintf(&b, "Wind %.0f → %.0f kt (gust %.0f)", e.Baseline, e.PeakWind, e.PeakGust)
	if e.DirDeg != nil {
		fmt.Fprintf(&b, " from %s", compass(*e.DirDeg))
	}
	if e.EndAt != nil {
		fmt.Fprintf(&b, ", lasted %.0f min", e.EndAt.Sub(e.StartAt).Minutes())
	}
	b.WriteString(".\n\n")

	b.WriteString("Warning: ")
	switch {
	case radarLead >= usefulLeadMin:
		fmt.Fprintf(&b, "radar alert %.0f min ahead ✅", radarLead)
	case radarLead >= 0:
		fmt.Fprintf(&b, "radar alert only %.0f min ahead ⚠️", radarLead)
	default:
		b.WriteString("no radar alert ❌")
	}
	if lightningLead >= 0 {
		fmt.Fprintf(&b, "; lightning alert %.0f min ahead", lightningLead)
	}
	if stationLead >= 0 {
		fmt.Fprintf(&b, "; station alert %.0f min ahead", stationLead)
	}
	b.WriteString(".\n")

	switch e.Kind {
	case "unknown":
		b.WriteString("Radar and lightning: no frames around the start (archive gap), so nothing to learn from this one.\n")
		return b.String()
	case "dry":
		b.WriteString("No heavy rain or lightning within 30 km when it hit — a dry gust (sea-breeze front or downslope wind). " +
			"Radar and lightning cannot warn of these; only the station alert can. Not used for tuning.\n")
		return b.String()
	}

	if ob.Storm {
		fmt.Fprintf(&b, "Radar: %d dBZ core %.1f km away when the wind hit", ob.CoreDBZ, ob.LeadKm)
		if ob.SpeedKmh > 0 {
			fmt.Fprintf(&b, "; storm moving %s at %s", toward(ob.HeadingDeg), speedText(ob.SpeedKmh))
		}
		b.WriteString(".\n")
	} else {
		b.WriteString("Radar: no frames with a heavy cell close by on record.\n")
	}
	if !math.IsInf(ob.LightningNearKm, 1) {
		fmt.Fprintf(&b, "Lightning: came within %.0f km on the sea side", ob.LightningNearKm)
		if ob.LightningLead >= 0 {
			fmt.Fprintf(&b, "; inside the %s range %.0f min before it hit", lightningLabel(p.LightningKm), ob.LightningLead)
		}
		b.WriteString(".\n")
	}
	if l, ok := ob.FirstSeen[p.DBZ]; ok && ob.Storm && l >= 0 {
		fmt.Fprintf(&b, "First projected to hit %.0f min before it did (at %d dBZ).\n", l, p.DBZ)
	}
	if ob.SpeedFactor > 0 {
		switch {
		case ob.SpeedFactor > 1.15:
			fmt.Fprintf(&b, "It arrived faster than projected (×%.1f).\n", ob.SpeedFactor)
		case ob.SpeedFactor < 0.87:
			fmt.Fprintf(&b, "It arrived slower than projected (×%.1f).\n", ob.SpeedFactor)
		}
	}

	if tr != nil {
		b.WriteString("\nTuning (replayed over every stored storm and false alarm):\n")
		if tr.Changed {
			fmt.Fprintf(&b, "Changed: %s.\n", Diff(tr.Before, tr.After))
		} else {
			b.WriteString("Rules unchanged — nothing scored better.\n")
		}
		fmt.Fprintf(&b, "Before: %s.\nAfter:  %s.\n", tr.ScoreBefore, tr.ScoreAfter)
		if e.ReplayLeadMin != nil {
			fmt.Fprintf(&b, "With the new rules this storm would have been flagged %.0f min ahead.\n", *e.ReplayLeadMin)
		}
	}

	// What could still be improved.
	var ideas []string
	best, bestDBZ := -1.0, 0
	for _, dbz := range probeDBZ {
		if l := ob.FirstSeen[dbz]; l > best {
			best, bestDBZ = l, dbz
		}
	}
	switch {
	case !ob.Storm:
		// No radar cell to learn from; the lightning range is still tuned.
	case best < 0:
		ideas = append(ideas, "the radar never projected this cell onto the spot — it likely formed or turned toward the bay inside 10 km; only the station alert can catch these")
	case best < usefulLeadMin:
		ideas = append(ideas, fmt.Sprintf("even the most sensitive setting (%d dBZ) saw it only %.0f min ahead — the cell grew close to shore, so radar alone can't give 20 min for storms like this", bestDBZ, best))
	case bestDBZ < p.DBZ && (tr == nil || tr.After.DBZ > bestDBZ):
		ideas = append(ideas, fmt.Sprintf("weaker rain (%d dBZ) showed it %.0f min ahead; lowering the threshold would help if it doesn't add false alarms (the tuner keeps checking)", bestDBZ, best))
	}
	if ob.LightningLead >= usefulLeadMin && lightningLead < 0 && radarLead < 0 && alertHour(e.StartAt) {
		if ob.LightningBackfilled {
			ideas = append(ideas, fmt.Sprintf("lightning wasn't being collected live yet (replayed afterwards) — live, the lightning alert would have come %.0f min ahead", ob.LightningLead))
		} else {
			ideas = append(ideas, fmt.Sprintf("lightning was inside range %.0f min ahead but no lightning alert went out — check the lightning feed was up", ob.LightningLead))
		}
	}
	if math.Max(radarLead, lightningLead) < 0 && e.ReplayLeadMin != nil && *e.ReplayLeadMin >= usefulLeadMin && !alertHour(e.StartAt) {
		ideas = append(ideas, "it hit outside alert hours, so no message was sent")
	}
	if len(ideas) > 0 {
		b.WriteString("\nWhat would improve it: " + strings.Join(ideas, "; ") + ".\n")
	}
	return b.String()
}

// dailyReview, at the first message hour (07:00), looks back at yesterday and
// re-tunes when radar alerts fired without a squall following — false alarms
// are the other half of the score.
func (s *Service) dailyReview(now time.Time) error {
	if now.Hour() != reportFromHour {
		return nil
	}
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.TZ)
	dayStart := midnight.AddDate(0, 0, -1)
	day := dayStart.Format("2006-01-02")
	if done, _ := s.Store.GetSetting(reviewKey); done >= day {
		return nil
	}
	if err := s.Store.SetSetting(reviewKey, day); err != nil {
		return err
	}
	alerts, err := s.Store.ListSquallAlerts(dayStart, midnight, "radar", "lightning")
	if err != nil || len(alerts) == 0 {
		return err
	}
	events, err := s.Store.ListSquallEvents(spotLoc, dayStart, now)
	if err != nil {
		return err
	}
	var falseAlarms int
	for _, a := range alerts {
		hit := false
		for _, e := range events {
			if !e.StartAt.Before(a.SentAt) && e.StartAt.Sub(a.SentAt) <= falseAlarmWindow {
				hit = true
			}
		}
		if !hit {
			falseAlarms++
		}
	}
	if falseAlarms == 0 {
		return nil
	}

	p := s.Params()
	frames, lightning, err := s.replay(now.AddDate(0, 0, -tuneDays), now)
	if err != nil || (len(frames) == 0 && len(lightning) == 0) {
		return err
	}
	from := now
	if len(frames) > 0 {
		from = frames[0].FrameAt
	}
	if len(lightning) > 0 && lightning[0].FrameAt.Before(from) {
		from = lightning[0].FrameAt
	}
	storms, leadKms, speeds, err := s.stormHistory(now, from, store.SquallEvent{})
	if err != nil {
		return err
	}
	res := Tune(frames, lightning, storms, p, leadKms, speeds, s.geo())
	if res.Changed {
		if err := s.saveParams(res.After); err != nil {
			return err
		}
	}
	before, _ := json.Marshal(res.Before)
	after, _ := json.Marshal(res.After)
	if err := s.Store.InsertSquallTuning(now, nil, string(before), string(after),
		res.ScoreBefore.Points, res.ScoreAfter.Points, "daily false-alarm review: "+Diff(res.Before, res.After)); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "🔎 Squall check, %s: %d of the day's %d radar/lightning alerts had no squall at %s.\n",
		dayStart.Format("Mon 2 Jan"), falseAlarms, len(alerts), s.Target.Name)
	if res.Changed {
		fmt.Fprintf(&b, "Changed: %s.\n", Diff(res.Before, res.After))
	} else {
		b.WriteString("Rules unchanged — tightening them would have cost a real warning.\n")
	}
	fmt.Fprintf(&b, "Before: %s.\nAfter:  %s.", res.ScoreBefore, res.ScoreAfter)
	return s.send("review", now, nil, nil, b.String())
}

// ---- helpers ----

func (s *Service) sentSince(kind string, since time.Time) (bool, error) {
	alerts, err := s.Store.ListSquallAlerts(since, since.Add(24*time.Hour), kind)
	return len(alerts) > 0, err
}

func (s *Service) send(kind string, now time.Time, frameAt *time.Time, eta *float64, msg string) error {
	return s.sendVia(s.TG, kind, now, frameAt, eta, msg)
}

func (s *Service) sendVia(tg *telegram.Client, kind string, now time.Time, frameAt *time.Time, eta *float64, msg string) error {
	if err := tg.Send(msg); err != nil {
		return fmt.Errorf("telegram %s: %w", kind, err)
	}
	s.Log.Info("squall alert sent", "kind", kind)
	var e *float64
	if eta != nil {
		e = ptr(round1(*eta))
	}
	return s.Store.InsertSquallAlert(store.SquallAlert{Kind: kind, SentAt: now, FrameAt: frameAt, ETAMin: e, Message: msg})
}

func alertHour(t time.Time) bool { return t.Hour() >= alertFromHour && t.Hour() < alertToHour }

func ptr[T any](v T) *T { return &v }

var points16 = []string{"N", "NNE", "NE", "ENE", "E", "ESE", "SE", "SSE", "S", "SSW", "SW", "WSW", "W", "WNW", "NW", "NNW"}

func compass(deg float64) string {
	return points16[int(math.Mod(deg+11.25+360, 360)/22.5)%16]
}

// speedText is a storm's speed in km/h with knots in brackets: "26 km/h (14 kt)".
func speedText(kmh float64) string {
	return fmt.Sprintf("%.0f km/h (%.0f kt)", kmh, kmh/1.852)
}

// toward phrases a heading: "toward ENE".
func toward(deg float64) string { return "toward " + compass(deg) }

// ---- lightning ----

// lightningStep fetches every published lightning frame not yet stored (up to
// 12 per run) and alerts on the newest when flashes are close on the sea side.
func (s *Service) lightningStep(now time.Time, p Params) error {
	last, err := s.Store.LatestSquallLightning()
	if err != nil {
		return err
	}
	next := now.Add(-time.Hour).Truncate(lightningStep)
	if !last.IsZero() && last.Add(lightningStep).After(next) {
		next = last.Add(lightningStep)
	}
	var newest *LightningScan
	var newestAt time.Time
	for n := 0; n < 12 && !next.After(now.Add(-lightningStep)); n++ {
		at, sc, err := s.fetchLightning(next, now)
		if err == errNotPublished {
			break
		}
		if err != nil {
			return err
		}
		newest, newestAt = &sc, at
		next = next.Add(lightningStep)
	}
	if newest == nil {
		return nil
	}
	km, on := p.lightningOn()
	if !on || newest.ThreatKm > km || now.Sub(newestAt) > 30*time.Minute || !alertHour(now) {
		return nil
	}
	if recent, err := s.sentSince("lightning", now.Add(-cooldown)); err != nil || recent {
		return err
	}
	msg := lightningMessage(*newest, newestAt, s.Target) + s.imsThunderNote(now)
	return s.send("lightning", now, &newestAt, nil, msg)
}

// fetchLightning downloads, archives (frames with flashes only) and records one
// lightning frame.
func (s *Service) fetchLightning(slot, now time.Time) (time.Time, LightningScan, error) {
	at := slot.In(s.TZ)
	body, err := s.Radar.LightningFrame(slot)
	if err != nil {
		return at, LightningScan{}, err
	}
	sc, err := AnalyseLightning(body, s.Target)
	if err != nil {
		return at, sc, err
	}
	rel := ""
	if sc.Px > 0 {
		rel = s.archiveAs("lightning", at, body)
	}
	row := store.SquallLightning{FrameAt: at, FetchedAt: now, PNGFile: rel, Px: sc.Px, Within40Px: sc.Within40Px}
	if !math.IsInf(sc.NearestKm, 1) {
		row.NearestKm, row.NearestBearing = ptr(round1(sc.NearestKm)), ptr(math.Round(sc.NearestBrg))
	}
	if !math.IsInf(sc.ThreatKm, 1) {
		row.ThreatKm, row.ThreatBearing = ptr(round1(sc.ThreatKm)), ptr(math.Round(sc.ThreatBrg))
	}
	if err := s.Store.InsertSquallLightning(row); err != nil {
		return at, sc, err
	}
	if sc.Px > 0 {
		s.Log.Info("squall lightning", "frame", at.Format("15:04"), "px", sc.Px, "nearest_km", row.NearestKm, "threat_km", row.ThreatKm)
	}
	return at, sc, nil
}

// BackfillLightning stores lightning frames for [from, to] (for replaying a
// storm that hit before lightning was being collected).
func (s *Service) BackfillLightning(from, to, now time.Time) (int, error) {
	n, failed := 0, 0
	for t := from.Truncate(lightningStep); !t.After(to); t = t.Add(lightningStep) {
		_, _, err := s.fetchLightning(t, now)
		if err != nil && err != errNotPublished {
			// EUMETSAT answers the odd frame with a 500; one retry, then move on.
			time.Sleep(2 * time.Second)
			_, _, err = s.fetchLightning(t, now)
		}
		switch {
		case err == nil:
			n++
		case err == errNotPublished:
		default:
			failed++
			s.Log.Warn("lightning backfill frame", "frame", t.Format("15:04"), "err", err)
		}
	}
	if failed > 0 {
		return n, fmt.Errorf("%d frames failed", failed)
	}
	return n, nil
}

func lightningMessage(sc LightningScan, at time.Time, t Target) string {
	var b strings.Builder
	fmt.Fprintf(&b, "⚡ Lightning %.0f km %s of %s (%s)\n", sc.ThreatKm, compass(sc.ThreatBrg), t.Name, at.Format("15:04"))
	b.WriteString("A thunderstorm is close on the sea side — squall gusts are possible within the hour.\n")
	b.WriteString("A radar or Bat Galim alert follows if a cell heads for the bay.\n")
	b.WriteString("Lightning: EUMETSAT MTG · Radar: " + radarMapURL)
	return b.String()
}

// archiveAs stores an image under <kind>/YYYY/MM/DD/HHMM.png in the archive.
func (s *Service) archiveAs(kind string, at time.Time, body []byte) string {
	if s.ArchiveDir == "" {
		return ""
	}
	if free, ok := freeBytes(s.ArchiveDir); ok && free < minFreeBytes {
		return ""
	}
	rel := filepath.Join(kind, at.Format("2006/01/02"), at.Format("1504")+".png")
	full := filepath.Join(s.ArchiveDir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		s.Log.Warn("squall archive", "err", err)
		return ""
	}
	if err := os.WriteFile(full, body, 0o644); err != nil {
		s.Log.Warn("squall archive", "err", err)
		return ""
	}
	return rel
}

// ---- IMS warnings ----

const imsWarnCheckedKey = "squall_ims_warn_checked"

// imsWarningStep checks IMS warnings every 10 minutes and sends each new one
// covering Haifa Bay once, during alert hours.

// imsWarningKey is what makes a warning news: its kind, severity and valid
// window. IMS re-issues the same warning under a new id whenever it rewords
// it (5 times for one sea warning on 2026-10-08, and 3 queued overnight that
// all went out at 06:00 on 10-09); those are repeats, not new warnings.
func imsWarningKey(w store.IMSWarning) string {
	return fmt.Sprintf("%d|%d|%s|%s", w.TypeID, w.SeverityID,
		w.ValidFrom.Format("2006-01-02 15:04"), w.ValidTo.Format("2006-01-02 15:04"))
}

// splitIMSRepeats splits the unsent warnings into the ones to send (the first
// of each key not already sent) and repeats of a warning already sent or
// already picked.
func splitIMSRepeats(ws []store.IMSWarning) (send, repeats []store.IMSWarning) {
	seen := map[string]bool{}
	for _, w := range ws {
		if w.SentAt != nil {
			seen[imsWarningKey(w)] = true
		}
	}
	for _, w := range ws {
		if w.SentAt != nil {
			continue
		}
		k := imsWarningKey(w)
		if seen[k] {
			repeats = append(repeats, w)
			continue
		}
		seen[k] = true
		send = append(send, w)
	}
	return send, repeats
}
func (s *Service) imsWarningStep(now time.Time) error {
	checked, _ := s.Store.GetSetting(imsWarnCheckedKey)
	if t, err := time.ParseInLocation("2006-01-02 15:04", checked, s.TZ); err != nil || now.Sub(t) >= 10*time.Minute {
		if err := s.Store.SetSetting(imsWarnCheckedKey, now.Format("2006-01-02 15:04")); err != nil {
			return err
		}
		body, err := s.Radar.get(imsWarningsURL)
		if err != nil {
			return err
		}
		items, err := ParseIMSWarnings(body, s.TZ)
		if err != nil {
			return err
		}
		for _, it := range items {
			if !it.ValidTo.After(now) {
				continue
			}
			if err := s.Store.SaveIMSWarning(store.IMSWarning{WID: it.WID, TypeID: it.TypeID, SeverityID: it.SeverityID,
				ValidFrom: it.ValidFrom, ValidTo: it.ValidTo, Regions: strings.Join(it.Regions, ","),
				TextEN: it.TextEN, TextHE: it.TextHE}); err != nil {
				return err
			}
		}
	}
	if !alertHour(now) {
		return nil
	}
	ws, err := s.Store.ListIMSWarnings(now)
	if err != nil {
		return err
	}
	send, repeats := splitIMSRepeats(ws)
	for _, w := range repeats {
		// Same warning IMS re-issued under a new id (reworded): record it as
		// handled without messaging again.
		s.Log.Info("ims warning repeat skipped", "wid", w.WID, "type", w.TypeID)
		if err := s.Store.MarkIMSWarningSent(w.WID, now); err != nil {
			return err
		}
	}
	for _, w := range send {
		it := IMSWarningItem{WID: w.WID, TypeID: w.TypeID, SeverityID: w.SeverityID, ValidFrom: w.ValidFrom,
			ValidTo: w.ValidTo, TextEN: w.TextEN, TextHE: w.TextHE}
		details := ""
		if s.Translate != nil && strings.TrimSpace(w.TextHE) != "" {
			if en, err := s.Translate.HebrewToEnglish(w.TextHE); err != nil {
				s.Log.Warn("ims warning translate", "wid", w.WID, "err", err)
			} else {
				details = en
			}
		}
		if err := s.send("ims", now, nil, nil, imsWarningMessage(it, details)); err != nil {
			return err
		}
		if err := s.Store.MarkIMSWarningSent(w.WID, now); err != nil {
			return err
		}
	}
	return nil
}

// imsThunderNote is appended to radar and lightning alerts while IMS has a
// thunderstorm or flash warning out for the bay.
func (s *Service) imsThunderNote(now time.Time) string {
	ws, err := s.Store.ListIMSWarnings(now)
	if err != nil {
		return ""
	}
	for _, w := range ws {
		if imsThunderKinds[w.TypeID] && !w.ValidFrom.After(now) {
			return fmt.Sprintf("\nIMS %s warning in force until %s.", imsWarningKinds[w.TypeID], w.ValidTo.Format("15:04"))
		}
	}
	return ""
}

// DryTune replays the tuning window and re-fits the rules exactly as after a
// storm, but saves and sends nothing. It reports what the replay costs, to
// check it stays light on the 1 GB server.
func (s *Service) DryTune(now time.Time) error {
	now = now.In(s.TZ)
	start := time.Now()
	frames, lightning, err := s.replay(now.AddDate(0, 0, -tuneDays), now)
	if err != nil {
		return err
	}
	loaded := time.Since(start)
	rainy, kept := 0, 0
	for _, f := range frames {
		if f.Sparse != nil {
			rainy++
			kept += len(f.Sparse.idx)
		}
	}
	from := now
	if len(frames) > 0 {
		from = frames[0].FrameAt
	}
	storms, leadKms, speeds, err := s.stormHistory(now, from, store.SquallEvent{})
	if err != nil {
		return err
	}
	res := Tune(frames, lightning, storms, s.Params(), leadKms, speeds, s.geo())
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	s.Log.Info("squall dry tune", "frames", len(frames), "rainy", rainy, "kept_px", kept,
		"lightning", len(lightning), "storms", len(storms), "load_s", round1(loaded.Seconds()),
		"total_s", round1(time.Since(start).Seconds()), "heap_mb", ms.HeapAlloc>>20, "sys_mb", ms.Sys>>20,
		"changed", res.Changed, "diff", Diff(res.Before, res.After))
	return nil
}

// RainBacktest replays the radar archive with every candidate rain rule and
// scores each against the rain gauge. It saves and sends nothing.
//
// source picks the radar: "rv" (RainViewer as the live alerts read it),
// "rv-lag" (RainViewer read rainViewerLagMin earlier) or "ims" (the IMS frames).
// "both" replays the live set-up: RainViewer with the live rule and IMS with
// each candidate, one alert per spell from whichever comes first. extra are
// rain starts Ben reported that are not in rain_report yet.
func (s *Service) RainBacktest(now time.Time, source string, extra []time.Time) error {
	now = now.In(s.TZ)
	from := now.AddDate(0, 0, -tuneDays)
	start := time.Now()
	rows, err := s.Store.ListSquallFrames(from, now)
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		from = rows[0].FrameAt.Add(2 * time.Hour) // spells before the archive cannot be warned
	}
	gauge, err := s.Store.ListGaugeRain(rainGaugeLoc, from, now)
	if err != nil {
		return err
	}
	// Convective rain can miss the gauge (29 Nov 2026: heavy rain at the spot,
	// 0 mm at Refineries and Afeq), so the starts Ben reported count as rain too.
	reports, err := s.Store.ListRainReports(from, now)
	if err != nil {
		return err
	}
	for _, r := range reports {
		if r.Kind == "start" {
			extra = append(extra, r.At)
		}
	}
	raw := gauge
	if source == "ens" {
		return s.ensBacktest(rows, from, now, raw, extra)
	}
	geo := s.geo()
	frames := make([]rainFrame, 0, len(rows))
	var prev *Grid
	var prevAt time.Time
	for _, r := range rows {
		f := rainFrame{FrameAt: r.FrameAt, AvailAt: r.FetchedAt}
		if f.AvailAt.Sub(f.FrameAt) > 15*time.Minute {
			f.AvailAt = f.FrameAt.Add(10 * time.Minute)
		}
		var g *Grid
		if r.MaxDBZ >= rainMotionDBZ {
			g = s.loadGrid(r.PNGFile)
		}
		if g != nil {
			var mo Motion
			if r.MotionOK && r.SpeedKmh != nil && r.HeadingDeg != nil {
				mo = storedMotion(*r.SpeedKmh, *r.HeadingDeg)
			}
			mo = rainMotion(mo, prev, g, geo, r.FrameAt.Sub(prevAt).Minutes())
			f.curves = rainCurves(g, mo, geo)
			f.Motion = mo
		}
		f.MaxDBZ = r.MaxDBZ
		f.setNear(g, geo)
		prev, prevAt = g, r.FrameAt
		frames = append(frames, f)
	}
	// Gauge tips with no radar rain near the spot are not rain; reported
	// starts are added after, so they are never dropped.
	clean := func(radars ...[]rainFrame) []GaugeRain {
		g, dropped := cleanGauge(raw, radars...)
		for _, sp := range dropped {
			fmt.Printf("scoring: not rain: %s, %.1f mm at the gauge, no radar rain within 10 km\n", sp.Start.Format("Mon 2 Jan 15:04"), sp.MM)
		}
		return withReports(g, extra)
	}
	if source != "ims" && source != "both" {
		gauge = clean(frames)
	}
	s.Log.Info("rain backtest", "frames", len(frames), "gauge_rows", len(gauge), "spells", len(rainOnsets(gauge)),
		"took_s", round1(time.Since(start).Seconds()))
	switch source {
	case "rv-lag":
		// Read each frame as the rain rainViewerLagMin before its time stamp.
		for i := range frames {
			frames[i].FrameAt = frames[i].FrameAt.Add(-rainViewerLagMin * time.Minute)
		}
	case "ims", "both":
		rv := frames
		if frames, err = s.imsRainFrames(from.Add(-2*time.Hour), now, geo); err != nil {
			return err
		}
		s.Log.Info("rain backtest: IMS frames", "frames", len(frames), "took_s", round1(time.Since(start).Seconds()))
		gauge = clean(rv, frames)
		if source == "both" {
			return s.printBoth(rv, frames, gauge)
		}
		ir := IMSRainRule()
		for _, r := range rainCandidates() {
			if r == ir {
				sc := scoreRain(simulateRain(frames, r), gauge, r)
				fmt.Println("IMS rule: " + sc.String())
				s.printRainDetail(frames, gauge, r)
			}
		}
	}
	fmt.Println("source: " + source)
	var scores []RainScore
	for _, r := range rainCandidates() {
		scores = append(scores, scoreRain(simulateRain(frames, r), gauge, r))
	}
	sort.SliceStable(scores, func(i, j int) bool { return rainPoints(scores[i]) > rainPoints(scores[j]) })
	def := DefaultRainRule()
	for _, sc := range scores {
		if sc.Rule == def {
			fmt.Println("live rule: " + sc.String())
			s.printRainDetail(frames, gauge, def)
		}
	}
	for i, sc := range scores {
		if i == 15 {
			break
		}
		fmt.Printf("#%d %s\n", i+1, sc)
	}
	// The live rule's shape with each confirmation choice.
	for _, sc := range scores {
		if r := sc.Rule; r.DBZ == def.DBZ && r.RadiusKm == def.RadiusKm && r.MinFrac == def.MinFrac && r.TriggerMin == def.TriggerMin {
			fmt.Println("variant: " + sc.String())
		}
	}
	return nil
}

// withReports adds reported rain starts to the gauge as a 1 mm reading in
// the ten minutes after each, unless the gauge was already wet then.
func withReports(gauge []GaugeRain, starts []time.Time) []GaugeRain {
	out := append([]GaugeRain(nil), gauge...)
	for _, at := range starts {
		end := at.Add(10 * time.Minute)
		wet := false
		for _, g := range gauge {
			if g.MM > 0 && math.Abs(g.At.Sub(end).Minutes()) <= 30 {
				wet = true
			}
		}
		if !wet {
			out = append(out, GaugeRain{At: end, MM: 1})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// mergeRainAlerts is what the live bot sends when both radars raise alerts: the
// first, then nothing for rainQuiet.
func mergeRainAlerts(a, b []SimAlert) []SimAlert {
	all := append(append([]SimAlert(nil), a...), b...)
	sort.Slice(all, func(i, j int) bool { return all[i].At.Before(all[j].At) })
	var out []SimAlert
	for _, x := range all {
		if n := len(out); n > 0 && x.At.Sub(out[n-1].At) < rainQuiet {
			continue
		}
		out = append(out, x)
	}
	return out
}

// printBoth scores RainViewer (live rule) plus IMS (each candidate) together.
func (s *Service) printBoth(rv, ims []rainFrame, gauge []GaugeRain) error {
	def := DefaultRainRule()
	rvAlerts := simulateRain(rv, def)
	fmt.Println("source: both (RainViewer live rule + IMS candidate)")
	fmt.Println("RainViewer alone: " + scoreRain(rvAlerts, gauge, def).String())
	var scores []RainScore
	for _, r := range rainCandidates() {
		sc := scoreRain(mergeRainAlerts(rvAlerts, simulateRain(ims, r)), gauge, r)
		scores = append(scores, sc)
	}
	sort.SliceStable(scores, func(i, j int) bool { return rainPoints(scores[i]) > rainPoints(scores[j]) })
	ir := IMSRainRule()
	for i, sc := range scores {
		if i < 10 || sc.Rule == ir {
			fmt.Printf("#%d with IMS %s\n", i+1, sc)
		}
	}
	both := mergeRainAlerts(rvAlerts, simulateRain(ims, ir))
	defer printExtras(rv, ims, gauge)
	for _, o := range rainOnsets(gauge) {
		if !simHour(o) {
			continue
		}
		warned := "no alert"
		for _, a := range both {
			if lead := o.Sub(a.At).Minutes(); lead >= -10 && lead <= 120 {
				warned = fmt.Sprintf("alert %s, %.0f min ahead", a.At.Format("15:04"), lead)
				break
			}
		}
		fmt.Printf("  rain %s: %s\n", o.Format("Mon 2 Jan 15:04"), warned)
	}
	return nil
}

// imsRainFrames replays the archived IMS frames for the rain backtest.
func (s *Service) imsRainFrames(from, to time.Time, geo Geometry) ([]rainFrame, error) {
	rows, err := s.Store.ListIMSRadarFrames(from, to)
	if err != nil {
		return nil, err
	}
	frames := make([]rainFrame, 0, len(rows))
	var prev *Grid
	var prevAt time.Time
	for _, r := range rows {
		at := r.FrameAt.In(s.TZ)
		f := rainFrame{FrameAt: at, AvailAt: r.FetchedAt.In(s.TZ)}
		// Frames archived late (a backfill) or stamped oddly: use the usual delay.
		if d := f.AvailAt.Sub(at); d < 0 || d > 20*time.Minute {
			f.AvailAt = at.Add(imsPublishMin * time.Minute)
		}
		g := s.loadIMSGrid(r.PNGFile)
		if g != nil {
			f.MaxDBZ = g.MaxDBZ()
			f.setNear(g, geo)
		}
		if g != nil && f.MaxDBZ >= rainMotionDBZ {
			var mo Motion
			if dt := at.Sub(prevAt).Minutes(); prev != nil && dt > 0 && dt <= 20 {
				mo = MeasureMotion(prev, g, geo, dt)
			}
			mo = rainMotion(mo, prev, g, geo, at.Sub(prevAt).Minutes())
			f.curves = rainCurves(g, mo, geo)
			f.Motion = mo
		}
		prev, prevAt = g, at
		frames = append(frames, f)
	}
	return frames, nil
}

// loadIMSGrid reads an archived IMS frame onto the RainViewer tile.
func (s *Service) loadIMSGrid(rel string) *Grid {
	if rel == "" || s.ArchiveDir == "" {
		return nil
	}
	if strings.HasSuffix(rel, ".h5") {
		g, err := DecodeIMSRaw(filepath.Join(s.ArchiveDir, rel))
		if err != nil {
			return nil
		}
		return g
	}
	body, err := os.ReadFile(filepath.Join(s.ArchiveDir, rel))
	if err != nil {
		return nil
	}
	g, err := DecodeIMS(body)
	if err != nil {
		return nil
	}
	return g
}

// rainPoints ranks rules: a spell warned in time is worth more than a false
// alarm costs, a late warning is worth a little.
func rainPoints(s RainScore) float64 {
	return 3*float64(s.Warned) + float64(s.Late) - 2*float64(s.FalseAlarms)
}

func (s *Service) printRainDetail(frames []rainFrame, gauge []GaugeRain, r RainRule) {
	alerts := simulateRain(frames, r)
	for _, o := range rainOnsets(gauge) {
		var mm float64
		for _, g := range gauge {
			if !g.At.Before(o) && g.At.Sub(o) <= 2*time.Hour {
				mm += g.MM
			}
		}
		timeline(frames, r, o.Add(-100*time.Minute), o.Add(20*time.Minute))
		line := fmt.Sprintf("  rain %s (%.1f mm in 2 h): ", o.Format("Mon 2 Jan 15:04"), mm)
		warned := "no alert"
		for _, a := range alerts {
			if lead := o.Sub(a.At).Minutes(); lead >= -10 && lead <= 120 {
				warned = fmt.Sprintf("alert %s, %.0f min ahead (forecast %.0f)", a.At.Format("15:04"), lead, a.ETAMin)
				break
			}
		}
		fmt.Println(line + warned)
	}
	for _, a := range alerts {
		wet := false
		for _, g := range gauge {
			if g.MM > 0 && g.At.After(a.At) && !g.At.After(a.At.Add(2*time.Hour)) {
				wet = true
			}
		}
		if !wet {
			timeline(frames, r, a.At.Add(-20*time.Minute), a.At.Add(70*time.Minute))
			fmt.Printf("  false alarm %s (forecast %.0f min)\n", a.At.Format("Mon 2 Jan 15:04"), a.ETAMin)
		}
	}
}

// timeline prints, per frame, what the rain rule saw: the forecast arrival,
// the wet share of the disk over the spot now and in 20 min, and the motion.
func timeline(frames []rainFrame, r RainRule, from, to time.Time) {
	var b strings.Builder
	key := [2]float64{float64(r.DBZ), r.RadiusKm}
	for _, f := range frames {
		if f.FrameAt.Before(from) || f.FrameAt.After(to) {
			continue
		}
		cv, ok := f.curves[key]
		if !ok {
			fmt.Fprintf(&b, " %s dry(max%d)", f.FrameAt.Format("15:04"), f.MaxDBZ)
			continue
		}
		eta, _ := cv.eta(r.MinFrac)
		f20 := -1.0
		if len(cv.frac) > 10 {
			f20 = cv.frac[10]
		}
		mo := "-"
		if f.Motion.OK {
			mo = fmt.Sprintf("%.0f>%s", f.Motion.SpeedKmh, compass(f.Motion.HeadingDeg))
		}
		fmt.Fprintf(&b, " %s e%.0f/%.2f/%.2f/%d/%s", f.FrameAt.Format("15:04"), eta, cv.frac[0], f20, cv.max[0], mo)
	}
	fmt.Println("   " + b.String())
}

// RainTimeline prints, for every radar frame in [from, to], what the live
// rain forecast said (start, end, strength) and the rain gauge beside it.
// With save it also stores the forecasts (rain_cast); it never sends.
func (s *Service) RainTimeline(from, to time.Time, save bool) error {
	rows, err := s.Store.ListSquallFrames(from.Add(-20*time.Minute), to)
	if err != nil {
		return err
	}
	gauge, err := s.Store.ListGaugeRain(rainGaugeLoc, from, to.Add(3*time.Hour))
	if err != nil {
		return err
	}
	geo, rule, k := s.geo(), DefaultRainRule(), s.rainScale()
	fmt.Printf("eta correction ×%.2f\n", k)
	var prev *Grid
	var prevAt time.Time
	for _, r := range rows {
		g := s.loadGrid(r.PNGFile)
		if g == nil {
			continue
		}
		var mo Motion
		if r.MotionOK && r.SpeedKmh != nil && r.HeadingDeg != nil {
			mo = storedMotion(*r.SpeedKmh, *r.HeadingDeg)
		}
		mo = rainMotion(mo, prev, g, geo, r.FrameAt.Sub(prevAt).Minutes())
		prev, prevAt = g, r.FrameAt
		if r.FrameAt.Before(from) {
			continue
		}
		c := RainNowcast(g, mo, rule, geo)
		if save {
			if err := s.Store.UpsertRainCast(castRow(r.FrameAt, r.FetchedAt, c, k)); err != nil {
				return err
			}
		}
		cv := castCurveTo(g, mo, rule.DBZ, rule.RadiusKm, geo, 30)
		line := fmt.Sprintf("%s eta %3.0f now %.2f/%2d  in10 %.2f in20 %.2f in30 %.2f", r.FrameAt.Format("15:04"), c.ETAMin, cv.frac[0], cv.max[0],
			fracAt(cv.frac, 5), fracAt(cv.frac, 10), fracAt(cv.frac, 15))
		if mo.OK {
			line += fmt.Sprintf(" motion %.0f>%s", mo.SpeedKmh, compass(mo.HeadingDeg))
		}
		if c.HasSpell {
			sp := c.Spell
			line += fmt.Sprintf(" | spell %s–%s open=%v peak %d dBZ %.1f mm/h mean %.1f total %.1f mm", r.FrameAt.Add(minutes(sp.StartMin)).Format("15:04"),
				r.FrameAt.Add(minutes(sp.EndMin)).Format("15:04"), sp.EndOpen, sp.PeakDBZ, sp.PeakMMH, sp.MeanMMH, sp.TotalMM)
		}
		fmt.Println(line)
	}
	for _, g := range gauge {
		if g.MM > 0 {
			fmt.Printf("gauge %s %.1f mm\n", g.At.Format("15:04"), g.MM)
		}
	}
	return nil
}

func fracAt(v []float64, k int) float64 {
	if k < len(v) {
		return v[k]
	}
	return -1
}

func minutes(m float64) time.Duration { return time.Duration(m * float64(time.Minute)) }
