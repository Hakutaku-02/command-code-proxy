# cmdc-proxy 图标设计

> 定稿：方向 A「转接件」，F1 造型**纯旋转 180°**，不加任何缺口。

## 一、设计内核

这个项目干的事：AI 客户端把请求交给本机，本机翻一遍再转给 Command Code。图标要表达的是**中间那一手**。

- 底色 `#2563EB`：沿用原托盘图标的品牌蓝。
- 图形纯白单色，任意底色可反色使用。
- 设计网格 32×32，圆角砖 `rect(1,1,30,30) r=7`。

## 二、定稿造型

原始 F1：左侧方头 `rrect(6, 7.6, 16.8, 24.4) r=1.5` + 右侧圆身 `circle(16.8, 16, 8.4)`。

定稿把它**绕画布中心 (16,16) 旋转 180°**，不加缺口、不改图元。旋转后等效为：

| 部件 | 旋转前 | 旋转后 |
| --- | --- | --- |
| 圆身 | 右侧 `circle(16.8, 16, 8.4)` | **左侧** |
| 方头 | 左侧 `rrect(6, 7.6, 16.8, 24.4)` | **右侧** |

实现上用 `f1Base(32-x, 32-y)` 求值，等价于绕中心旋转 180°，不引入运行时三角函数。

## 三、为什么不是字母 C

这个决定是权衡后的结果，记录原因避免返工。

**F1 是实心凸形。** 把 F1 每 15° 渲染一档共 24 个角度，逐个判读：

- 0° 读作 D
- 45°、60°、300°、315° 读作菱形或斜方块
- 90° 读作盾牌
- 150°、270° 读作拱门
- 180° 读作反写的 D

**没有任何角度读作 C。** C 的定义就是右侧有缺口，而 F1 四周全包着。想让缺口出现，必须挖掉一块材料。

试过的开口方案及结果：

| 开口方式 | 结果 |
| --- | --- |
| 矩形开口（朝右） | 能读作 C，但需要挖料 |
| 扇形开口 60/75/90° | 读作 **B**，尖角形成两个圆弧 |
| 圆头开口 | 仍属挖料 |

最终选择：**不要缺口**，接受纯旋转形态。因此这一版不读作 C，它读作一个带圆角左拱的方形块。

## 四、资产位置

```
design/icon/
├── gen/        资产生成器（形状定义、旋转、超采样渲染、SVG/PNG/ICO 导出）
├── verify/     托盘代码像素一致性验证
├── showcase/   效果图生成
└── out/
    ├── final_180/                  定稿
    │   ├── cmdc-proxy.svg          矢量母版
    │   ├── cmdc-proxy.ico          9 档 Windows 图标
    │   ├── cmdc-proxy-{16..512}.png
    │   ├── tray-16.png / tray-32.png
    │   └── showcase-on-{dark,light}.png
    ├── F1_square_to_round/         早期候选
    ├── F2_nub/                     早期候选
    ├── F3_plug/                    早期候选
    └── C_final/                    带缺口的 C 版（未采用，保留备查）
```

## 五、接进托盘

替换 `internal/app/gui.go:1718` 的 `buildTrayIconPNG()`，并**删掉 `"image/draw"` 导入**。

```go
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

// trayGlyph180 按旋转 180 度后的坐标求值，等价于绕画布中心旋转。
func trayGlyph180(x, y float64) bool {
	tx, ty := 32-x, 32-y
	return inRoundedRect(tx, ty, 6, 7.6, 16.8, 24.4, 1.5) || inCircle(tx, ty, 16.8, 16, 8.4)
}

// buildTrayIconPNG 生成 32x32 托盘图标：蓝底圆角砖 + 白色 180 度造型，16x 超采样抗锯齿。
func buildTrayIconPNG() []byte {
	const size = 32
	const designGrid = 32.0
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
			img.SetNRGBA(px, py, color.NRGBA{
				R: mix(brand[0]), G: mix(brand[1]), B: mix(brand[2]),
				A: uint8(math.Round(aOut * 255)),
			})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}
```

