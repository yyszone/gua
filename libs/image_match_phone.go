package libs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yyszone/gua/assets"
)

const (
	androidVisionRemoteBase = "/data/local/tmp/gouia_vision"
	androidVisionRemotePort = 18777

	androidVisionConnectTimeout = 3 * time.Second
	androidVisionRequestTimeout = 90 * time.Second
	androidVisionStartupTimeout = 30 * time.Second
	androidVisionStartupPoll    = 300 * time.Millisecond
	androidVisionADBTimeout     = 3 * time.Minute
)

type androidVisionDeviceState struct {
	// mu 保护服务初始化、模板同步、转发端口和 ready 状态。
	mu sync.Mutex
	// requestMu 保证同一台手机的服务生命周期和 TCP 请求严格串行。
	requestMu sync.Mutex

	conn   net.Conn
	reader *bufio.Reader

	localPort   int
	checkedDate string
	forwarded   bool
	ready       bool
}

var (
	androidVisionStatesMu sync.Mutex
	androidVisionStates   = make(map[string]*androidVisionDeviceState)
)

func imageMatchAndroidEnabled() bool {
	return CurrentImageEngine() == ImageEngineAndroid
}

func androidVisionDeviceKey(d *Device) string {
	if d == nil {
		return ""
	}
	if d.serial != "" {
		return d.serial
	}
	return d.addr
}

func androidVisionGetState(d *Device) (*androidVisionDeviceState, error) {
	if d == nil {
		return nil, errors.New("device is nil")
	}
	key := androidVisionDeviceKey(d)
	if key == "" {
		return nil, errors.New("Android Vision: device serial is empty")
	}

	androidVisionStatesMu.Lock()
	state := androidVisionStates[key]
	if state == nil {
		state = &androidVisionDeviceState{}
		androidVisionStates[key] = state
	}
	androidVisionStatesMu.Unlock()
	return state, nil
}

func (d *Device) findImageAndroid(names []string, threshold float64, usePerc bool, retries int) (float64, float64, int, string, float64, error) {
	payload := map[string]interface{}{
		"action": "find", "mode": "single", "names": names,
		"threshold": threshold, "retries": retries,
	}
	var result struct {
		OK        bool    `json:"ok"`
		Error     string  `json:"error"`
		Found     bool    `json:"found"`
		X         int     `json:"x"`
		Y         int     `json:"y"`
		NameIndex int     `json:"name_idx"`
		Name      string  `json:"name"`
		Path      string  `json:"path"`
		Score     float64 `json:"score"`
		Width     int     `json:"width"`
		Height    int     `json:"height"`
		CaptureMS int64   `json:"capture_ms"`
		MatchMS   int64   `json:"match_ms"`
		TotalMS   int64   `json:"total_ms"`
	}
	if err := d.androidVisionRequest(payload, &result); err != nil {
		return -1, -1, -1, "", 0, err
	}
	if !result.OK {
		if result.Error != "" {
			return -1, -1, -1, "", 0, errors.New(result.Error)
		}
		return -1, -1, -1, "", 0, errors.New("手机端识图返回 ok=false")
	}
	if !result.Found {
		return -1, -1, -1, "", 0, nil
	}

	x, y := float64(result.X), float64(result.Y)
	if usePerc && result.Width > 0 && result.Height > 0 {
		x /= float64(result.Width)
		y /= float64(result.Height)
	}
	return x, y, result.NameIndex, result.Path, result.Score, nil
}

