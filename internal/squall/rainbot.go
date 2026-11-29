package squall

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ben/ikite-go/internal/notify/telegram"
	"github.com/ben/ikite-go/internal/store"
)

// The rain bot (@kyrainbot, Ben 7 Nov 2026) sends the rain alerts and takes
// replies: Ben answers with the time the rain really started ("13:45",
// "now", "stopped 14:30", "no rain"), which is stored in rain_report and
// tunes the forecast times (rainTune).

const (
	rainScaleKey  = "rain_eta_scale"     // "k n": forecast times are multiplied by k, fitted on n rain starts
	rainOffsetKey = "rain_tg_offset"     // next Telegram update to read
	rainTuneKey   = "rain_tune_day"      // the day the daily re-tune last ran
	rainModelKey  = "rain_model_fetched" // when the model rain was last fetched
	// The correction stays within these bounds and leans on 1 until there
	// are a few reports: k = median^(n/(n+rainPrior)).
	rainScaleMin, rainScaleMax = 0.6, 1.4
	rainPrior                  = 2
	rainTuneOnsets             = 10 // the newest rain starts the fit uses
	rainTuneDays               = 60
	rainModelEvery             = 30 * time.Minute
	rainModelDays              = 3
)

// rainBot is where rain messages go: the rain bot, or the storm bot until
// the rain bot is set up.
func (s *Service) rainBot() *telegram.Client {
	if s.RainTG.Enabled() {
		return s.RainTG
	}
	return s.TG
}

// rainScale is the tuned ETA correction (1 until tuned).
func (s *Service) rainScale() float64 {
	k, _ := s.rainScaleN()
	return k
}

func (s *Service) rainScaleN() (float64, int) {
	v, err := s.Store.GetSetting(rainScaleKey)
	if err != nil || v == "" {
		return 1, 0
	}
	return RainScaleText(v)
}

// castRow is the stored form of a frame's forecast (raw times).
func castRow(at, now time.Time, c RainCast, k float64) store.RainCast {
	row := store.RainCast{FrameAt: at, FetchedAt: now, Scale: k}
	if c.HasSpell {
		sp := c.Spell
		row.StartMin, row.EndMin, row.EndOpen = ptr(sp.StartMin), ptr(sp.EndMin), sp.EndOpen
		row.PeakDBZ, row.PeakMMH, row.MeanMMH, row.TotalMM = ptr(sp.PeakDBZ), ptr(round1(sp.PeakMMH)), ptr(round1(sp.MeanMMH)), ptr(round1(sp.TotalMM))
		if sp.StartMin > 0 {
			row.DistKm, row.BearingDeg = ptr(round1(c.DistKm)), ptr(math.Round(c.BearingDeg))
		}
	}
	if c.Motion.OK {
		row.SpeedKmh, row.HeadingDeg = ptr(round1(c.Motion.SpeedKmh)), ptr(math.Round(c.Motion.HeadingDeg))
	}
	row.Curve = curveText(c.MMH)
	return row
}

// curveText stores the rate curve as "0,0,0.3,1.2,…", trailing dry steps cut.
func curveText(mmh []float64) string {
	n := len(mmh)
	for n > 0 && mmh[n-1] < 0.05 {
		n--
	}
	parts := make([]string, n)
	for i := 0; i < n; i++ {
		parts[i] = strconv.FormatFloat(math.Round(mmh[i]*10)/10, 'f', -1, 64)
	}
	return strings.Join(parts, ",")
}

// ParseCurve reads a stored rate curve.
func ParseCurve(s string) []float64 {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]float64, len(parts))
	for i, p := range parts {
		out[i], _ = strconv.ParseFloat(p, 64)
	}
	return out
}

// RainScaleKey is the settings key of the timing correction.
const RainScaleKey = rainScaleKey

// CurveStepMin is the stored curve's step.
const CurveStepMin = rainStepMin

// ---- replies ----

// RainReply is what a message to the rain bot means.
type RainReply struct {
	Kind string // "start", "end", "none", "status", "help"
	At   time.Time
}

var (
	clockRe = regexp.MustCompile(`\b([01]?\d|2[0-3])[:.h]?([0-5]\d)\b`)
	agoRe   = regexp.MustCompile(`\b(\d{1,3})\s*(?:m|min|mins|minute|minutes)\s+ago\b`)
)

