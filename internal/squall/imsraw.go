package squall

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/go-ntlmssp"
	"github.com/ben/ikite-go/internal/store"
	"github.com/scigolib/hdf5"
)

// The IMS data server (data.israel-meteo-service.org, a login IMS gave Ben on
// 2 Dec 2026) has the Bet Dagan radar's raw 5-minute scans: the 0.3° base scan
// as rain rate (mm/h, Marshall–Palmer) on a 940×940 azimuthal-equidistant grid
// of 595 m round the radar, in ODIM HDF5. They appear ~2 minutes after the scan
// (median, Nov 2026) against ~8 for the web images, carry exact rain rates
// rather than colours, and say where they are, so no fitted extent is needed.
// They drive the IMS rain step; the web images stay as a fallback when the data
// server is down or the login is missing.

const (
	imsRawURL = "https://data.israel-meteo-service.org/ims/IMS_RADAR_RAW/"
	// imsRawLastKey: the newest raw file read ("iltlv.<scan UTC>.PPI.<seq>.h5").
	imsRawLastKey = "squall_ims_raw_last"
	// imsRawListedKey: when the folder was last listed (2.2 MB, so rarely).
	imsRawListedKey = "squall_ims_raw_listed"
	imsRawListEvery = 10 * time.Minute
	// imsRawStale: with no raw frame this long, the web images are read too.
	imsRawStale = 12 * time.Minute
)

// IMSData is a client for the IMS data server (NTLM login).
type IMSData struct {
	HTTP       *http.Client
	User, Pass string
}

// NewIMSData returns a client, or nil when the login is not set.
func NewIMSData(user, pass string) *IMSData {
	if user == "" || pass == "" {
		return nil
	}
	return &IMSData{
		HTTP: &http.Client{Timeout: 20 * time.Second, Transport: ntlmssp.Negotiator{RoundTripper: &http.Transport{}}},
		User: user,
		Pass: pass,
	}
}

// get fetches url; found is false on 404.
func (c *IMSData) get(ctx context.Context, url string, max int64) (body []byte, found bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, err
	}
	req.SetBasicAuth(c.User, c.Pass) // turned into an NTLM handshake by the transport
	req.Header.Set("User-Agent", "ikite.fyi rain alert")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return nil, false, nil
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, max))
	if err != nil {
		return nil, false, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("ims data %s: status %d", url, resp.StatusCode)
	}
	return body, true, nil
}

var imsRawName = regexp.MustCompile(`iltlv\.(\d{14})\.PPI\.(\d{4})\.h5`)

// imsRawFile is one raw scan file.
type imsRawFile struct {
	Scan time.Time // UTC
	Seq  int
	Name string
}

func parseIMSRawName(name string) (imsRawFile, bool) {
	m := imsRawName.FindStringSubmatch(name)
	if m == nil {
		return imsRawFile{}, false
	}
	t, err := time.Parse("20060102150405", m[1])
	if err != nil {
		return imsRawFile{}, false
	}
	seq, _ := strconv.Atoi(m[2])
	return imsRawFile{Scan: t, Seq: seq, Name: m[0]}, true
}

// imsRawGuesses are the likely names of the scan at slot after last, most
// likely first: Nov 2026 scans start 2–4 s past the 5-minute mark (3 s in 69%)
// and the counter moves 6 per scan (96%), else 5, 7 or 8.
func imsRawGuesses(last imsRawFile, slot time.Time) []string {
	steps := int(math.Round(slot.Sub(last.Scan.Truncate(5*time.Minute)).Minutes() / 5))
	if steps < 1 {
		steps = 1
	}
	type g struct{ d, s int }
	order := []g{{6, 3}, {6, 2}, {7, 3}, {5, 3}, {7, 2}, {5, 2}, {6, 4}, {8, 3}, {8, 2}, {7, 4}, {5, 4}, {8, 4}}
	out := make([]string, 0, len(order))
	for _, o := range order {
		seq := (last.Seq + o.d + 6*(steps-1)) % 10000
		t := slot.Add(time.Duration(o.s) * time.Second)
		out = append(out, fmt.Sprintf("iltlv.%s.PPI.%04d.h5", t.Format("20060102150405"), seq))
	}
	return out
}

