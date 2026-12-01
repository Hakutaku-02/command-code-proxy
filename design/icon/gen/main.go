// 图标资产生成器（定稿）：F1 纯旋转 180°，不加缺口。
// 32x32 设计网格，按目标尺寸自适应超采样，输出 SVG 母版、多尺寸 PNG、Windows ICO。
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
)

const designGrid = 32.0

// rotDeg 定稿旋转角：F1 绕画布中心旋转 180 度。
const rotDeg = 180.0

type shape func(x, y float64) bool

func rrectS(x0, y0, x1, y1, r float64) shape {
	return func(x, y float64) bool {
		if x < x0 || x > x1 || y < y0 || y > y1 {
			return false
		}
		dx := math.Max(math.Max(x0+r-x, x-(x1-r)), 0)
		dy := math.Max(math.Max(y0+r-y, y-(y1-r)), 0)
		return dx*dx+dy*dy <= r*r
	}
}

func circS(cx, cy, r float64) shape {
	return func(x, y float64) bool {
		dx, dy := x-cx, y-cy
		return dx*dx+dy*dy <= r*r
	}
}

func orS(list ...shape) shape {
	return func(x, y float64) bool {
		for _, s := range list {
			if s(x, y) {
				return true
			}
		}
		return false
	}
}

const (
	tileX0, tileY0, tileX1, tileY1, tileR = 1.0, 1.0, 31.0, 31.0, 7.0
	headX0, headY0, headX1, headY1, headR = 6.0, 7.6, 16.8, 24.4, 1.5
	bodyCx, bodyCy, bodyR                 = 16.8, 16.0, 8.4
)

var tile = rrectS(tileX0, tileY0, tileX1, tileY1, tileR)

// f1Base 原始造型：左侧方头 + 右侧圆身。
var f1Base = orS(rrectS(headX0, headY0, headX1, headY1, headR), circS(bodyCx, bodyCy, bodyR))

// glyph 把 f1Base 绕画布中心旋转 rotDeg 度，不加任何缺口。
var glyph = func() shape {
	rad := rotDeg * math.Pi / 180
	c, sn := math.Cos(rad), math.Sin(rad)
	return func(x, y float64) bool {
		dx := x - 16
		dy := y - 16
		return f1Base(16+dx*c+dy*sn, 16-dx*sn+dy*c)
	}
}()

func ssFor(size int) int {
	s := 1024 / size
	if s < 1 {
		s = 1
	}
	if s > 16 {
		s = 16
	}
	return s
}

func render(size int) *image.NRGBA {
	ss := ssFor(size)
	N := float64(ss * ss)
	W := float64(size * ss)
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	for py := 0; py < size; py++ {
		for px := 0; px < size; px++ {
			var cT, cG int
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					dx := (float64(px*ss+sx) + 0.5) * designGrid / W
					dy := (float64(py*ss+sy) + 0.5) * designGrid / W
					if tile(dx, dy) {
						cT++
						if glyph(dx, dy) {
							cG++
						}
					}
				}
			}
			if cT == 0 {
				continue
			}
			aT := float64(cT) / N
			aG := float64(cG) / N
			aOut := aG + aT*(1-aG)
			if aOut <= 0 {
				continue
			}
			ch := func(tc float64) uint8 {
				return uint8(math.Round((255*aG + tc*aT*(1-aG)) / aOut))
			}
			img.SetNRGBA(px, py, color.NRGBA{ch(37), ch(99), ch(235), uint8(math.Round(aOut * 255))})
		}
	}
	return img
}