// ParseRainReply reads a reply sent at sent (local time).
func ParseRainReply(text string, sent time.Time) (RainReply, error) {
	t := strings.ToLower(strings.TrimSpace(text))
	switch {
	case t == "" || strings.HasPrefix(t, "/start") || strings.HasPrefix(t, "/help") || t == "help":
		return RainReply{Kind: "help"}, nil
	case strings.HasPrefix(t, "/status") || t == "status" || t == "?" || strings.HasPrefix(t, "forecast"):
		return RainReply{Kind: "status"}, nil
	}
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(t, w) {
				return true
			}
		}
		return false
	}
	r := RainReply{Kind: "start", At: sent}
	switch {
	case has("no rain", "didn't", "didnt", "did not", "never", "false", "dry", "nothing"):
		r.Kind = "none"
		return r, nil
	case has("stop", "ended", "end ", "over", "finish"), t == "end":
		r.Kind = "end"
	}
	timed := false
	if m := agoRe.FindStringSubmatch(t); m != nil {
		n, _ := strconv.Atoi(m[1])
		r.At, timed = sent.Add(-time.Duration(n)*time.Minute), true
	} else if m := clockRe.FindStringSubmatch(t); m != nil {
		h, _ := strconv.Atoi(m[1])
		mi, _ := strconv.Atoi(m[2])
		at := time.Date(sent.Year(), sent.Month(), sent.Day(), h, mi, 0, 0, sent.Location())
		if at.After(sent.Add(5 * time.Minute)) {
			at = at.AddDate(0, 0, -1)
		}
		if sent.Sub(at) > 12*time.Hour {
			return RainReply{}, fmt.Errorf("%s is more than 12 hours ago", at.Format("15:04"))
		}
		r.At, timed = at, true
	}
	if !timed && !has("now", "rain", "start", "stop", "end", "just", "began", "begin") {
		return RainReply{Kind: "help"}, nil
	}
	return r, nil
}

const rainHelp = "Rain alerts for Kiryat Haim / Kiryat Yam.\n" +
	"When rain starts, reply with the time it began, e.g. 13:45 (or \"now\", or \"10 min ago\"). " +
	"\"stopped 14:30\" records when it ended, \"no rain\" a forecast that never came. " +
	"Each start tunes the forecast times.\n\"status\" shows the current forecast. Page: " + rainPageURL

