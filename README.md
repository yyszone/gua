针对您的代码库 `github.com/yyszone/gua`，我为您重新整理并编写了一份最为完整、专业的 `README.md`。这份文档涵盖了从底层协议原理到高层业务调用的所有功能。

---

# Gua (Go Mobile UIAutomator)

`Gua` 是一个基于纯 Go 语言实现的 Android UI 自动化库。它参考了 Python `uiautomator2` 的连接架构，通过纯 Go ADB 客户端与设备通信，默认尝试动态本地端口转发；转发不可用时自动回退到 ADB 隧道模式，避免依赖固定端口并降低端口冲突。

## ✨ 功能特性

- **🚀 零依赖部署**：通过 `go:embed` 将 `u2.jar` 和 `APK` 内置于二进制文件中，一键运行，自动安装。
- **🔗 底层 ADB 协议**：纯 Go 实现的 ADB 客户端，支持设备发现、隧道建立、文件同步 (Sync Push)。
- **🎯 强大的选择器**：
    - **Selector**: 支持 Text, ID, Class, Description 等正则/精确匹配。
    - **XPath**: 支持标准 XPath 1.0 语法，轻松处理复杂层级。
    - **OCR**: 集成 Tesseract OCR，支持图像文字识别与坐标定位。
    - **图像模板找图**：基于 SAD 相似度匹配，支持透明 PNG、多模板优先级、同屏多目标查找和模板缓存，无需 OCR。
- **🖱️ 深度交互**：支持点击、长按、双击、多点滑动、拖拽、快速操作 (FastClick)。
- **⌨️ 输入法集成**：内置 AdbKeyboard，完美支持中文输入和特殊动作 (Done/Search)。
- **🛡️ 智能监控**：Watcher 机制自动拦截系统权限弹窗、广告、升级提示。
- **📱 完善的系统控制**：截图、剪贴板、App 管理、Shell 命令、屏幕旋转、电池信息等。

---

## 📦 安装

```bash
go get github.com/yyszone/gua
```

---

## 📖 完整使用指南

### 1. 建立连接
```go
import "github.com/yyszone/gua/libs"

// 连接设备并自动初始化服务（推送 jar/apk、启动服务）
d, err := libs.NewDevice("emulator-5554")
if err != nil {
    log.Fatal(err)
}
defer d.Close()

// 如果服务已在运行，可跳过初始化步骤
// d := libs.NewDeviceWithoutStart("emulator-5554")
```

### 2. UI 元素定位

#### A. 链式选择器 (Selector)
```go
// 通过 Text 查找
d.ByText("设置").Click()

// 多条件组合 (使用 libs.P 别名简化)
d.By(libs.P{"resourceId": "com.android.systemui:id/back", "clickable": true}).Click()

// 模糊匹配
d.ByTextContains("登录").Wait(true, 10.0)

// 查找子元素
parent := d.ByClassName("android.widget.ListView")
child, _ := parent.Child(libs.P{"text": "存储"})
```

#### B. XPath 定位
```go
// 查找 text 为“支付宝”的节点
el, _ := d.FindByXPath(`//node[@text="支付宝"]`)

// 组合逻辑查找
els, _ := d.FindAllByXPath(`//node[contains(@resource-id, "icon") and @clickable="true"]`)
```

#### C. OCR 文字识别定位
```go
// 识别屏幕上的文字并获取坐标
res, _ := d.OCR(libs.OCROptions{Lang: "chi_sim", BinarizeNum: 210})
for _, r := range res.Regions {
    if r.Text == "开始游戏" {
        d.Click(int(r.CenterX), int(r.CenterY))
    }
}
```

#### D. 图像模板找图（Image Matching）

Gua 内置图像模板匹配功能，可以直接在设备截图中查找按钮、图标、图片或其他视觉元素。它不依赖 Tesseract OCR，适合文字识别不稳定、控件没有可用 `resourceId`，或者需要按图标定位的场景。

**1）准备模板图片**

默认模板目录是程序当前工作目录下的 `find_pic`，支持 PNG、JPG、JPEG 和 GIF（GIF 使用解码后的首帧）。文件名按前缀匹配，同一个前缀可以放多张不同分辨率或状态的模板变体。

```text
find_pic/
├── login.png
├── confirm.jpg
└── 应用宝/
    └── 应用宝_领积分.png
