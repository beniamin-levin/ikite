package squall

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
)

// The IMS radar frames are 940×940 rain overlays around the Bet Dagan radar.
// IMS does not publish their extent; it was fitted (29 Nov 2026, cmd/imsfit)
// by matching the rain in 2,600 IMS/RainViewer frame pairs from 7 Oct – 29 Nov:
// IMS pixel (u, v) is at RainViewer tile pixel (imsSX·u + imsOX, imsSY·v + imsOY).
// The image centre lands ~4 km from the radar. The best match pairs a
// RainViewer frame with the IMS frame 10 minutes older (rainViewerLagMin):
// RainViewer shows the rain ~10 min before its frame time.
const (
	imsSX, imsSY = 1.100, 1.194
	imsOX, imsOY = -323.0, -68.5
	// rainViewerLagMin: a RainViewer frame shows the rain this many minutes
	// before its time stamp (60% of IMS rain pixels match at 10 min, 39% at 0).
	rainViewerLagMin = 10
	// imsPublishMin: IMS frames appear about this long after the scan
	// (6–15 min, 9 on average, Oct–Nov 2026).
	imsPublishMin = 9
)

// imsStop is one step of the IMS colour bar (radar_colorbar in the index).
type imsStop struct {
	mmh     float64
	r, g, b float64
}

// imsBar is the IMS colour bar, weakest first. The images blend between the
// steps, so a colour is read by its nearest point on the bar.
var imsBar = []imsStop{
	{0.1, 0x01, 0x65, 0xef}, {0.2, 0x00, 0xc3, 0xc9}, {0.7, 0x00, 0xa0, 0x9b}, {1.2, 0x00, 0x8c, 0x4d},
	{2, 0x00, 0xb0, 0x2c}, {4, 0x01, 0xd3, 0x1c}, {6, 0x12, 0xf2, 0x18}, {9, 0x7c, 0xff, 0x21},
	{13, 0xfe, 0xfd, 0x19}, {18, 0xff, 0xcf, 0x00}, {24, 0xff, 0xa8, 0x00}, {30, 0xff, 0x7d, 0x01},
	{40, 0xfb, 0x3f, 0x00}, {50, 0xe1, 0x0a, 0x12}, {100, 0xd0, 0x00, 0x78}, {200, 0xff, 0x00, 0xfe},
}

// IMSRate reads a colour of the IMS image as mm/h (0 for transparent).
func IMSRate(c color.Color) float64 {
	n := color.NRGBAModel.Convert(c).(color.NRGBA)
	if n.A < 128 {
		return 0
	}
	r, g, b := float64(n.R), float64(n.G), float64(n.B)
	best, bestD := 0.0, math.Inf(1)
	for i := 0; i+1 < len(imsBar); i++ {
		a, z := imsBar[i], imsBar[i+1]
		dr, dg, db := z.r-a.r, z.g-a.g, z.b-a.b
		l2 := dr*dr + dg*dg + db*db
		t := 0.0
		if l2 > 0 {
			t = math.Max(0, math.Min(1, ((r-a.r)*dr+(g-a.g)*dg+(b-a.b)*db)/l2))
		}
		er, eg, eb := a.r+t*dr-r, a.g+t*dg-g, a.b+t*db-b
		if d := er*er + eg*eg + eb*eb; d < bestD {
			bestD = d
			best = math.Exp(math.Log(a.mmh) + t*(math.Log(z.mmh)-math.Log(a.mmh)))
		}
	}
	return best
}

// RateDBZ is the reflectivity of a rain rate (Marshall–Palmer, RainRate's inverse).
func RateDBZ(mmh float64) int {
	if mmh <= 0 {
		return 0
	}
	return int(math.Round(10 * math.Log10(200*math.Pow(mmh, 1.6))))
}

// DecodeIMS turns an IMS radar frame into dBZ on the RainViewer tile, so the
// rain rules run on it unchanged.
func DecodeIMS(pngBytes []byte) (*Grid, error) {
	im, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return nil, fmt.Errorf("decode IMS radar png: %w", err)
	}
	b := im.Bounds()
	// Read each palette colour once.
	var dbzOf func(x, y int) int8
	if p, ok := im.(*image.Paletted); ok {
		lut := make([]int8, len(p.Palette))
		for i, c := range p.Palette {
			lut[i] = int8(RateDBZ(IMSRate(c)))
		}
		dbzOf = func(x, y int) int8 { return lut[p.ColorIndexAt(x, y)] }
	} else {
		dbzOf = func(x, y int) int8 { return int8(RateDBZ(IMSRate(im.At(x, y)))) }
	}
	g := &Grid{W: tileSize, H: tileSize, DBZ: make([]int8, tileSize*tileSize)}
	for ty := 0; ty < tileSize; ty++ {
		v := int(math.Floor((float64(ty) + 0.5 - imsOY) / imsSY))
		if v < 0 || v >= b.Dy() {
			continue
		}
		for tx := 0; tx < tileSize; tx++ {
			u := int(math.Floor((float64(tx) + 0.5 - imsOX) / imsSX))
			if u < 0 || u >= b.Dx() {
				continue
			}
			g.DBZ[ty*tileSize+tx] = dbzOf(b.Min.X+u, b.Min.Y+v)
		}
	}
	return g, nil
}

// MaxDBZ is the heaviest rain anywhere on the grid.
func (g *Grid) MaxDBZ() int {
	m := 0
	for _, d := range g.DBZ {
		if int(d) > m {
			m = int(d)
		}
	}
	return m
}
