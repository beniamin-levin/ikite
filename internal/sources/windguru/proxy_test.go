package windguru

import (
	"testing"

	"github.com/ben/ikite-go/internal/begetproxy"
)

func TestProxyGetRefusesDirect(t *testing.T) {
	for _, p := range []*begetproxy.Client{nil, begetproxy.New("", ""), begetproxy.New("direct", "")} {
		if _, err := proxyGet(p, "https://www.windguru.cz/", nil); err == nil {
			t.Errorf("proxyGet(%v) fetched without a proxy", p)
		}
	}
	if _, err := (&ForecastClient{Proxy: begetproxy.New("direct", "")}).fetchMicro("https://micro.windguru.cz/?s=1&m=all"); err == nil {
		t.Error("fetchMicro fetched without a proxy")
	}
}