```

当模板名称包含下划线，且 `find_pic` 下存在以下划线前半部分命名的子目录时，Gua 会优先在该子目录中查找。例如 `应用宝_领积分` 会优先查找 `find_pic/应用宝/` 中以 `应用宝_领积分` 开头的图片文件。

建议模板图片从目标设备的实际截图中裁剪，尽量保持相同分辨率、缩放比例、主题和显示状态。不同分辨率可以为同一个前缀准备多张模板变体。

**2）查找单个模板**

```go
// 查找 login.png，阈值 0.85，返回像素坐标。
// 最后一个参数 1 表示只截屏匹配一次。
x, y, index := d.FindImage("login", 0.85, false, 1)
if index != -1 {
    fmt.Printf("找到 login，中心坐标：(%.0f, %.0f)\n", x, y)
    _ = d.Click(x, y)
}
```

**3）按优先级查找多个模板**

```go
images := []string{"login", "confirm", "close"}

// 按 images 的顺序确定优先级。
// 如果 login 和 confirm 都命中，优先返回 login。
x, y, index := d.FindImage(images, 0.85, false, 1)
if index >= 0 {
    fmt.Printf("命中模板：%s，坐标：(%.0f, %.0f)\n", images[index], x, y)
    _ = d.Click(x, y)
}
```

`FindImage` 参数说明：

- `targetNames`：模板名称字符串，或按优先级排列的 `[]string`。
- `threshold`：相似度阈值，范围为 `0.0~1.0`，例如 `0.90`。
- `usePerc`：`false` 返回像素坐标；`true` 返回屏幕宽高比例坐标（0~1）。
- `maxRetry`：可选重试次数；不传或传入非正数时默认重试 30 次。

返回值是匹配区域中心点的 `x`、`y` 和命中模板在 `targetNames` 中的索引。未找到时返回 `(-1, -1, -1)`。

**4）查找同一模板的所有位置**

例如一个页面上有多个相同图标，可以一次性找出全部位置：

```go
// usePerc=true，返回 0~1 的比例坐标。
// maxResults=0 表示不限制结果数量。
points, err := d.FindImageMulti("应用宝_领积分", 0.93, true, 0)
if err != nil {
    log.Printf("找图失败：%v", err)
    return
}

for _, p := range points {
    fmt.Printf("找到坐标：x=%.4f, y=%.4f, score=%.3f\n", p.X, p.Y, p.Score)
    // Device.Click 支持比例坐标，可以直接传入。
    _ = d.Click(p.X, p.Y)
    time.Sleep(100 * time.Millisecond)
}
```

`FindImageMulti` 参数说明：

- `targetName`：模板文件名前缀；同名前缀的图片变体都会参与匹配。
- `threshold`：相似度阈值，范围为 `0.0~1.0`。
- `usePerc`：是否返回屏幕比例坐标。
- `maxResults`：最多返回多少个结果，`<=0` 表示不限制。
- `maxRetry`：可选重试次数；不传或传入非正数时默认重试 1 次。

返回的 `libs.MatchPoint` 包含 `X`、`Y` 和 `Score`。结果按屏幕从上到下、从左到右排列；不同模板变体命中的同一位置会进行去重。没有找到匹配时返回空切片和 `nil`；模板目录、图片解码或截图发生错误时会返回错误。

**5）修改模板目录和管理缓存**

默认使用当前工作目录下的 `find_pic`。也可以在程序启动时自定义目录：

```go
// 相对路径以程序当前工作目录为基准；也可以传入绝对路径。
if err := libs.SetImageTemplateDir("./assets/my_templates"); err != nil {
    log.Fatal(err)
}

fmt.Println("当前模板目录：", libs.GetImageTemplateDir())
```

模板图片缓存会根据文件大小和修改时间自动刷新。目录文件列表缓存时间为 30 秒；新增或删除模板后，如果希望立即刷新，可以调用：

```go
libs.ClearImageTemplateCache()
```

### 3. UI 操作交互

#### 点击与手势
```go
d.Click(500, 500)                 // 坐标点击
d.LongClick(500, 500, 2.0)        // 长按坐标 2 秒
d.Swipe(100, 500, 100, 100, 50)   // 坐标滑动
d.Drag(100, 100, 500, 500, 0.5)   // 拖拽

