package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/ben/ikite-go/internal/squall"
)

// spotStats prints, for each frame, the rain in a 3 km disk at Kiryat Haim and
// the heaviest rain within 10 km, for IMS and RainViewer.
func spotStats(dir, day, from, to string) {
	geo := squall.GeometryFor(squall.KiryatHaim)
	t0, _ := time.Parse("1504", from)
	t1, _ := time.Parse("1504", to)
	stat := func(g *squall.Grid) string {
		r3 := 3 / geo.KmPerPx
		r10 := 10 / geo.KmPerPx
		wet, n, max3, max10 := 0, 0, 0, 0
		for dy := -int(r10); dy <= int(r10); dy++ {
			for dx := -int(r10); dx <= int(r10); dx++ {
				d := math.Hypot(float64(dx), float64(dy))
				v := g.At(int(geo.TX)+dx, int(geo.TY)+dy)
				if d <= r3 {
					n++
					if v >= 15 {
						wet++
					}
					if v > max3 {
						max3 = v
					}
				}
				if d <= r10 && v > max10 {
					max10 = v
				}
			}
		}
		return fmt.Sprintf("disk %.2f max3 %2d (%4.1f mm/h) max10 %2d", float64(wet)/float64(n), max3, squall.RainRate(max3), max10)
	}
	for t := t0; !t.After(t1); t = t.Add(5 * time.Minute) {
		line := t.Format("15:04")
		if b, err := os.ReadFile(filepath.Join(dir, "ims", day, t.Format("1504")+".png")); err == nil {
			if g, err := squall.DecodeIMS(b); err == nil {
				line += "  IMS " + stat(g)
			}
		}
		if b, err := os.ReadFile(filepath.Join(dir, day, t.Format("1504")+".png")); err == nil {
			if g, err := squall.Decode(b); err == nil {
				line += "  | RV " + stat(g)
			}
		}
		fmt.Println(line)
	}
}