func encodePNG(img *image.NRGBA) []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// dibFor 生成 ICO 内嵌的 32 位 BMP 条目：BITMAPINFOHEADER + BGRA 自底向上 + 全零 AND 掩码。
func dibFor(img *image.NRGBA) []byte {
	w := img.Bounds().Max.X
	h := img.Bounds().Max.Y
	andRow := ((w + 31) / 32) * 4
	andSize := andRow * h
	xorSize := w * h * 4
	buf := new(bytes.Buffer)

	le := func(v any) { _ = binary.Write(buf, binary.LittleEndian, v) }
	le(uint32(40))
	le(int32(w))
	le(int32(h * 2))
	le(uint16(1))
	le(uint16(32))
	le(uint32(0))
	le(uint32(xorSize + andSize))
	le(int32(0))
	le(int32(0))
	le(uint32(0))
	le(uint32(0))

	for y := h - 1; y >= 0; y-- {
		for x := 0; x < w; x++ {
			c := img.NRGBAAt(x, y)
			buf.Write([]byte{c.B, c.G, c.R, c.A})
		}
	}
	buf.Write(make([]byte, andSize))
	return buf.Bytes()
}

// writeICO 组合多尺寸条目：<=64 用 BMP 保证老外壳兼容，>=128 用 PNG 压缩体积。
func writeICO(path string, sizes []int) {
	type entry struct {
		size int
		data []byte
	}
	var entries []entry
	for _, s := range sizes {
		img := render(s)
		if s <= 64 {
			entries = append(entries, entry{s, dibFor(img)})
		} else {
			entries = append(entries, entry{s, encodePNG(img)})
		}
	}

	buf := new(bytes.Buffer)
	le := func(v any) { _ = binary.Write(buf, binary.LittleEndian, v) }
	le(uint16(0))
	le(uint16(1))
	le(uint16(len(entries)))

	offset := 6 + 16*len(entries)
	for _, e := range entries {
		dim := byte(e.size)
		if e.size >= 256 {
			dim = 0
		}
		buf.WriteByte(dim)
		buf.WriteByte(dim)
		buf.WriteByte(0)
		buf.WriteByte(0)
		le(uint16(1))
		le(uint16(32))
		le(uint32(len(e.data)))
		le(uint32(offset))
		offset += len(e.data)
	}
	for _, e := range entries {
		buf.Write(e.data)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		panic(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		panic(err)
	}
}

// svgFor 输出矢量母版。旋转用 transform 表达，图形本身不裁剪。
func svgFor(name string) string {
	return fmt.Sprintf("<svg xmlns=\"http://www.w3.org/2000/svg\" width=\"512\" height=\"512\" viewBox=\"0 0 32 32\">\n"+
		"  <title>%s</title>\n"+
		"  <rect x=\"%.1f\" y=\"%.1f\" width=\"%.1f\" height=\"%.1f\" rx=\"%.1f\" fill=\"#%02X%02X%02X\"/>\n"+
		"  <g fill=\"#FFFFFF\" transform=\"rotate(%.1f 16 16)\">\n"+
		"    <rect x=\"%.1f\" y=\"%.1f\" width=\"%.1f\" height=\"%.1f\" rx=\"%.1f\"/>\n"+
		"    <circle cx=\"%.1f\" cy=\"%.1f\" r=\"%.1f\"/>\n"+
		"  </g>\n"+
		"</svg>\n",
		name,
		tileX0, tileY0, tileX1-tileX0, tileY1-tileY0, tileR, 37, 99, 235,
		rotDeg,
		headX0, headY0, headX1-headX0, headY1-headY0, headR,
		bodyCx, bodyCy, bodyR)
}

func saveFile(path string, data []byte) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		panic(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		panic(err)
	}
}

func main() {
	const name = "cmdc-proxy"
	dir := filepath.Join("design", "icon", "out", "final_180")

	saveFile(filepath.Join(dir, name+".svg"), []byte(svgFor(name)))
	for _, s := range []int{512, 256, 128, 64, 48, 40, 32, 24, 20, 16} {
		saveFile(filepath.Join(dir, fmt.Sprintf("%s-%d.png", name, s)), encodePNG(render(s)))
	}
	writeICO(filepath.Join(dir, name+".ico"), []int{16, 20, 24, 32, 40, 48, 64, 128, 256})
	saveFile(filepath.Join(dir, "tray-32.png"), encodePNG(render(32)))
	saveFile(filepath.Join(dir, "tray-16.png"), encodePNG(render(16)))
	fmt.Printf("已生成 180 度定稿 -> %s\n", dir)
}
