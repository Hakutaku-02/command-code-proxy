// Package app 的图标资源。图标由 design/icon/gen 生成，
// 这里只做嵌入，不在运行期重绘，保证界面与打包产物使用同一份像素。
package app

import (
	_ "embed"
	"fmt"
	"image/png"
	"bytes"
)

// 托盘图标：32x32 PNG，蓝底圆角砖 + F1 旋转 180° 造型。
//
//go:embed assets/icon-32.png
var trayIconPNG []byte

// 窗口图标：256x256 PNG，用于标题栏与任务栏按钮。
//
//go:embed assets/icon-256.png
var windowIconPNG []byte

// 编译期无法校验图片内容，这里在包初始化时确认图标尺寸，
// 避免资源被误替换后托盘或窗口静默显示空白图标。
func init() {
	if err := checkIconSize(trayIconPNG, 32, "assets/icon-32.png"); err != nil {
		panic(err)
	}
	if err := checkIconSize(windowIconPNG, 256, "assets/icon-256.png"); err != nil {
		panic(err)
	}
}

func checkIconSize(data []byte, want int, name string) error {
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("%s 不是有效的 PNG: %w", name, err)
	}
	if cfg.Width != want || cfg.Height != want {
		return fmt.Errorf("%s 尺寸应为 %dx%d，实际 %dx%d", name, want, want, cfg.Width, cfg.Height)
	}
	return nil
}
