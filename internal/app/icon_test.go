package app

import "testing"

func TestCheckIconSize(t *testing.T) {
	if err := checkIconSize(trayIconPNG, 32, "tray"); err != nil {
		t.Fatalf("托盘图标尺寸校验本应通过: %v", err)
	}
	if err := checkIconSize(windowIconPNG, 256, "window"); err != nil {
		t.Fatalf("窗口图标尺寸校验本应通过: %v", err)
	}
	if err := checkIconSize(trayIconPNG, 256, "tray"); err == nil {
		t.Fatal("尺寸不符时本应报错")
	}
	if err := checkIconSize([]byte("not a png"), 32, "bad"); err == nil {
		t.Fatal("非 PNG 数据本应报错")
	}
}