// archiveIMSRaw stores the raw scans not yet archived. It returns how many
// were added; fresh is true when the newest raw scan is recent enough that
// the web images are not needed.
func (s *Service) archiveIMSRaw(now time.Time) (added int, fresh bool, err error) {
	if s.IMSData == nil || s.ArchiveDir == "" {
		return 0, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	nowU := now.UTC()
	last, haveLast := parseIMSRawName(s.setting(imsRawLastKey))
	if haveLast && nowU.Sub(last.Scan) < 40*time.Minute {
		// Ask for the next scans by name: ~1–12 small requests, no listing.
		for slot := last.Scan.Truncate(5 * time.Minute).Add(5 * time.Minute); !slot.Add(time.Minute).After(nowU); slot = slot.Add(5 * time.Minute) {
			got := false
			for _, name := range imsRawGuesses(last, slot) {
				body, ok, err := s.IMSData.get(ctx, imsRawURL+name, 4<<20)
				if err != nil {
					return added, false, err
				}
				if !ok {
					continue
				}
				f, _ := parseIMSRawName(name)
				if n, err := s.storeIMSRaw(f, body, now); err != nil {
					return added, false, err
				} else {
					added += n
				}
				last, got = f, true
				break
			}
			if !got {
				if nowU.Sub(slot) < 12*time.Minute {
					// Not out yet (they take ~2 min, at most ~7).
					return added, nowU.Sub(last.Scan) < imsRawStale, nil
				}
				break // skipped scan or a counter jump: list the folder
			}
		}
		if nowU.Sub(last.Scan) < 12*time.Minute {
			return added, true, nil
		}
	}
	// No name to go on, or the names stopped matching: list the folder.
	if s.settingWithin(imsRawListedKey, now, imsRawListEvery) {
		return added, false, nil
	}
	_ = s.Store.SetSetting(imsRawListedKey, now.Format(time.DateTime))
	page, _, err := s.IMSData.get(ctx, imsRawURL, 16<<20)
	if err != nil {
		return added, false, err
	}
	var files []imsRawFile
	seen := map[string]bool{}
	for _, m := range imsRawName.FindAllString(string(page), -1) {
		if f, ok := parseIMSRawName(m); ok && !seen[m] && nowU.Sub(f.Scan) < 40*time.Minute {
			seen[m] = true
			files = append(files, f)
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Scan.Before(files[j].Scan) })
	for _, f := range files {
		if haveLast && !f.Scan.After(last.Scan) {
			continue
		}
		body, ok, err := s.IMSData.get(ctx, imsRawURL+f.Name, 4<<20)
		if err != nil {
			return added, false, err
		}
		if !ok {
			continue
		}
		n, err := s.storeIMSRaw(f, body, now)
		if err != nil {
			return added, false, err
		}
		added += n
		last, haveLast = f, true
	}
	return added, haveLast && nowU.Sub(last.Scan) < imsRawStale, nil
}

// storeIMSRaw saves a raw scan, checks it decodes and records it as the IMS
// frame at its scan minute (unless a frame of that time or later is in).
func (s *Service) storeIMSRaw(f imsRawFile, body []byte, now time.Time) (int, error) {
	_ = s.Store.SetSetting(imsRawLastKey, f.Name)
	at := f.Scan.In(s.TZ).Truncate(time.Minute)
	if latest, err := s.Store.LatestIMSRadarFrame(); err != nil {
		return 0, err
	} else if latest != nil && !at.After(latest.FrameAt.In(s.TZ)) {
		return 0, nil
	}
	if free, ok := freeBytes(s.ArchiveDir); ok && free < minFreeBytes {
		return 0, nil
	}
	rel := filepath.Join("ims", at.Format("2006/01/02"), at.Format("1504")+".h5")
	full := filepath.Join(s.ArchiveDir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return 0, err
	}
	if err := os.WriteFile(full, body, 0o644); err != nil {
		return 0, err
	}
	if _, err := DecodeIMSRaw(full); err != nil {
		s.Log.Warn("ims raw radar unreadable", "file", f.Name, "err", err)
		_ = os.Remove(full)
		return 0, nil
	}
	if err := s.Store.InsertIMSRadarFrame(store.IMSRadarFrame{FrameAt: at, FetchedAt: now,
		Source: "raw:" + f.Name, PNGFile: rel, Bytes: len(body)}); err != nil {
		return 0, err
	}
	return 1, nil
}

func (s *Service) setting(key string) string {
	v, _ := s.Store.GetSetting(key)
	return strings.TrimSpace(v)
}

// imsRawGeo is where a raw scan's grid lies: an azimuthal-equidistant grid
// centred on the radar, row 0 at the north edge.
type imsRawGeo struct {
	Lat0, Lon0    float64 // radar, degrees
	Scale         float64 // metres per cell
	W, H          int
	Gain, Offset  float64
	NoData, Undet float64
}

// DecodeIMSRaw reads a raw IMS scan (ODIM HDF5, rain rate) onto the
// RainViewer tile as dBZ, so the rain rules run on it unchanged.
func DecodeIMSRaw(path string) (g *Grid, err error) {
	defer func() {
		if r := recover(); r != nil {
			g, err = nil, fmt.Errorf("decode IMS raw radar: %v", r)
		}
	}()
	f, err := hdf5.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open IMS raw radar: %w", err)
	}
	defer f.Close()
	geo := imsRawGeo{Gain: 1, NoData: 65535}
	var data *hdf5.Dataset
	var quantity, projdef string
	f.Walk(func(path string, obj hdf5.Object) {
		switch o := obj.(type) {
		case *hdf5.Dataset:
			if path == "/dataset1/data1/data" {
				data = o
			}
		case *hdf5.Group:
			as, err := o.Attributes()
			if err != nil {
				return
			}
			for _, a := range as {
				v, err := a.ReadValue()
				if err != nil {
					continue
				}
				num, isNum := attrFloat(v)
				str, _ := attrString(v)
				switch strings.TrimSuffix(path, "/") + "@" + a.Name {
				case "/where@projdef":
					projdef = str
				case "/where@xscale":
					geo.Scale = num
				case "/where@xsize":
					geo.W = int(num)
				case "/where@ysize":
					geo.H = int(num)
				case "/dataset1/what@quantity":
					quantity = str
				case "/dataset1/what@gain":
					if isNum {
						geo.Gain = num
					}
				case "/dataset1/what@offset":
					geo.Offset = num
				case "/dataset1/what@nodata":
					geo.NoData = num
				case "/dataset1/what@undetect":
					geo.Undet = num
				}
			}
		}
	})
	if data == nil {
		return nil, fmt.Errorf("IMS raw radar: no /dataset1/data1/data")
	}
	if quantity != "RATE" {
		return nil, fmt.Errorf("IMS raw radar: quantity %q, want RATE", quantity)
	}
	if !strings.Contains(projdef, "+proj=aeqd") {
		return nil, fmt.Errorf("IMS raw radar: projection %q", projdef)
	}
	geo.Lat0, geo.Lon0 = projParam(projdef, "lat_0"), projParam(projdef, "lon_0")
	shape, err := data.Shape()
	if err != nil || len(shape) != 2 || int(shape[0]) != geo.H || int(shape[1]) != geo.W || geo.Scale < 100 || geo.Lat0 == 0 {
		return nil, fmt.Errorf("IMS raw radar: grid %v vs %d×%d at %.0f m, centre %.3f %.3f", shape, geo.W, geo.H, geo.Scale, geo.Lat0, geo.Lon0)
	}
	vals, err := data.Read()
	if err != nil {
		return nil, fmt.Errorf("read IMS raw radar: %w", err)
	}
	if len(vals) != geo.W*geo.H {
		return nil, fmt.Errorf("IMS raw radar: %d values for %d×%d", len(vals), geo.W, geo.H)
	}
	return geo.toTile(vals), nil
}