// rainReplyStep reads new replies to the rain bot and answers them.
func (s *Service) rainReplyStep(now time.Time) error {
	if !s.RainTG.Enabled() {
		return nil
	}
	off, _ := s.Store.GetSetting(rainOffsetKey)
	offset, _ := strconv.ParseInt(off, 10, 64)
	ups, err := s.RainTG.Updates(offset)
	if err != nil {
		return err
	}
	if len(ups) == 0 {
		return nil
	}
	chat, _ := strconv.ParseInt(s.RainTG.ChatID, 10, 64)
	for _, u := range ups {
		// Store the offset first: a message that makes us fail must not be
		// read again every minute.
		if err := s.Store.SetSetting(rainOffsetKey, strconv.FormatInt(u.ID+1, 10)); err != nil {
			return err
		}
		if u.ChatID != chat || u.Text == "" {
			continue // only Ben's chat counts
		}
		answer := s.handleRainReply(u, now)
		if answer != "" {
			if err := s.RainTG.Send(answer); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) handleRainReply(u telegram.Update, now time.Time) string {
	sent := u.Date.In(s.TZ)
	r, err := ParseRainReply(u.Text, sent)
	if err != nil {
		return "Sorry, " + err.Error() + ". Send the time as 13:45."
	}
	switch r.Kind {
	case "help":
		return rainHelp
	case "status":
		txt, err := s.RainStatusNow(now)
		if err != nil {
			return "Could not read the forecast: " + err.Error()
		}
		return txt
	}
	if _, err := s.Store.InsertRainReport(store.RainReport{Kind: r.Kind, At: r.At, ReceivedAt: now, Source: "telegram", Text: truncate(u.Text, 250)}); err != nil {
		return "Could not save that: " + err.Error()
	}
	s.Log.Info("rain report", "kind", r.Kind, "at", r.At.Format(time.DateTime))
	switch r.Kind {
	case "none":
		return "Noted: no rain came. Thanks."
	case "end":
		return fmt.Sprintf("Noted: rain stopped at %s. Thanks.", r.At.Format("15:04"))
	}
	// A start: the radar may not have seen it yet; don't alert for rain that
	// is already falling.
	if wet, _ := s.Store.GetSetting(rainWetKey); wet < r.At.Format(time.DateTime) {
		_ = s.Store.SetSetting(rainWetKey, r.At.Format(time.DateTime))
	}
	before := s.rainScale()
	tr, err := s.rainTune(now)
	if err != nil {
		s.Log.Warn("rain tune", "err", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Noted: rain started at %s.", r.At.Format("15:04"))
	if line := s.forecastBefore(r.At); line != "" {
		b.WriteString("\n" + line)
	}
	if tr.N > 0 {
		fmt.Fprintf(&b, "\nForecast times ×%.2f → ×%.2f (from %d rain start%s).", before, tr.K, tr.N, plural(tr.N))
	} else {
		b.WriteString("\nNo radar forecast to compare with, so the timing is unchanged.")
	}
	return b.String()
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// forecastBefore says what the radar forecast for a rain start at `at`: the
// newest forecast made 10+ minutes before it.
func (s *Service) forecastBefore(at time.Time) string {
	casts, err := s.Store.ListRainCasts(at.Add(-90*time.Minute), at.Add(10*time.Minute))
	if err != nil || len(casts) == 0 {
		return ""
	}
	var near *store.RainCast
	for i := range casts {
		if !casts[i].FrameAt.After(at) {
			near = &casts[i]
		}
	}
	for i := len(casts) - 1; i >= 0; i-- {
		c := casts[i]
		if c.FrameAt.After(at.Add(-10*time.Minute)) || c.StartMin == nil || *c.StartMin <= 0 {
			continue
		}
		pred := c.FrameAt.Add(minutes(*c.StartMin * c.Scale))
		diff := pred.Sub(at).Minutes()
		how := "on time"
		switch {
		case diff >= 3:
			how = fmt.Sprintf("%.0f min late", diff)
		case diff <= -3:
			how = fmt.Sprintf("%.0f min early", -diff)
		}
		line := fmt.Sprintf("The %s radar forecast said %s (%s).", c.FrameAt.Format("15:04"), pred.Format("15:04"), how)
		if near != nil && (near.StartMin == nil || *near.StartMin > 0) {
			line += fmt.Sprintf(" At %s the radar still showed no rain over the spot: light rain it does not see, or rain that formed overhead.", near.FrameAt.Format("15:04"))
		}
		return line
	}
	return "The radar did not forecast this rain: it was not on the radar 10–90 min before."
}

// RainTune is the fitted timing correction.
type RainTune struct {
	K      float64
	N      int       // rain starts used
	Ratios []float64 // per start: real lead / forecast lead
}

// rainTune refits the timing correction from the rain starts Ben reported
// and those the Refineries gauge recorded, and saves it.
func (s *Service) rainTune(now time.Time) (RainTune, error) {
	from := now.AddDate(0, 0, -rainTuneDays)
	reports, err := s.Store.ListRainReports(from, now)
	if err != nil {
		return RainTune{}, err
	}
	var onsets []time.Time
	for _, r := range reports {
		if r.Kind == "start" {
			onsets = append(onsets, r.At)
		}
	}
	if gauge, err := s.Store.ListGaugeRain(rainGaugeLoc, now.AddDate(0, 0, -30), now); err == nil {
		for _, o := range tuneOnsets(gauge) {
			dup := false
			for _, r := range onsets {
				if math.Abs(o.Sub(r).Minutes()) <= 60 {
					dup = true
				}
			}
			if !dup {
				onsets = append(onsets, o)
			}
		}
	}
	sort.Slice(onsets, func(i, j int) bool { return onsets[i].Before(onsets[j]) })
	var ratios []float64
	for _, o := range onsets {
		casts, err := s.Store.ListRainCasts(o.Add(-75*time.Minute), o.Add(-10*time.Minute))
		if err != nil {
			return RainTune{}, err
		}
		if r, ok := onsetRatio(o, casts); ok {
			ratios = append(ratios, r)
		}
	}
	if len(ratios) > rainTuneOnsets {
		ratios = ratios[len(ratios)-rainTuneOnsets:]
	}
	tr := fitScale(ratios)
	if tr.N == 0 {
		return tr, nil
	}
	return tr, s.Store.SetSetting(rainScaleKey, fmt.Sprintf("%.3f %d", tr.K, tr.N))
}

// tuneOnsets are the gauge's rain starts that brought real rain: at least
// 0.3 mm in their first 40 minutes. A lone 0.1 mm tip is no start to tune on.
func tuneOnsets(gauge []GaugeRain) []time.Time {
	var out []time.Time
	for _, o := range rainOnsets(gauge) {
		var mm float64
		for _, g := range gauge {
			if !g.At.Before(o) && g.At.Sub(o) <= 40*time.Minute {
				mm += g.MM
			}
		}
		if mm >= 0.3 {
			out = append(out, o)
		}
	}
	return out
}

// onsetRatio is, for one rain start, the median of real lead / forecast lead
// over the raw forecasts made 10–75 minutes before it.
func onsetRatio(onset time.Time, casts []store.RainCast) (float64, bool) {
	var rs []float64
	for _, c := range casts {
		if c.StartMin == nil || *c.StartMin < 5 || *c.StartMin > 150 {
			continue
		}
		lead := onset.Sub(c.FrameAt).Minutes()
		if lead < 10 {
			continue
		}
		// Over 5 times off, the forecast was about some other rain.
		if r := lead / *c.StartMin; r >= 0.2 && r <= 5 {
			rs = append(rs, r)
		}
	}
	if len(rs) == 0 {
		return 0, false
	}
	return median(rs), true
}

// fitScale turns per-start ratios into the correction, shrunk toward 1 while
// there are few of them.
func fitScale(ratios []float64) RainTune {
	tr := RainTune{K: 1, N: len(ratios), Ratios: ratios}
	if len(ratios) == 0 {
		return tr
	}
	m := median(ratios)
	if m <= 0 {
		return tr
	}
	w := float64(len(ratios)) / float64(len(ratios)+rainPrior)
	k := math.Exp(w * math.Log(m))
	tr.K = math.Round(math.Max(rainScaleMin, math.Min(rainScaleMax, k))*1000) / 1000
	return tr
}

// rainDailyTune refits once a day, so gauge-recorded starts count too.
func (s *Service) rainDailyTune(now time.Time) error {
	day := now.Format(time.DateOnly)
	if v, _ := s.Store.GetSetting(rainTuneKey); v == day || now.Hour() < 6 {
		return nil
	}
	if err := s.Store.SetSetting(rainTuneKey, day); err != nil {
		return err
	}
	tr, err := s.rainTune(now)
	if err == nil {
		s.Log.Info("rain tune", "k", tr.K, "starts", tr.N)
	}
	return err
}

// RainStatusNow is the rain bot's reply to "status".
func (s *Service) RainStatusNow(now time.Time) (string, error) {
	ims, err := s.Store.LatestIMSRainCast()
	if err != nil {
		return "", err
	}
	rv, err := s.Store.LatestRainCast()
	if err != nil {
		return "", err
	}
	return rainStatusText(ims, rv, now.In(s.TZ), s.TZ) + "\n" + rainPageURL, nil
}

// rainStatusText is the "status" reply: the IMS forecast (usually the first
// to see rain) and the RainViewer one.
func rainStatusText(ims, rv *store.RainCast, now time.Time, tz *time.Location) string {
	return "IMS: " + RainStatus(ims, now, tz) + "\nRainViewer: " + RainStatus(rv, now, tz)
}

// RainStatus describes a stored forecast in one or two lines.
func RainStatus(c *store.RainCast, now time.Time, tz *time.Location) string {
	if c == nil {
		return "No radar forecast yet."
	}
	frame := c.FrameAt.In(tz)
	age := now.Sub(frame).Minutes()
	if age > 40 {
		return fmt.Sprintf("The radar forecast is old (last frame %s).", frame.Format("15:04"))
	}
	if c.StartMin == nil {
		return fmt.Sprintf("No rain heading for the spot in the next 3 hours (frame %s).", frame.Format("15:04"))
	}
	k := c.Scale
	start := frame.Add(minutes(*c.StartMin * k))
	end := frame.Add(minutes(*c.EndMin * k))
	var b strings.Builder
	if *c.StartMin == 0 || !start.After(now) {
		fmt.Fprintf(&b, "Raining now")
	} else {
		fmt.Fprintf(&b, "Rain expected around %s", start.Format("15:04"))
	}
	if c.EndOpen {
		fmt.Fprintf(&b, ", lasting past %s.", end.Format("15:04"))
	} else {
		fmt.Fprintf(&b, ", until about %s.", end.Format("15:04"))
	}
	if c.PeakMMH != nil && c.TotalMM != nil {
		fmt.Fprintf(&b, "\n%s, up to %s mm/h; about %s mm in all.", strengthWord(*c.PeakMMH), mmText(*c.PeakMMH), mmText(*c.TotalMM*k))
	}
	fmt.Fprintf(&b, " (frame %s)", frame.Format("15:04"))
	return b.String()
}

// StrengthWord is strengthWord for the web page.
func StrengthWord(mmh float64) string { return strengthWord(mmh) }

// MMText is mmText for the web page.
func MMText(v float64) string { return mmText(v) }

// DurText is durText for the web page.
func DurText(m float64) string { return durText(m) }

// ---- model rain ----

// rainModelStep fetches the hourly model rain for the spot every half hour.
func (s *Service) rainModelStep(now time.Time) error {
	if v, _ := s.Store.GetSetting(rainModelKey); v != "" {
		if t, err := time.ParseInLocation(time.DateTime, v, s.TZ); err == nil && now.Sub(t) < rainModelEvery {
			return nil
		}
	}
	if err := s.Store.SetSetting(rainModelKey, now.Format(time.DateTime)); err != nil {
		return err
	}
	hours, err := fetchModelRain(s.Target, s.TZ)
	if err != nil {
		return err
	}
	return s.Store.ReplaceRainModel(hours, now)
}

// fetchModelRain asks Open-Meteo (best-match models) for the hourly rain and
// its chance at the spot, from the current hour on.
func fetchModelRain(t Target, tz *time.Location) ([]store.RainModelHour, error) {
	q := url.Values{}
	q.Set("latitude", fmt.Sprintf("%.3f", t.Lat))
	q.Set("longitude", fmt.Sprintf("%.3f", t.Lon))
	q.Set("hourly", "precipitation,precipitation_probability")
	q.Set("forecast_days", strconv.Itoa(rainModelDays+1))
	q.Set("timezone", tz.String())
	req, err := http.NewRequest(http.MethodGet, "https://api.open-meteo.com/v1/forecast?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "ikite-go/1.0")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("open-meteo HTTP %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	var r struct {
		Hourly struct {
			Time []string   `json:"time"`
			MM   []*float64 `json:"precipitation"`
			Prob []*float64 `json:"precipitation_probability"`
		} `json:"hourly"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("decode open-meteo: %w", err)
	}
	cut := time.Now().In(tz).Truncate(time.Hour)
	var out []store.RainModelHour
	for i, ts := range r.Hourly.Time {
		at, err := time.ParseInLocation("2006-01-02T15:04", ts, tz)
		if err != nil || at.Before(cut) || i >= len(r.Hourly.MM) || r.Hourly.MM[i] == nil {
			continue
		}
		h := store.RainModelHour{Period: at, MM: *r.Hourly.MM[i]}
		if i < len(r.Hourly.Prob) && r.Hourly.Prob[i] != nil {
			h.Prob = ptr(int(math.Round(*r.Hourly.Prob[i])))
		}
		out = append(out, h)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("open-meteo: no hourly rain")
	}
	return out, nil
}

// RainWhere says where the forecast's rain was at the radar frame and how it moves.
func RainWhere(c store.RainCast) string {
	if c.DistKm == nil || c.BearingDeg == nil {
		return ""
	}
	var b strings.Builder
	if *c.DistKm < 1 {
		b.WriteString("Over the spot")
	} else {
		fmt.Fprintf(&b, "%.0f km %s of the spot", *c.DistKm, compass(*c.BearingDeg))
	}
	if c.SpeedKmh != nil && c.HeadingDeg != nil && *c.SpeedKmh >= 3 {
		fmt.Fprintf(&b, ", moving %s at %s", toward(*c.HeadingDeg), speedText(*c.SpeedKmh))
	}
	return b.String()
}

// RainScaleText reads the stored timing correction: k, and the rain starts it was fitted on.
func RainScaleText(v string) (float64, int) {
	var k float64
	var n int
	if _, err := fmt.Sscanf(v, "%g %d", &k, &n); err != nil || k < rainScaleMin || k > rainScaleMax {
		return 1, 0
	}
	return k, n
}