// Fast 系列：不等待 UI 稳定，速度提升 10 倍（通过 shell 直接发送）
d.FastClick(500, 500)
d.FastSwipe(100, 500, 100, 100, 200)
```

#### 元素级操作
```go
obj := d.ByText("登录")
obj.SetText("myusername")         // 输入文本
obj.ClearText()                   // 清空文本
obj.ScrollToEnd(true, 10, 50)     // 滚动到底部
```

### 4. 输入法与中文输入
```go
im := libs.NewInputMethod(d)
im.SendKeys("你好 Gua 自动化")      // 自动切换 AdbKeyboard 输入中文
im.SendAction("search")           // 模拟键盘点击“搜索”
```

### 5. App 进程管理
```go
d.AppStart("com.tencent.mm", "", true) // 启动微信，stop=true 表示先强杀
d.AppStop("com.tencent.mm")            // 停止应用
d.AppClear("com.tencent.mm")           // 清除数据
current, _ := d.AppCurrent()            // 获取当前包名和 Activity
```

### 6. 弹窗自动监控 (Watcher)
```go
w := libs.NewWatchContext(d, true) // 启用内置的“允许”、“确定”等规则
w.WhenText("不再提醒").Click()      // 自定义规则
w.Start()                          // 异步后台监控
// ... 执行复杂逻辑
w.Stop()
```

### 7. 系统与文件操作
```go
// 截图并保存
img, _ := d.Screenshot()
os.WriteFile("shot.jpg", img, 0644)

// 剪贴板
d.SetClipboard("Gua-Auth")
text, _ := d.GetClipboard()

// 文件推送 (ADB Sync 协议)
d.Push("local.txt", "/sdcard/remote.txt")

// 执行 ADB Shell 命令
res, _ := d.Shell("getprop", "ro.product.model")
fmt.Println(res.Output)
```

---

## 🏗️ 架构参考

### ADB 连接与隧道回退
设备连接代码位于 `adb/`。`NewDevice` 会优先尝试动态分配本地端口并建立 ADB 转发；转发失败时自动回退到 `CreateTunnel`，通过 ADB 协议握手和 `host:transport` 建立设备隧道。
- **优点**：不依赖固定本地端口；转发不可用时仍可使用隧道方式连接设备。

### UIAutomator2 服务
通过 `assets/` 下的 `u2.jar` 和 APK，在 Android 端开启一个基于 Jetty 的 HTTP 服务，监听 9008 端口。Go 端的所有 UI 操作最终都会转化为 JSON-RPC 2.0 请求发送给设备。

---

## 📂 目录结构说明

- `adb/`: 基础 ADB 协议实现（连接、读取状态、文件同步、隧道构建）。
- `libs/`: 核心业务逻辑（设备类、元素类、XPath 引擎、OCR、图像模板匹配、输入法、监控器）。
- `services/`: 服务部署逻辑（检查环境、安装 jar 和 apk）。
- `assets/`: 静态资源文件（由 `go:embed` 引入）。
- `cmd/`: 演示 Demo 样例。

---

## ⚠️ 依赖须知

1. **环境**: 需要 Android 5.0+ 设备。
2. **OCR**: 使用 OCR 功能需在本地安装 [Tesseract-OCR](https://github.com/tesseract-ocr/tesseract) 并配置到 PATH。
3. **ADB**: 宿主机需运行 `adb server`（默认 5037 端口）。

# Gouia 多目标图像匹配性能测试

本文介绍如何使用 `test_findimage.sh` 对 Gua 图像匹配算法进行性能测试，支持指定 Android 设备、模板目录和多个匹配目标，并统计多模板并发搜索的耗时、成功率及 CPU、内存资源占用。

测试使用同一张设备截图进行重复匹配，避免重复截图和图片解码对算法性能测试造成干扰。

## 1. 测试环境

测试前需要准备：

- Go 开发环境
- ADB 工具
- 已连接且可以正常截图的 Android 设备
- 待测试的图像模板目录

确认设备连接：

```bash
adb devices
```

## 2. 基本用法

在 Gua 项目根目录执行：

```bash
./test_findimage.sh \
  --device 设备IP:端口 \
  --template-dir "模板根目录" \
  --target "目标名称1" \
  --target "目标名称2" \
  --count 0 \
  --duration 30s
```

例如，同时测试应用宝的去下载、提现和去观看三个目标：

```bash
./test_findimage.sh \
  --device 192.168.31.173:5555 \
  --template-dir "/home/yys/gouia/find_pic" \
  --target "应用宝_去下载" \
  --target "应用宝_提现" \
  --target "应用宝_去观看" \
  --count 0 \
  --duration 30s
```

其中：

- `--template-dir` 指定模板根目录。
- `--target` 指定需要测试的目标，可以重复指定多个。
- 每个目标会按照 Gua 正式的模板加载逻辑查找对应模板。
- 多个目标的所有候选模板共同参与一轮完整搜索。

## 3. 测试参数

| 参数 | 说明 |
|---|---|
| `--device` | 指定 Android 设备地址 |
| `--template-dir` | 指定图像模板根目录 |
| `--target` | 指定匹配目标名称，可以重复指定多个 |
| `--count` | 指定测试次数，设置为 `0` 时按持续时间测试 |
| `--duration` | 指定性能测试持续时间，例如 `30s` |

### 测试参数示例

只测试一个目标：

```bash
./test_findimage.sh \
  --device 192.168.31.173:5555 \
  --template-dir "/home/yys/gouia/find_pic" \
  --target "应用宝_提现" \
  --count 0 \
  --duration 30s