func (d *Device) findImageMultiAndroid(name string, threshold float64, usePerc bool, maxResults, retries int) ([]MatchPoint, error) {
	payload := map[string]interface{}{
		"action": "find", "mode": "multi", "names": []string{name},
		"threshold": threshold, "max_results": maxResults, "retries": retries,
	}
	var result struct {
		OK     bool   `json:"ok"`
		Error  string `json:"error"`
		Found  bool   `json:"found"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
		Points []struct {
			X     float64 `json:"x"`
			Y     float64 `json:"y"`
			Score float64 `json:"score"`
		} `json:"points"`
	}
	if err := d.androidVisionRequest(payload, &result); err != nil {
		return nil, err
	}
	if !result.OK {
		if result.Error != "" {
			return nil, errors.New(result.Error)
		}
		return nil, errors.New("手机端多目标识图返回失败")
	}

	points := make([]MatchPoint, 0, len(result.Points))
	for _, p := range result.Points {
		if usePerc && result.Width > 0 && result.Height > 0 {
			p.X /= float64(result.Width)
			p.Y /= float64(result.Height)
		}
		points = append(points, MatchPoint{X: p.X, Y: p.Y, Score: p.Score})
	}
	return points, nil
}

// androidVisionRequest 使用每台手机独立的持久 TCP 连接。
// 传输失败时先重建连接；只有确认服务需要恢复时才重新执行幂等启动脚本。
func (d *Device) androidVisionRequest(payload, out interface{}) error {
	state, err := androidVisionGetState(d)
	if err != nil {
		return err
	}
	state.requestMu.Lock()
	defer state.requestMu.Unlock()

	if _, err := d.ensureAndroidVision(); err != nil {
		return fmt.Errorf("Android Vision 初始化失败，设备=%s: %w", d.serial, err)
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if state.conn == nil {
			if err := d.androidVisionDial(state); err != nil {
				lastErr = err
				continue
			}
		}
		if err := state.conn.SetDeadline(time.Now().Add(androidVisionRequestTimeout)); err != nil {
			lastErr = fmt.Errorf("设置 Vision TCP deadline 失败: %w", err)
			d.androidVisionCloseConn(state)
			continue
		}
		if err := json.NewEncoder(state.conn).Encode(payload); err != nil {
			lastErr = fmt.Errorf("发送 Vision 请求失败: %w", err)
			d.androidVisionCloseConn(state)
			continue
		}
		line, err := state.reader.ReadBytes('\n')
		if err != nil {
			lastErr = fmt.Errorf("读取 Vision 响应失败: %w", err)
			d.androidVisionCloseConn(state)
			continue
		}
		if len(bytes.TrimSpace(line)) == 0 {
			lastErr = errors.New("手机 Vision 返回空响应")
			d.androidVisionCloseConn(state)
			continue
		}
		if err := json.Unmarshal(line, out); err != nil {
			lastErr = fmt.Errorf("解析手机识图 JSON 失败: %w; response=%s", err, strings.TrimSpace(string(line)))
			d.androidVisionCloseConn(state)
			return lastErr
		}
		_ = state.conn.SetDeadline(time.Time{})
		return nil
	}

	// 连接连续失败后，尝试通过幂等启动脚本恢复服务。
	// 启动脚本发现旧进程仍在时只复用，不会杀掉它。
	state.mu.Lock()
	state.ready = false
	state.mu.Unlock()
	if _, err := d.ensureAndroidVision(); err != nil {
		if lastErr != nil {
			return fmt.Errorf("Vision 请求失败: %v；服务恢复失败: %w", lastErr, err)
		}
		return err
	}
	if err := d.androidVisionDial(state); err != nil {
		return fmt.Errorf("Vision 请求失败: %v；重新连接失败: %w", lastErr, err)
	}
	if err := state.conn.SetDeadline(time.Now().Add(androidVisionRequestTimeout)); err != nil {
		d.androidVisionCloseConn(state)
		return fmt.Errorf("恢复连接设置 deadline 失败: %w", err)
	}
	if err := json.NewEncoder(state.conn).Encode(payload); err != nil {
		d.androidVisionCloseConn(state)
		return fmt.Errorf("恢复连接发送请求失败: %w", err)
	}
	line, err := state.reader.ReadBytes('\n')
	if err != nil {
		d.androidVisionCloseConn(state)
		return fmt.Errorf("恢复连接读取响应失败: %w", err)
	}
	if err := json.Unmarshal(line, out); err != nil {
		d.androidVisionCloseConn(state)
		return fmt.Errorf("恢复连接解析响应失败: %w; response=%s", err, strings.TrimSpace(string(line)))
	}
	_ = state.conn.SetDeadline(time.Time{})
	return nil
}

func (d *Device) androidVisionDial(state *androidVisionDeviceState) error {
	if state.localPort <= 0 {
		return errors.New("Android Vision 本地转发端口无效")
	}
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(state.localPort))
	conn, err := net.DialTimeout("tcp", address, androidVisionConnectTimeout)
	if err != nil {
		return fmt.Errorf("连接手机识图服务失败（127.0.0.1:%d）: %w", state.localPort, err)
	}
	state.conn = conn
	state.reader = bufio.NewReaderSize(conn, 64*1024)
	return nil
}

func (d *Device) androidVisionCloseConn(state *androidVisionDeviceState) {
	if state == nil {
		return
	}
	if state.conn != nil {
		_ = state.conn.Close()
	}
	state.conn = nil
	state.reader = nil
}

// markAndroidVisionNotReady 只标记失效；实际恢复由持有 requestMu 的请求执行。
func (d *Device) markAndroidVisionNotReady() {
	state, err := androidVisionGetState(d)
	if err != nil {
		return
	}
	state.mu.Lock()
	state.ready = false
	state.mu.Unlock()
}

func androidVisionFindPIDsScript() string {
	return `
for p in $(pidof app_process 2>/dev/null); do
    cmd=$(tr '\000' ' ' < /proc/$p/cmdline 2>/dev/null)
    case "$cmd" in
        *com.yyszone.gouiavision.cli.VisionMain*) echo "$p" ;;
    esac
done
`
}

// 仅在明确需要更新 JAR/模板时调用；普通健康检查和连接失败不调用 stop。
func androidVisionStopCommand() string {
	return `
BASE='` + androidVisionRemoteBase + `'
for p in $(pidof app_process 2>/dev/null); do
    cmd=$(tr '\000' ' ' < /proc/$p/cmdline 2>/dev/null)
    case "$cmd" in
        *com.yyszone.gouiavision.cli.VisionMain*) kill "$p" 2>/dev/null || true ;;
    esac
