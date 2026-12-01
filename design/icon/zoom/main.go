// 放大用户提供的托盘截图，便于逐个辨认图标；同时定位蓝色图标的位置。
package main

import (
	"fmt"
	"image"
	"image/png"
	"os"
)

func main() {
	f, err := os.Open("C:/Users/Hakutaku02/.minimax/v2/assets/2026/12/01/16-32-12-912-asset_20261201-163212-912_f86dd41afdba_7276a742-image.png")
	if err != nil {
		panic(err)
	}
	defer f.Close()
	im, err := png.Decode(f)
	if err != nil {
		panic(err)
	}
	b := im.Bounds()
	fmt.Printf("原图: %dx%d\n", b.Max.X, b.Max.Y)

	const factor = 6
	out := image.NewNRGBA(image.Rect(0, 0, b.Max.X*factor, b.Max.Y*factor))
	for y := 0; y < b.Max.Y*factor; y++ {
		for x := 0; x < b.Max.X*factor; x++ {
			out.Set(x, y, im.At(x/factor, y/factor))
		}
	}
	of, err := os.Create("D:/CodeProject/Go/cmdc-proxy/build/icon/tray-user-zoom.png")
	if err != nil {
		panic(err)
	}
	defer of.Close()
	if err := png.Encode(of, out); err != nil {
		panic(err)
	}
	fmt.Printf("放大 %dx 完成\n", factor)
}
