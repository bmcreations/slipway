//go:build ignore

// icons_gen draws the remote build page's home-screen icons: a white
// install arrow over a tray, on a blue square that iOS rounds itself.
// Run it from web/ with: go run icons_gen.go
package main

import (
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"os"
	"strconv"
)

// inside reports whether the point (x, y), in units of the icon's side,
// is on the glyph.
func inside(x, y float64) bool {
	// The arrow's shaft, with a round top.
	if x >= 0.445 && x <= 0.555 && y >= 0.245 && y <= 0.50 {
		return true
	}
	if math.Hypot(x-0.5, y-0.245) <= 0.055 {
		return true
	}
	// The arrow's head: a triangle pointing down.
	if y >= 0.45 && y <= 0.66 {
		half := 0.205 * (0.66 - y) / 0.21
		if math.Abs(x-0.5) <= half {
			return true
		}
	}
	// The tray: a bar with round ends.
	const left, right, top, bottom = 0.255, 0.745, 0.735, 0.80
	r := (bottom - top) / 2
	if y >= top && y <= bottom {
		if x >= left+r && x <= right-r {
			return true
		}
		if math.Hypot(x-(left+r), y-(top+r)) <= r || math.Hypot(x-(right-r), y-(top+r)) <= r {
			return true
		}
	}
	return false
}

func draw(size int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	const ss = 4 // samples per pixel side
	top := [3]float64{0x1f, 0x8f, 0xff}
	bottom := [3]float64{0x00, 0x62, 0xe0}
	for py := 0; py < size; py++ {
		t := float64(py) / float64(size-1)
		var bg [3]float64
		for i := range bg {
			bg[i] = top[i] + (bottom[i]-top[i])*t
		}
		for px := 0; px < size; px++ {
			hits := 0
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					x := (float64(px) + (float64(sx)+0.5)/ss) / float64(size)
					y := (float64(py) + (float64(sy)+0.5)/ss) / float64(size)
					if inside(x, y) {
						hits++
					}
				}
			}
			a := float64(hits) / (ss * ss)
			mix := func(c float64) uint8 { return uint8(math.Round(c*(1-a) + 255*a)) }
			img.SetRGBA(px, py, color.RGBA{mix(bg[0]), mix(bg[1]), mix(bg[2]), 255})
		}
	}
	return img
}

func main() {
	for _, size := range []int{180, 192, 512} {
		f, err := os.Create("icon-" + strconv.Itoa(size) + ".png")
		if err != nil {
			log.Fatal(err)
		}
		if err := png.Encode(f, draw(size)); err != nil {
			log.Fatal(err)
		}
		if err := f.Close(); err != nil {
			log.Fatal(err)
		}
	}
}
