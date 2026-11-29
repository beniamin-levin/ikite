// imsfit: fit the IMS radar image extent onto the RainViewer tile and measure
// the time lag between the two (exploratory; run on the server's archive).
package main

import (
	"flag"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ben/ikite-go/internal/squall"
)

const blk = 4 // RainViewer block size in px

type pt struct{ x, y int16 }

func imsMask(path string) ([]pt, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	im, err := png.Decode(f)
	if err != nil {
		return nil, err
	}
	var out []pt
	b := im.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y += 2 {
		for x := b.Min.X; x < b.Max.X; x += 2 {
			if _, _, _, a := im.At(x, y).RGBA(); a > 0x8000 {
				out = append(out, pt{int16(x), int16(y)})
			}
		}
	}
	return out, nil
}

func rvMask(path string) ([]bool, int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, false
	}
	g, err := squall.Decode(b)
	if err != nil {
		return nil, 0, false
	}
	n := g.W / blk
	m := make([]bool, n*n)
	any := false
	for y := 0; y < g.H; y++ {
		for x := 0; x < g.W; x++ {
			if g.At(x, y) >= 15 {
				m[(y/blk)*n+x/blk], any = true, true
			}
		}
	}
	return m, n, any
}

type pair struct {
	ims []pt
	rv  []bool
	n   int
}

func main() {
	dir := flag.String("dir", "", "archive dir")
	days := flag.String("day", "2026/11/29", "comma-separated days")
	only := flag.Int("lag", 0, "fit only this lag, from many starts")
	geom := flag.String("geom", "1.09,1.09,-320,-36", "start sx,sy,ox,oy")
	spot := flag.String("spot", "", "from,to: print the rain at the spot per frame")
	flag.Parse()
	if *spot != "" {
		spotStats(*dir, *days, (*spot)[:4], (*spot)[5:])
		return
	}
	ims := map[time.Time][]pt{}
	rv := map[time.Time]pair{}
	for _, d := range strings.Split(*days, ",") {
		day, err := time.Parse("2006/01/02", d)
		if err != nil {
			continue
		}
		for m := 0; m < 24*60; m += 5 {
			t := day.Add(time.Duration(m) * time.Minute)
			if p, err := imsMask(filepath.Join(*dir, "ims", d, t.Format("1504")+".png")); err == nil && len(p) >= 50 {
				ims[t] = p
			}
			if m%10 == 0 {
				if mk, n, any := rvMask(filepath.Join(*dir, d, t.Format("1504")+".png")); any {
					rv[t] = pair{rv: mk, n: n}
				}
			}
		}
	}
	fmt.Println("ims frames", len(ims), "rv frames", len(rv))
	var sx, sy, ox, oy float64
	fmt.Sscanf(*geom, "%g,%g,%g,%g", &sx, &sy, &ox, &oy)
	lags := []int{-10, -5, 0, 5, 10, 15, 20, 25}
	if *only != 0 {
		lags = []int{*only}
	}
	for _, lag := range lags {
		var pairs []pair
		for t, r := range rv {
			if p, ok := ims[t.Add(-time.Duration(lag)*time.Minute)]; ok {
				r.ims = p
				pairs = append(pairs, r)
			}
		}
		fmt.Printf("lag %d pairs %d fixed-geom hit %.3f\n", lag, len(pairs), score(pairs, sx, sy, ox, oy))
		starts := [][4]float64{{sx, sy, ox, oy}}
		if *only != 0 {
			for _, y := range []float64{1.10, 1.15, 1.20, 1.25} {
				for _, o := range []float64{-40, -60, -80, -100} {
					starts = append(starts, [4]float64{1.10, y, -323, o})
				}
			}
		}
		for _, st := range starts {
			a, b, c, d, h := refineFit(pairs, st[0], st[1], st[2], st[3])
			fmt.Printf("lag %d refined sx %.4f sy %.4f off %.1f,%.1f hit %.3f\n", lag, a, b, c, d, h)
		}
	}
}

// score: mean share of IMS wet pixels landing on RainViewer wet blocks.
func score(pairs []pair, sx, sy, ox, oy float64) float64 {
	var hit, tot float64
	for _, pr := range pairs {
		var h, t float64
		lim := float64(pr.n * blk)
		for _, p := range pr.ims {
			x, y := float64(p.x)*sx+ox, float64(p.y)*sy+oy
			if x < 0 || y < 0 || x >= lim || y >= lim {
				continue
			}
			t++
			if pr.rv[int(y)/blk*pr.n+int(x)/blk] {
				h++
			}
		}
		if t >= 20 {
			hit += h / t
			tot++
		}
	}
	if tot == 0 {
		return 0
	}
	return hit / tot
}

func refineFit(pairs []pair, sx, sy, ox, oy float64) (float64, float64, float64, float64, float64) {
	best := score(pairs, sx, sy, ox, oy)
	for _, step := range []float64{8, 4, 2, 1, 0.5} {
		for improved := true; improved; {
			improved = false
			for _, d := range [][4]float64{{0.01, 0, 0, 0}, {-0.01, 0, 0, 0}, {0, 0.01, 0, 0}, {0, -0.01, 0, 0}, {0, 0, 1, 0}, {0, 0, -1, 0}, {0, 0, 0, 1}, {0, 0, 0, -1},
				{0.01, 0.01, -4.7, -4.7}, {-0.01, -0.01, 4.7, 4.7}} {
				k := step / 4
				nsx, nsy, nox, noy := sx+d[0]*k, sy+d[1]*k, ox+d[2]*step, oy+d[3]*step
				if v := score(pairs, nsx, nsy, nox, noy); v > best {
					best, sx, sy, ox, oy, improved = v, nsx, nsy, nox, noy, true
				}
			}
		}
	}
	return sx, sy, ox, oy, best
}