done
i=0
while [ "$i" -lt 30 ]; do
    found=0
    for p in $(pidof app_process 2>/dev/null); do
        cmd=$(tr '\000' ' ' < /proc/$p/cmdline 2>/dev/null)
        case "$cmd" in *com.yyszone.gouiavision.cli.VisionMain*) found=1 ;; esac
    done
    [ "$found" -eq 0 ] && break
    sleep 0.1
    i=$((i + 1))
done
for p in $(pidof app_process 2>/dev/null); do
    cmd=$(tr '\000' ' ' < /proc/$p/cmdline 2>/dev/null)
    case "$cmd" in *com.yyszone.gouiavision.cli.VisionMain*) kill -9 "$p" 2>/dev/null || true ;; esac
done
rm -f "$BASE/server.pid"
`
}

// 启动脚本是幂等的：进程存在就复用，绝不先杀掉再启动。
func androidVisionStartCommand() string {
	return `
BASE='` + androidVisionRemoteBase + `'
JAR="$BASE/GouiaVision.jar"
TEMPLATES="$BASE/find_pic"
PIDFILE="$BASE/server.pid"
LOGFILE="$BASE/server.log"
find_vision_pids() {
    for p in $(pidof app_process 2>/dev/null); do
        cmd=$(tr '\000' ' ' < /proc/$p/cmdline 2>/dev/null)
        case "$cmd" in *com.yyszone.gouiavision.cli.VisionMain*) echo "$p" ;; esac
    done
}
mkdir -p "$BASE" || exit 1
if [ ! -s "$JAR" ]; then echo "Vision JAR missing: $JAR"; exit 2; fi
if [ ! -d "$TEMPLATES" ]; then echo "templates missing: $TEMPLATES"; exit 3; fi
pids=$(find_vision_pids)
if [ -n "$pids" ]; then
    pid=$(echo "$pids" | head -n 1)
    echo "$pid" > "$PIDFILE"
    echo "VisionMain already running, pid=$pid"
    exit 0
fi
rm -f "$PIDFILE"
: > "$LOGFILE"
CLASSPATH="$JAR" app_process /system/bin \
    com.yyszone.gouiavision.cli.VisionMain \
    --server --templates "$TEMPLATES" --port 18777 \
    </dev/null >>"$LOGFILE" 2>&1 &
i=0
while [ "$i" -lt 60 ]; do
    pids=$(find_vision_pids)
    if [ -n "$pids" ]; then
        pid=$(echo "$pids" | head -n 1)
        echo "$pid" > "$PIDFILE"
        echo "VisionMain started, pid=$pid"
        exit 0
    fi
    sleep 0.25
    i=$((i + 1))