// toTile samples the scan at each tile pixel's centre.
func (geo imsRawGeo) toTile(vals []float64) *Grid {
	g := &Grid{W: tileSize, H: tileSize, DBZ: make([]int8, tileSize*tileSize)}
	world := float64(tileSize) * math.Exp2(tileZoom)
	half := float64(geo.W) / 2
	for ty := 0; ty < tileSize; ty++ {
		gy := float64(tileY*tileSize+ty) + 0.5
		lat := math.Atan(math.Sinh(math.Pi*(1-2*gy/world))) * 180 / math.Pi
		for tx := 0; tx < tileSize; tx++ {
			lon := (float64(tileX*tileSize+tx)+0.5)/world*360 - 180
			east, north := aeqd(geo.Lat0, geo.Lon0, lat, lon)
			c := int(math.Floor(east/geo.Scale + half))
			r := int(math.Floor(float64(geo.H)/2 - north/geo.Scale))
			if c < 0 || c >= geo.W || r < 0 || r >= geo.H {
				continue
			}
			v := vals[r*geo.W+c]
			if v == geo.NoData || v == geo.Undet {
				continue
			}
			if mmh := v*geo.Gain + geo.Offset; mmh > 0 {
				g.DBZ[ty*tileSize+tx] = int8(RateDBZ(mmh))
			}
		}
	}
	return g
}

