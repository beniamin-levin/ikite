package windguru

import (
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	"github.com/ben/ikite-go/internal/begetproxy"
	"github.com/ben/ikite-go/internal/models"
)

const userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/111.0.0.0 Safari/537.36"

const (
	wgOrigin  = "https://www.windguru.cz"
	wgReferer = "https://www.windguru.cz/"
)

func wgHeaders(netHost bool) map[string]string {
	h := map[string]string{
		"accept":          "*/*",
		"accept-language": "en-US,en;q=0.9",
		"origin":          wgOrigin,
		"referer":         wgReferer,
		"user-agent":      userAgent,
	}
	if netHost {
		h["authority"] = "www.windguru.net"
	}
	return h
}

type Client struct {
	Proxy *begetproxy.Client
}

func New(proxy *begetproxy.Client) *Client {
	return &Client{Proxy: proxy}
}

type weatherResp struct {
	Weather struct {
		// Some stations (Freegull, 2259) report no lull: wind_min is null
		// and wind_avg stands in for it.
		WindMin       *float64 `json:"wind_min"`
		WindAvg       *float64 `json:"wind_avg"`
		WindMax       float64  `json:"wind_max"`
		WindDirection float64  `json:"wind_direction"`
		Temperature   float64  `json:"temperature"`
		// When the station took this reading. A frozen station keeps returning
		// its last reading with its old time — which is how stuck data is caught.
		Unixtime int64 `json:"unixtime"`
	} `json:"weather"`
}

// proxyGet fetches a Windguru URL through the proxy only. A missing proxy or
// "direct" mode is an error, so the server never contacts Windguru itself.
func proxyGet(p *begetproxy.Client, url string, headers map[string]string) ([]byte, error) {
	if p == nil || p.URL == "" || p.URL == "direct" {
		return nil, fmt.Errorf("windguru: proxy not configured (direct fetch is not allowed)")
	}
	return p.Get(url, headers)
}

func stationURL(stationID int) string {
	return fmt.Sprintf("https://www.windguru.net/int/iapi.php?q=station&id_station=%d&weather=false", stationID)
}

func (c *Client) Fetch(stationID int) (*models.WindReading, string, error) {
	body, err := proxyGet(c.Proxy, stationURL(stationID), wgHeaders(true))
	if err != nil {
		return nil, string(body), err
	}
	if body[0] == '<' {
		return nil, string(body), fmt.Errorf("windguru station %d: blocked (HTML response)", stationID)
	}

	reading, err := parseStation(body)
	if err != nil {
		return nil, string(body), fmt.Errorf("decode windguru %d: %w", stationID, err)
	}
	return reading, string(body), nil
}

// parseStation reads a Windguru station payload. SourceAt stays zero when the
// station reports no reading time (an offline station, e.g. Paros).
func parseStation(body []byte) (*models.WindReading, error) {
	var parsed weatherResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	temp := parsed.Weather.Temperature
	var wind float64
	if w := parsed.Weather.WindMin; w != nil {
		wind = *w
	} else if w := parsed.Weather.WindAvg; w != nil {
		wind = *w
	}
	r := &models.WindReading{
		Wind:    wind,
		Gust:    parsed.Weather.WindMax,
		WindDir: parsed.Weather.WindDirection,
		Temp:    &temp,
	}
	if parsed.Weather.Unixtime > 0 {
		r.SourceAt = time.Unix(parsed.Weather.Unixtime, 0)
	}
	return r, nil
}

func forecastSpotURL(spotID int) string {
	return fmt.Sprintf("https://www.windguru.cz/int/iapi.php?q=forecast_spot&id_spot=%d", spotID)
}

func forecastModelURL(spotID int, mr modelRun) string {
	params := url.Values{
		"q":           {"forecast"},
		"id_model":    {fmt.Sprint(mr.IDModel)},
		"rundef":      {mr.Rundef},
		"id_spot":     {fmt.Sprint(spotID)},
		"cachefix":    {mr.Cachefix},
		"WGCACHEABLE": {"21600"},
	}
	return "https://www.windguru.net/int/iapi.php?" + params.Encode()
}