done
echo "VisionMain process did not start"
echo "========== server.log =========="
cat "$LOGFILE" 2>/dev/null
exit 4
`
}

func (d *Device) ensureAndroidVision() (*androidVisionDeviceState, error) {
	state, err := androidVisionGetState(d)
	if err != nil {
		return nil, err
	}
	state.mu.Lock()
	defer state.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), androidVisionADBTimeout)
	defer cancel()

	today := time.Now().Format("2006-01-02")
	if state.checkedDate != today {
		remoteDate, dateErr := d.androidADB(ctx, "shell", "cat", androidVisionRemoteBase+"/.sync-date")
		if dateErr != nil || strings.TrimSpace(remoteDate) != today {
			// 同步前关闭旧 TCP，避免模板/JAR 更新后继续使用旧服务连接。
			d.androidVisionCloseConn(state)
			if err := d.androidVisionSync(ctx); err != nil {
				return nil, fmt.Errorf("同步 Android Vision 文件失败: %w", err)
			}
			state.ready = false
		}
		state.checkedDate = today
	}

	if !state.forwarded {
		output, err := d.androidADB(ctx, "forward", "tcp:0", "tcp:"+strconv.Itoa(androidVisionRemotePort))
		if err != nil {
			return nil, fmt.Errorf("动态分配 ADB 端口失败: %w", err)
		}
		port, err := strconv.Atoi(strings.TrimSpace(output))
		if err != nil || port <= 0 || port > 65535 {
			return nil, fmt.Errorf("无法解析 ADB 动态端口，ADB 返回=%q", output)
		}
		state.localPort = port
		state.forwarded = true
		log.Printf("[GouiaVision] device=%s dynamic_port=%d", d.serial, port)
	}

	if state.ready {
		return state, nil
	}

	// 不再 stop：启动脚本会先检查现有 VisionMain，存在则直接复用。
	output, err := d.androidADB(ctx, "shell", androidVisionStartCommand())
	if err != nil {
		return nil, fmt.Errorf("启动/复用手机识图服务失败: %w; output=%s", err, strings.TrimSpace(output))
	}
	log.Printf("[GouiaVision] device=%s process=%s", d.serial, strings.TrimSpace(output))

	// 只在首次启动或明确失效恢复时等待就绪；不做每 30 秒的主动健康探测。
	deadline := time.Now().Add(androidVisionStartupTimeout)
	var lastHealthErr error
	for time.Now().Before(deadline) {
		if err := androidVisionHealthErr(state.localPort); err == nil {
			state.ready = true
			return state, nil
		} else {
			lastHealthErr = err
		}
		time.Sleep(androidVisionStartupPoll)
	}

	// 保留手机端日志并返回真正的最后一次探测错误，不杀进程、不循环重启。
	logOutput, logErr := d.androidADB(ctx, "shell", "tail", "-n", "80", androidVisionRemoteBase+"/server.log")
	if logErr != nil {
		logOutput = "读取 server.log 失败: " + logErr.Error()
	}
	return nil, fmt.Errorf(
		"Android Vision 尚未就绪，设备=%s，转发端口=%d，最后探测错误=%v；手机日志：\n%s",
		d.serial, state.localPort, lastHealthErr, strings.TrimSpace(logOutput),
	)
}

func (d *Device) androidVisionSync(ctx context.Context) error {
	if len(assets.GouiaVisionJar) == 0 {
		return errors.New("GouiaVision.jar 未嵌入 Gua；请先构建 JAR 并复制到 assets/GouiaVision.jar")
	}
	localDir := GetImageTemplateDir()
	info, err := os.Stat(localDir)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("本地模板目录不可用: %s", localDir)
	}

	if err := d.androidADBOK(ctx, "shell", "mkdir", "-p", androidVisionRemoteBase+"/.sync"); err != nil {
		return fmt.Errorf("创建手机同步目录失败: %w", err)
	}

	jar, err := os.CreateTemp("", "GouiaVision-*.jar")
	if err != nil {
		return err
	}
	jarPath := jar.Name()
	defer os.Remove(jarPath)
	if _, err := jar.Write(assets.GouiaVisionJar); err != nil {
		_ = jar.Close()
		return fmt.Errorf("写入临时 JAR 失败: %w", err)
	}
	if err := jar.Close(); err != nil {
		return fmt.Errorf("关闭临时 JAR 失败: %w", err)
	}
	if err := d.androidADBOK(ctx, "push", jarPath, androidVisionRemoteBase+"/GouiaVision.jar.new"); err != nil {
		return fmt.Errorf("推送 GouiaVision.jar 失败: %w", err)
	}
	if err := d.androidADBOK(ctx, "shell", "mv", androidVisionRemoteBase+"/GouiaVision.jar.new", androidVisionRemoteBase+"/GouiaVision.jar"); err != nil {
		return fmt.Errorf("替换手机端 JAR 失败: %w", err)
	}

	if err := d.androidADBOK(ctx, "shell", "rm", "-rf", androidVisionRemoteBase+"/.sync/find_pic"); err != nil {
		return err
	}
	if err := d.androidADBOK(ctx, "push", localDir, androidVisionRemoteBase+"/.sync/"); err != nil {
		return fmt.Errorf("同步模板目录失败: %w", err)
	}
	if err := d.androidADBOK(ctx, "shell", "rm", "-rf", androidVisionRemoteBase+"/find_pic.old"); err != nil {
		return err
	}
	// 原子切换模板目录；旧目录不存在时 mv 失败不影响首次安装。
	_, _ = d.androidADB(ctx, "shell", "mv", androidVisionRemoteBase+"/find_pic", androidVisionRemoteBase+"/find_pic.old")
	if err := d.androidADBOK(ctx, "shell", "mv", androidVisionRemoteBase+"/.sync/"+filepath.Base(localDir), androidVisionRemoteBase+"/find_pic"); err != nil {
		return fmt.Errorf("启用新模板目录失败: %w", err)
	}
	_, _ = d.androidADB(ctx, "shell", "rm", "-rf", androidVisionRemoteBase+"/find_pic.old", androidVisionRemoteBase+"/.sync")

	date := time.Now().Format("2006-01-02")
	if err := d.androidADBOK(ctx, "shell", "sh", "-c", "echo '"+date+"' > '"+androidVisionRemoteBase+"/.sync-date'"); err != nil {
		return fmt.Errorf("写入模板同步日期失败: %w", err)
	}

	// 文件更新后才停止旧服务；普通请求和健康探测不会触发 stop。
	if err := d.androidADBOK(ctx, "shell", androidVisionStopCommand()); err != nil {
		return fmt.Errorf("停止旧手机识图服务失败: %w", err)
	}
	log.Printf("[GouiaVision] device=%s JAR 和模板已同步", d.serial)
	return nil
}

func (d *Device) androidADB(ctx context.Context, args ...string) (string, error) {
	base := make([]string, 0, len(args)+4)
	if host, port, err := net.SplitHostPort(d.addr); err == nil {
		if host != "" {
			base = append(base, "-H", host)
		}
		if port != "" {
			base = append(base, "-P", port)
		}
	}
	base = append(base, "-s", d.serial)
	base = append(base, args...)
	cmd := exec.CommandContext(ctx, "adb", base...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("adb %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func (d *Device) androidADBOK(ctx context.Context, args ...string) error {
	_, err := d.androidADB(ctx, args...)
	return err
}

func androidVisionHealthErr(port int) error {
	if port <= 0 {
		return errors.New("本地 ADB 转发端口无效")
	}
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", address, 1200*time.Millisecond)
	if err != nil {
		return fmt.Errorf("连接本地转发 %s 失败: %w", address, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2500 * time.Millisecond))
	if _, err := io.WriteString(conn, `{"action":"health"}`+"\n"); err != nil {
		return fmt.Errorf("发送 health 请求失败: %w", err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("读取 health 响应失败: %w", err)
	}
	if !bytes.Contains(line, []byte(`"service":"GouiaVision"`)) {
		return fmt.Errorf("health 响应不匹配: %s", strings.TrimSpace(string(line)))
	}
	return nil
}

func androidVisionHealth(port int) bool {
	return androidVisionHealthErr(port) == nil
}

// AndroidVisionStatus 与找图请求共用同一设备锁，避免状态检查与请求交错。
func (d *Device) AndroidVisionStatus() error {
	state, err := androidVisionGetState(d)
	if err != nil {
		return err
	}
	state.requestMu.Lock()
	defer state.requestMu.Unlock()
	state, err = d.ensureAndroidVision()
	if err != nil {
		return err
	}
	if err := androidVisionHealthErr(state.localPort); err != nil {
		return fmt.Errorf("Android Vision 状态检查失败: %w", err)
	}
	return nil
}
