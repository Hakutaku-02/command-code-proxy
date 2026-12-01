// 定稿效果图：180 度旋转图标在深/浅背景下的尺寸阶梯与 16px 真实像素放大。
package main

import (
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
)

func load(path string) *image.NRGBA {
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

func fill(dst *image.NRGBA, bg color.NRGBA) {
	for y := 0; y < dst.Bounds().Max.Y; y++ {
		for x := 0; x < dst.Bounds().Max.X; x++ {
			dst.Set(x, y, bg)
		}
	}
}

func blit(dst, src *image.NRGBA, ox, oy int) {
	b := src.Bounds()
	for y := 0; y < b.Max.Y; y++ {
		for x := 0; x < b.Max.X; x++ {
			c := src.NRGBAAt(x, y)
			if c.A == 0 {
				continue
			}
			X, Y := ox+x, oy+y
			if X < 0 || Y < 0 || X >= dst.Bounds().Max.X || Y >= dst.Bounds().Max.Y {
				continue
			}
			if c.A == 255 {
				dst.SetNRGBA(X, Y, c)
				continue
			}
			sa := float64(c.A) / 255
			d := dst.NRGBAAt(X, Y)
			da := float64(d.A) / 255
			oa := sa + da*(1-sa)
			if oa <= 0 {
				continue
			}
			mix := func(s, dd uint8) uint8 {
				return uint8((float64(s)*sa + float64(dd)*da*(1-sa)) / oa)
			}
			dst.SetNRGBA(X, Y, color.NRGBA{mix(c.R, d.R), mix(c.G, d.G), mix(c.B, d.B), uint8(oa * 255)})
		}
	}
}

func boxScale(src *image.NRGBA, size int) *image.NRGBA {
	sb := src.Bounds()
	sw, sh := sb.Max.X, sb.Max.Y
	out := image.NewNRGBA(image.Rect(0, 0, size, size))
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			x0, x1 := x*sw/size, (x+1)*sw/size
			y0, y1 := y*sh/size, (y+1)*sh/size
			if x1 <= x0 {
				x1 = x0 + 1
			}
			if y1 <= y0 {
				y1 = y0 + 1
			}
			var sr, sg, sb2, sa, n float64
			for yy := y0; yy < y1 && yy < sh; yy++ {
				for xx := x0; xx < x1 && xx < sw; xx++ {
					c := src.NRGBAAt(xx, yy)
					a := float64(c.A) / 255
					sr += float64(c.R) * a
					sg += float64(c.G) * a
					sb2 += float64(c.B) * a
					sa += a
					n++
				}
			}
			if n == 0 || sa == 0 {
				continue
			}
			out.SetNRGBA(x, y, color.NRGBA{
				R: uint8(sr / sa), G: uint8(sg / sa), B: uint8(sb2 / sa),
				A: uint8(sa / n * 255),
			})
		}
	}
	return out
}

func zoom(src *image.NRGBA, f int) *image.NRGBA {
	b := src.Bounds()
	out := image.NewNRGBA(image.Rect(0, 0, b.Max.X*f, b.Max.Y*f))
	for y := 0; y < out.Bounds().Max.Y; y++ {
		for x := 0; x < out.Bounds().Max.X; x++ {
			out.SetNRGBA(x, y, src.NRGBAAt(x/f, y/f))
		}
	}
	return out
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}

func sheet(out string, bg color.NRGBA) {
	dir := filepath.Join("design", "icon", "out", "final_180")
	pad := 20
	hi := 180
	cols := []int{64, 48, 32, 24, 20, 16}
	zoomF := 7
	zoomW := 16 * zoomF
	W := pad + hi + pad*2
	for range cols {
		W += 78
	}
	W += zoomW + pad
	H := hi + pad*2
	dst := image.NewNRGBA(image.Rect(0, 0, W, H))
	fill(dst, bg)
	blit(dst, boxScale(load(filepath.Join(dir, "cmdc-proxy-512.png")), hi), pad, pad)
	x := pad + hi + pad*2
	for _, c := range cols {
		img := load(filepath.Join(dir, "cmdc-proxy-"+itoa(c)+".png"))
		blit(dst, img, x+(64-c)/2, pad+(hi-c)/2)
		x += 78
	}
	blit(dst, zoom(load(filepath.Join(dir, "cmdc-proxy-16.png")), zoomF), x, pad+(hi-zoomW)/2)
	f, err := os.Create(out)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	if err := png.Encode(f, dst); err != nil {
		panic(err)
	}
}

func main() {
	dir := filepath.Join("design", "icon", "out", "final_180")
	sheet(filepath.Join(dir, "showcase-on-dark.png"), color.NRGBA{30, 30, 32, 255})
	sheet(filepath.Join(dir, "showcase-on-light.png"), color.NRGBA{246, 247, 249, 255})
	println("ok")
}
