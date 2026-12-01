// 一致性验证：定稿成品 vs 托盘接入代码，逐字节与逐像素比对。
package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
)

const designGrid = 32.0
const trayCSSamples = 16

func inRoundedRect(x, y, x0, y0, x1, y1, r float64) bool {
	if x < x0 || x > x1 || y < y0 || y > y1 {
		return false
	}
	dx := math.Max(math.Max(x0+r-x, x-(x1-r)), 0)
	dy := math.Max(math.Max(y0+r-y, y-(y1-r)), 0)
	return dx*dx+dy*dy <= r*r
}

func inCircle(x, y, cx, cy, r float64) bool {
	dx, dy := x-cx, y-cy
	return dx*dx+dy*dy <= r*r
}

// f1Base 原始造型：左侧方头 + 右侧圆身。
func f1Base(x, y float64) bool {
	return inRoundedRect(x, y, 6.0, 7.6, 16.8, 24.4, 1.5) || inCircle(x, y, 16.8, 16.0, 8.4)
}

// trayGlyph180 在托盘代码里按旋转 180 度后的坐标直接求值，避免运行时三角函数。
func trayGlyph180(x, y float64) bool {
	return f1Base(32-x, 32-y)
}

func buildTrayIconPNG() []byte {
	const size = 32
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	brand := [3]float64{37, 99, 235}
	total := float64(trayCSSamples * trayCSSamples)
	for py := 0; py < size; py++ {
		for px := 0; px < size; px++ {
			var covTile, covGlyph int
			for sy := 0; sy < trayCSSamples; sy++ {
				for sx := 0; sx < trayCSSamples; sx++ {
					x := (float64(px*trayCSSamples+sx) + 0.5) * designGrid / float64(size*trayCSSamples)
					y := (float64(py*trayCSSamples+sy) + 0.5) * designGrid / float64(size*trayCSSamples)
					if !inRoundedRect(x, y, 1, 1, 31, 31, 7.0) {
						continue
					}
					covTile++
					if trayGlyph180(x, y) {
						covGlyph++
					}
				}
			}
			if covTile == 0 {
				continue
			}
			aTile := float64(covTile) / total
			aGlyph := float64(covGlyph) / total
			aOut := aGlyph + aTile*(1-aGlyph)
			if aOut <= 0 {
				continue
			}
			mix := func(base float64) uint8 {
				return uint8(math.Round((255*aGlyph + base*aTile*(1-aGlyph)) / aOut))
			}
			img.SetNRGBA(px, py, color.NRGBA{mix(brand[0]), mix(brand[1]), mix(brand[2]), uint8(math.Round(aOut * 255))})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func loadPNG(path string) *image.NRGBA {
	f, err := os.Open(path)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	im, err := png.Decode(f)
	if err != nil {
		panic(err)
	}
	b := im.Bounds()
	out := image.NewNRGBA(image.Rect(0, 0, b.Max.X, b.Max.Y))
	for y := 0; y < b.Max.Y; y++ {
		for x := 0; x < b.Max.X; x++ {
			out.Set(x, y, im.At(x, y))
		}
	}
	return out
}

func diffPixels(a, b *image.NRGBA) int {
	if a.Bounds() != b.Bounds() {
		return -1
	}
	n := 0
	bnd := a.Bounds()
	for y := 0; y < bnd.Max.Y; y++ {
		for x := 0; x < bnd.Max.X; x++ {
			if a.NRGBAAt(x, y) != b.NRGBAAt(x, y) {
				n++
			}
		}
	}
	return n
}

func main() {
	base := "design/icon/out/final_180"

	want, err := os.ReadFile(base + "/tray-32.png")
	if err != nil {
		panic(err)
	}
	got := buildTrayIconPNG()
	if bytes.Equal(got, want) {
		fmt.Printf("[1] 托盘代码 vs tray-32.png：字节完全相同（%d 字节）\n", len(got))
	} else {
		fmt.Printf("[1] 不一致：got=%d want=%d\n", len(got), len(want))
		os.Exit(1)
	}

	final32 := loadPNG(base + "/cmdc-proxy-32.png")
	tray32 := loadPNG(base + "/tray-32.png")
	fmt.Printf("[2] cmdc-proxy-32.png vs tray-32.png：差异 %d 点\n", diffPixels(final32, tray32))

	fmt.Printf("[3] 旋转校验：原始左侧(9,16)=%v -> 旋转后(23,16)=%v\n",
		f1Base(9, 16), trayGlyph180(23, 16))
	fmt.Printf("    原始右侧(22,16)=%v -> 旋转后(10,16)=%v\n",
		f1Base(22, 16), trayGlyph180(10, 16))
}