// aeqd is the azimuthal-equidistant position (metres east and north) of a
// point seen from (lat0, lon0) on the WGS84 ellipsoid: the geodesic distance
// along the geodesic's starting azimuth (Vincenty's inverse formula).
func aeqd(lat0, lon0, lat, lon float64) (east, north float64) {
	const a, f = 6378137.0, 1 / 298.257223563
	b := a * (1 - f)
	rad := math.Pi / 180
	L := (lon - lon0) * rad
	U1 := math.Atan((1 - f) * math.Tan(lat0*rad))
	U2 := math.Atan((1 - f) * math.Tan(lat*rad))
	sinU1, cosU1 := math.Sincos(U1)
	sinU2, cosU2 := math.Sincos(U2)
	lambda := L
	var sinSigma, cosSigma, sigma, cos2Alpha, cos2SigmaM, sinLambda, cosLambda float64
	for i := 0; i < 100; i++ {
		sinLambda, cosLambda = math.Sincos(lambda)
		sinSigma = math.Hypot(cosU2*sinLambda, cosU1*sinU2-sinU1*cosU2*cosLambda)
		if sinSigma == 0 {
			return 0, 0
		}
		cosSigma = sinU1*sinU2 + cosU1*cosU2*cosLambda
		sigma = math.Atan2(sinSigma, cosSigma)
		sinAlpha := cosU1 * cosU2 * sinLambda / sinSigma
		cos2Alpha = 1 - sinAlpha*sinAlpha
		cos2SigmaM = 0
		if cos2Alpha != 0 {
			cos2SigmaM = cosSigma - 2*sinU1*sinU2/cos2Alpha
		}
		C := f / 16 * cos2Alpha * (4 + f*(4-3*cos2Alpha))
		prev := lambda
		lambda = L + (1-C)*f*sinAlpha*(sigma+C*sinSigma*(cos2SigmaM+C*cosSigma*(-1+2*cos2SigmaM*cos2SigmaM)))
		if math.Abs(lambda-prev) < 1e-12 {
			break
		}
	}
	u2 := cos2Alpha * (a*a - b*b) / (b * b)
	A := 1 + u2/16384*(4096+u2*(-768+u2*(320-175*u2)))
	B := u2 / 1024 * (256 + u2*(-128+u2*(74-47*u2)))
	dSigma := B * sinSigma * (cos2SigmaM + B/4*(cosSigma*(-1+2*cos2SigmaM*cos2SigmaM)-B/6*cos2SigmaM*(-3+4*sinSigma*sinSigma)*(-3+4*cos2SigmaM*cos2SigmaM)))
	s := b * A * (sigma - dSigma)
	az := math.Atan2(cosU2*sinLambda, cosU1*sinU2-sinU1*cosU2*cosLambda)
	return s * math.Sin(az), s * math.Cos(az)
}

// projParam reads +name=value from a PROJ string.
func projParam(projdef, name string) float64 {
	for _, p := range strings.Fields(projdef) {
		if v, ok := strings.CutPrefix(p, "+"+name+"="); ok {
			x, _ := strconv.ParseFloat(v, 64)
			return x
		}
	}
	return 0
}

func attrFloat(v interface{}) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int64:
		return float64(x), true
	case int32:
		return float64(x), true
	case uint64:
		return float64(x), true
	case uint32:
		return float64(x), true
	case []float64:
		if len(x) == 1 {
			return x[0], true
		}
	case []int64:
		if len(x) == 1 {
			return float64(x[0]), true
		}
	}
	return 0, false
}

func attrString(v interface{}) (string, bool) {
	switch x := v.(type) {
	case string:
		return strings.TrimRight(x, "\x00 "), true
	case []byte:
		return strings.TrimRight(string(x), "\x00 "), true
	case []string:
		if len(x) == 1 {
			return strings.TrimRight(x[0], "\x00 "), true
		}
	}
	return "", false
}