```

同时测试多个目标：

```bash
./test_findimage.sh \
  --device 192.168.31.173:5555 \
  --template-dir "/home/yys/gouia/find_pic" \
  --target "应用宝_去下载" \
  --target "应用宝_提现" \
  --target "应用宝_去观看" \
  --count 0 \
  --duration 30s
```

## 4. 测试原理

性能测试使用一次 ADB 截图作为固定测试输入，后续重复使用该截图执行图像匹配。

测试流程：

1. 通过 ADB 获取 Android 设备截图。
2. 将截图解码为图像帧，后续测试复用同一帧。
3. 使用 Gua 正式模板加载逻辑加载各目标对应的模板。
4. 将所有候选模板作为匹配任务。
5. 使用并发工作机制执行模板匹配。
6. 等待本轮所有模板匹配完成。
7. 从有效匹配结果中选出最高相似度结果。
8. 重复执行完整搜索，直到达到测试次数或持续时间。

**完整搜索轮数的定义：**

一次完整搜索需要完成所有目标下的全部候选模板匹配，而不是将单个模板匹配算作一轮。

例如：

- 去下载：4 个模板
- 提现：13 个模板
- 去观看：3 个模板

总计 20 个候选模板。

完成这 20 个模板的匹配并选出最高分结果，才算完成一轮完整搜索。

截图获取和首次图片解码不计入重复匹配的算法耗时。

## 5. 测试结果

测试完成后会输出以下信息：

### 整体搜索统计

- 目标数量
- 候选模板数量
- 并发工作数
- 匹配阈值
- 完整搜索轮数
- 候选模板任务数
- 命中轮数
- 未命中轮数
- 完整搜索成功率
- 总测试时间
- 累计搜索耗时
- 平均每轮搜索耗时
- 每秒完整搜索轮数
- 最高匹配分数

### 模板匹配统计

每个模板分别统计：

- 调用次数
- 成功次数
- 失败次数
- 成功率
- 平均耗时
- 最小耗时
- 最大耗时
- 平均匹配分数
- 最高匹配分数
- 最佳匹配坐标

### 系统资源统计

- CPU 峰值占用率
- RSS 峰值内存
- Go Heap 峰值内存
- 资源采样次数

测试完成后还会生成 CSV 文件，用于后续数据分析和新旧版本对比。

## 6. 新旧算法性能对比

为了保证测试结果具有可比性，建议：

1. 使用相同的 Android 设备。
2. 使用相同的设备截图内容。
3. 使用相同的模板根目录。
4. 使用相同的目标名称和候选模板。
5. 使用相同的匹配阈值。
6. 使用相同的测试持续时间。
7. 尽量保持相同的 CPU 负载和系统环境。
8. 每个版本重复测试多次，使用平均结果进行比较。

重点关注以下指标：

| 指标 | 对比目的 |
|---|---|
| 完整搜索轮数 | 判断测试期间完成的搜索数量 |
| 平均每轮搜索耗时 | 判断多目标整体搜索效率 |
| 每秒完整搜索轮数 | 判断整体吞吐量 |
| 模板匹配耗时 | 分析不同模板的性能差异 |
| 完整搜索成功率 | 确认匹配结果是否正常 |
| CPU 峰值 | 判断并发计算资源开销 |
| RSS / Go Heap | 判断内存占用变化 |

**注意：** 单个模板的匹配耗时不能直接相加作为完整搜索耗时，因为多个模板可能并发执行。比较整体性能时，应优先使用平均每轮搜索耗时和每秒完整搜索轮数。

## 7. Go 测试注意事项

性能测试 `TestImageMatchPerformance` 需要提供截图环境变量 `GOUIA_TEST_SCREENSHOT`。

因此，直接执行：

```bash
go test ./libs
```

如果没有设置该环境变量，可能出现：

```text
缺少 GOUIA_TEST_SCREENSHOT
```

这不代表图像匹配代码编译失败，而是性能测试缺少必要的截图输入。

只检查测试代码是否能够编译，可以执行：

```bash
go test ./libs -run '^$'
```

检查整个项目能否正常构建：

```bash
go build ./...
```

**建议使用 `test_findimage.sh` 作为日常图像匹配性能测试入口**，由脚本负责设备截图、测试环境变量和测试参数准备。

## 📜 许可证

本项目采用 **MIT** 许可证开源。
