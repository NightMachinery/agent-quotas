package render

// Golden dots: the unused resets an account holds (Codex's "Full reset"
// grants), one dot each in the dial's corners, with the full days it has
// left before it expires. Clockwise from the top right, soonest first.

import (
	"image"
	"image/color"
	"math"
	"sort"
	"strconv"
)

// maxDots is a dial's corners; an account with more shows the first four.
const maxDots = 4

// dotsOf is the figure in each dot: the full days left, 0 on the last day,
// "" when the expiry is unknown. Expired resets are left out.
func dotsOf(resets []any, now float64) []string {
	var days []float64
	unknown := 0
	for _, x := range resets {
		e, ok := asNumLoose(asObject(x).Get("expires_at"))
		switch {
		case !ok || !finite(e.F):
			unknown++
		case e.F > now:
			days = append(days, math.Min(99, math.Floor((e.F-now)/86400)))
		}
	}
	sort.Float64s(days)
	var out []string
	for _, n := range days {
		out = append(out, strconv.Itoa(int(n)))
	}
	for ; unknown > 0; unknown-- {
		out = append(out, "")
	}
	return out[:min(len(out), maxDots)]
}

func or2(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// dotCell is what a text dial shows of a dot at row, col ("" for nothing).
// A dot is two golden cells: the dial's corner cell, which the rings leave
// empty, and the one beside it (col -1 or dialCols). Without colour it is
// the corner cell alone, a circled number.
func (d dial) dotCell(row, col int, color bool) string {
	at := -1
	switch {
	case row == 0 && col >= dialCols-1:
		at = 0
	case row == dialRows-1 && col >= dialCols-1:
		at = 1
	case row == dialRows-1 && col <= 0:
		at = 2
	case row == 0 && col <= 0:
		at = 3
	}
	if at < 0 || at >= len(d.dots) {
		return ""
	}
	text := d.dots[at]
	if !color {
		if col != 0 && col != dialCols-1 {
			return ""
		}
		n, err := strconv.Atoi(text)
		switch {
		case err != nil || n > 20:
			return "●"
		case n == 0:
			return "⓿"
		case n <= 10:
			return string(rune('❶' + n - 1))
		}
		return string(rune('⓫' + n - 11))
	}
	for len(text) < 2 {
		text = " " + text
	}
	half := text[:1]
	if col == 0 || col == dialCols {
		half = text[1:]
	}
	return "\033[1;38;2;43;33;0;48;2;227;179;65m" + half + "\033[0m"
}

// digitStrokes draws 0 to 9 as strokes in a box 10 wide and 20 high.
var digitStrokes = [10][][][2]float64{
	{{{3, 0}, {7, 0}, {10, 4}, {10, 16}, {7, 20}, {3, 20}, {0, 16}, {0, 4}, {3, 0}}},
	{{{2, 4}, {6, 0}, {6, 20}}},
	{{{0, 4}, {3, 0}, {7, 0}, {10, 4}, {10, 7}, {0, 20}, {10, 20}}},
	{{{0, 3}, {3, 0}, {7, 0}, {10, 3.5}, {10, 6}, {7, 9.5}, {4, 9.5}}, {{7, 9.5}, {10, 13}, {10, 16.5}, {7, 20}, {3, 20}, {0, 17}}},
	{{{7, 20}, {7, 0}, {0, 14}, {10, 14}}},
	{{{9, 0}, {1, 0}, {0.5, 9}, {3, 7.5}, {7, 7.5}, {10, 11}, {10, 16}, {7, 20}, {3, 20}, {0, 17}}},
	{{{8.5, 0}, {3, 6}, {0, 12}, {0, 16}, {3, 20}, {7, 20}, {10, 16}, {10, 12}, {7, 8.5}, {3, 8.5}, {0, 12}}},
	{{{0, 0}, {10, 0}, {4, 20}}},
	{{{3, 0}, {7, 0}, {10, 3}, {10, 6}, {7, 9.5}, {3, 9.5}, {0, 6}, {0, 3}, {3, 0}}, {{3, 9.5}, {0, 13}, {0, 17}, {3, 20}, {7, 20}, {10, 17}, {10, 13}, {7, 9.5}}},
	{{{1.5, 20}, {7, 14}, {10, 8}, {10, 4}, {7, 0}, {3, 0}, {0, 4}, {0, 8}, {3, 11.5}, {7, 11.5}, {10, 8}}},
}

// segmentDistance is how far x, y is from the segment a to b.
func segmentDistance(x, y float64, a, b [2]float64) float64 {
	dx, dy := b[0]-a[0], b[1]-a[1]
	t := math.Max(0, math.Min(1, ((x-a[0])*dx+(y-a[1])*dy)/(dx*dx+dy*dy)))
	return math.Hypot(x-a[0]-t*dx, y-a[1]-t*dy)
}

// inFigure says whether x, y (from the dot's centre) is on the figure.
func inFigure(text string, x, y float64) bool {
	const advance, half = 14.5, 1.9 // from digit to digit; half a stroke
	x += (advance*float64(len(text)-1) + 10) / 2
	for _, ch := range text {
		for _, line := range digitStrokes[ch-'0'] {
			for i := 1; i < len(line); i++ {
				if segmentDistance(x, y+10, line[i-1], line[i]) <= half {
					return true
				}
			}
		}
		x -= advance
	}
	return false
}

// pngDots draws the dots over the dial's image, each cut out of the ring by
// a clear rim. The rim leaves part of the ring, so no arc is hidden.
func (d dial) pngDots(img *image.NRGBA) {
	const (
		r, rim = 19.5, 22.5
		off    = dialPixels/2 - 20 // of a dot's centre from the dial's
		n      = 4                 // samples per pixel side
	)
	gold, ink := rgba{227, 179, 65, 1}, rgba{43, 33, 0, 1}
	for i, text := range d.dots {
		corner := [maxDots][2]float64{{1, -1}, {1, 1}, {-1, 1}, {-1, -1}}[i]
		cx, cy := dialPixels/2+off*corner[0], dialPixels/2+off*corner[1]
		for py := max(0, int(cy-rim)); py < min(dialPixels, int(cy+rim)+1); py++ {
			for px := max(0, int(cx-rim)); px < min(dialPixels, int(cx+rim)+1); px++ {
				var clear, disc, fig float64
				for s := 0; s < n*n; s++ {
					x := float64(px) + (float64(s%n)+0.5)/n - cx
					y := float64(py) + (float64(s/n)+0.5)/n - cy
					dist := math.Hypot(x, y)
					if dist > rim {
						continue
					}
					clear++
					if dist > r {
						continue
					}
					if inFigure(text, x, y) {
						fig++
					} else {
						disc++
					}
				}
				if clear == 0 {
					continue
				}
				old := img.NRGBAAt(px, py)
				keep := float64(old.A) / 255 * (1 - clear/(n*n))
				g, k := disc/(n*n), fig/(n*n)
				a := keep + g + k
				if a <= 0 {
					img.SetNRGBA(px, py, color.NRGBA{})
					continue
				}
				mix := func(o uint8, gc, kc float64) uint8 { return uint8((float64(o)*keep+gc*g+kc*k)/a + 0.5) }
				img.SetNRGBA(px, py, color.NRGBA{mix(old.R, gold.r, ink.r), mix(old.G, gold.g, ink.g), mix(old.B, gold.b, ink.b), uint8(math.Min(1, a)*255 + 0.5)})
			}
		}
	}
}