**import 变更：删 `"image/draw"`，其余不动。** `draw.Draw` 只在旧函数里用到，一换就是零引用。`image`、`image/color`、`image/png`、`bytes`、`math` 在包内其它位置仍有使用。

这段代码已与 `out/final_180/tray-32.png` 逐字节比对：564 字节完全相同，1024 个像素点零差异。

## 六、exe 图标

`build.ps1` 目前不嵌入图标。需要时：

```powershell
go install github.com/tc-hib/go-winres@latest
go-winres simply --icon design\icon\out\final_180\cmdc-proxy.ico
```

尚未实施。

## 七、验证记录

| 检查项 | 结果 |
| --- | --- |
| `go build ./...` / `go vet ./...` | 通过 |
| SVG 实际渲染 | Chrome 无头模式真实渲染，transform 旋转 180° 正确 |
| ICO Windows 载入 | `System.Drawing.Icon` 载入成功，16～128 共 8 档可提取 |
| ICO 结构 | 9 条目，reserved=0 type=1，偏移连续 |
| 32px 位图 | 左侧圆形区 (9,16) R=255，右侧方头区 (23,16) R=255，符合旋转后布局 |
| 圆角透明 | 角落 A=0 |
| 托盘代码像素一致 | 564 字节相同，1024 点零差异 |
| 旋转映射 | 原始左(9,16)→旋转后(23,16)，原始右(22,16)→旋转后(10,16) |
| 框选格确认 | rotate-fine.png 第 3 行第 1 列 = 180°，24 格逐像素比对全零差异 |

## 八、已知限制

- 这一版**不读作字母 C**，见第三节。
- `System.Drawing.Icon` 提取 256 尺寸返回 128，是 .NET 旧版不支持 PNG 压缩 ICO 条目的已知行为，Windows 资源管理器本身能读 256 档。
- 尚未做 exe 图标嵌入，见第六节。

## 九、已接入（2026-12-01）

三处已全部接入，均使用定稿 `final_180` 的像素：

| 位置 | 实现 | 文件 |
| --- | --- | --- |
| exe 文件图标 | `windres` 编译 ICO 为 `.syso`，Go 自动链接 | `rsrc_windows_amd64.syso` |
| 系统托盘 | `go:embed` 嵌入 `icon-32.png` | `internal/app/icon.go`、`gui.go` |
| 窗口与任务栏按钮 | `Window.SetIcon` 传 `icon-256.png` | `gui.go` |

接入时做了三件事：

1. **不再运行期重绘。** 原先的 `buildTrayIconPNG()` 已删除，改为嵌入定稿 PNG，避免设计与代码各画一份而漂移。
2. **资产进包。** `internal/app/assets/icon-32.png` 与 `icon-256.png` 由 `icon.go` 通过 `go:embed` 嵌入，构建不依赖 `design/` 目录。
3. **尺寸惰性校验。** `icon.go` 的 `init` 校验两张图的实际尺寸，资源被误替换时启动即报错，而不是静默显示空白图标。

`build.ps1` 现在会在编译前自动调用 `windres` 生成 `.syso`，缺少 `windres` 时明确报错而非静默产出无图标 exe。

### 验证结果

| 检查项 | 结果 |
| --- | --- |
| 两个 exe 的图标资源 | `ExtractAssociatedIcon` 提取成功，左中 RGB=(37,99,235)、中心 RGB=(255,255,255) |
| 运行中窗口 `WM_GETICON` | ICON_BIG 32x32、ICON_SMALL 16x16、ICON_SMALL2 16x16，像素均正确 |
| 系统托盘实际显示 | 用户截图确认，托盘显示蓝色圆角砖 + 白色 180° 造型 |
| `go test ./...` | 8 个包全部通过 |
| `icon_test.go` | 尺寸校验正负用例均通过 |

## 十、待定

- 是否加运行态配色（用界面 `t.Accent` 橙色区分运行/停止）
