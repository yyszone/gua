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

	androidVisionHealthInterval = 30 * time.Second
	androidVisionConnectTimeout = 3 * time.Second
	androidVisionRequestTimeout = 90 * time.Second
)

type androidVisionDeviceState struct {
	// 初始化、同步和服务启动锁。
	mu sync.Mutex

	// 同一手机的请求必须串行使用一条 TCP 连接。
	requestMu sync.Mutex

	// 持久 TCP 连接。
	conn   net.Conn
	reader *bufio.Reader

	localPort   int
	checkedDate string
	forwarded   bool
	ready       bool
	lastHealth  time.Time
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

func (d *Device) findImageAndroid(
	names []string,
	threshold float64,
	usePerc bool,
	retries int,
) (float64, float64, int, string, float64, error) {
	payload := map[string]interface{}{
		"action":    "find",
		"mode":      "single",
		"names":     names,
		"threshold": threshold,
		"retries":   retries,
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
		// log.Printf(
		// 	"[Gua FindImage] engine=android device=%s found=false capture=%dms match=%dms total=%dms",
		// 	d.serial, result.CaptureMS, result.MatchMS, result.TotalMS,
		// )
		return -1, -1, -1, "", 0, nil
	}

	x, y := float64(result.X), float64(result.Y)

	if usePerc && result.Width > 0 && result.Height > 0 {
		x /= float64(result.Width)
		y /= float64(result.Height)
	}

	// log.Printf(
	// 	"[Gua FindImage] engine=android device=%s file=%s score=%.4f capture=%dms match=%dms total=%dms",
	// 	d.serial, result.Path, result.Score,
	// 	result.CaptureMS, result.MatchMS, result.TotalMS,
	// )

	return x, y, result.NameIndex, result.Path, result.Score, nil
}

func (d *Device) findImageMultiAndroid(
	name string,
	threshold float64,
	usePerc bool,
	maxResults int,
	retries int,
) ([]MatchPoint, error) {
	payload := map[string]interface{}{
		"action":      "find",
		"mode":        "multi",
		"names":       []string{name},
		"threshold":   threshold,
		"max_results": maxResults,
		"retries":     retries,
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
		CaptureMS int64 `json:"capture_ms"`
		MatchMS   int64 `json:"match_ms"`
		TotalMS   int64 `json:"total_ms"`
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

		points = append(points, MatchPoint{
			X:     p.X,
			Y:     p.Y,
			Score: p.Score,
		})
	}

	// log.Printf(
	// 	"[Gua FindImageMulti] engine=android device=%s points=%d capture=%dms match=%dms total=%dms",
	// 	d.serial, len(points), result.CaptureMS, result.MatchMS, result.TotalMS,
	// )

	return points, nil
}

// androidVisionRequest 使用每台手机独立的持久 TCP 连接。
func (d *Device) androidVisionRequest(payload interface{}, out interface{}) error {
	state, err := androidVisionGetState(d)
	if err != nil {
		return err
	}

	state.requestMu.Lock()
	defer state.requestMu.Unlock()

	// 最多请求两次：第一次失败后重新初始化连接并重试。
	for attempt := 0; attempt < 2; attempt++ {
		if _, err := d.ensureAndroidVision(); err != nil {
			return err
		}

		if state.conn == nil {
			if err := d.androidVisionDial(state); err != nil {
				d.androidVisionCloseConn(state)
				continue
			}
		}

		if err := state.conn.SetDeadline(time.Now().Add(androidVisionRequestTimeout)); err != nil {
			d.androidVisionCloseConn(state)
			continue
		}

		if err := json.NewEncoder(state.conn).Encode(payload); err != nil {
			d.androidVisionCloseConn(state)
			continue
		}

		line, err := state.reader.ReadBytes('\n')
		if err != nil {
			d.androidVisionCloseConn(state)
			continue
		}

		if len(bytes.TrimSpace(line)) == 0 {
			d.androidVisionCloseConn(state)
			continue
		}

		if err := json.Unmarshal(line, out); err != nil {
			d.androidVisionCloseConn(state)
			return fmt.Errorf(
				"解析手机识图 JSON 失败: %w; response=%s",
				err, string(line),
			)
		}

		// 恢复空闲连接的 deadline。
		_ = state.conn.SetDeadline(time.Time{})

		return nil
	}

	return fmt.Errorf(
		"Android Vision 请求失败，设备=%s：连接中断或服务不可用",
		d.serial,
	)
}

func (d *Device) androidVisionDial(state *androidVisionDeviceState) error {
	if state.localPort <= 0 {
		return errors.New("Android Vision 本地转发端口无效")
	}

	address := net.JoinHostPort(
		"127.0.0.1",
		strconv.Itoa(state.localPort),
	)

	conn, err := net.DialTimeout(
		"tcp",
		address,
		androidVisionConnectTimeout,
	)
	if err != nil {
		return fmt.Errorf("连接手机识图服务失败: %w", err)
	}

	state.conn = conn
	state.reader = bufio.NewReaderSize(conn, 64*1024)

	return nil
}

func (d *Device) androidVisionCloseConn(state *androidVisionDeviceState) {
	if state.conn != nil {
		_ = state.conn.Close()
		state.conn = nil
		state.reader = nil
	}
}

func (d *Device) markAndroidVisionNotReady() {
	state, err := androidVisionGetState(d)
	if err != nil {
		return
	}

	state.mu.Lock()
	state.ready = false
	state.mu.Unlock()
}

// androidVisionFindPIDsScript 返回手机端 VisionMain 进程的真实 PID。
// 不能使用 $!：它可能是后台 Shell 或子 Shell 的 PID。
func androidVisionFindPIDsScript() string {
	return `
for p in $(pidof app_process 2>/dev/null); do
    cmd=$(tr '\000' ' ' < /proc/$p/cmdline 2>/dev/null)
    case "$cmd" in
        *com.yyszone.gouiavision.cli.VisionMain*)
            echo "$p"
            ;;
    esac
done
`
}

// androidVisionStopCommand 只终止当前手机上的 GouiaVision 服务。
func androidVisionStopCommand() string {
	return `
BASE='` + androidVisionRemoteBase + `'
PIDFILE="$BASE/server.pid"

find_vision_pids() {
    for p in $(pidof app_process 2>/dev/null); do
        cmd=$(tr '\000' ' ' < /proc/$p/cmdline 2>/dev/null)
        case "$cmd" in
            *com.yyszone.gouiavision.cli.VisionMain*)
                echo "$p"
                ;;
        esac
    done
}

for p in $(find_vision_pids); do
    kill "$p" 2>/dev/null || true
done

i=0
while [ "$i" -lt 20 ]; do
    pids=$(find_vision_pids)
    [ -z "$pids" ] && break
    sleep 0.1
    i=$((i + 1))
done

for p in $(find_vision_pids); do
    kill -9 "$p" 2>/dev/null || true
done

rm -f "$PIDFILE"
`
}

// androidVisionStartCommand 启动服务，并记录真实 app_process PID。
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
        case "$cmd" in
            *com.yyszone.gouiavision.cli.VisionMain*)
                echo "$p"
                ;;
        esac
    done
}

mkdir -p "$BASE" || exit 1

# 如果服务已经存在，直接修正 PID 文件，不重复启动。
pids=$(find_vision_pids)
if [ -n "$pids" ]; then
    pid=$(echo "$pids" | head -n 1)
    echo "$pid" > "$PIDFILE"
    echo "VisionMain already running, pid=$pid"
    exit 0
fi

rm -f "$PIDFILE"
: > "$LOGFILE"

# 后台启动；日志重定向到文件，避免丢失 Java 异常。
# 直接后台启动 app_process，不额外创建子 Shell。
CLASSPATH="$JAR" app_process /system/bin \
    com.yyszone.gouiavision.cli.VisionMain \
    --server \
    --templates "$TEMPLATES" \
    --port 18777 \
    </dev/null >>"$LOGFILE" 2>&1 &

# 等待真正的 app_process 出现，而不是记录 $!。
i=0
while [ "$i" -lt 40 ]; do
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
exit 1
`
}

func (d *Device) ensureAndroidVision() (*androidVisionDeviceState, error) {
	state, err := androidVisionGetState(d)
	if err != nil {
		return nil, err
	}

	// 只锁当前设备，不阻塞其他手机。
	state.mu.Lock()
	defer state.mu.Unlock()

	ctx, cancel := context.WithTimeout(
		context.Background(),
		3*time.Minute,
	)
	defer cancel()

	today := time.Now().Format("2006-01-02")

	if state.checkedDate != today {
		remoteDate, _ := d.androidADB(
			ctx,
			"shell", "cat",
			androidVisionRemoteBase+"/.sync-date",
		)

		if strings.TrimSpace(remoteDate) != today {
			if err := d.androidVisionSync(ctx); err != nil {
				return nil, err
			}

			state.ready = false
		}

		state.checkedDate = today
	}

	// 每台手机动态申请独立的本地转发端口。
	if !state.forwarded {
		output, err := d.androidADB(
			ctx,
			"forward",
			"tcp:0",
			"tcp:"+strconv.Itoa(androidVisionRemotePort),
		)
		if err != nil {
			return nil, fmt.Errorf("动态分配 ADB 端口失败: %w", err)
		}

		port, err := strconv.Atoi(strings.TrimSpace(output))
		if err != nil || port <= 0 || port > 65535 {
			return nil, fmt.Errorf(
				"无法解析 ADB 动态端口，ADB 返回=%q",
				output,
			)
		}

		state.localPort = port
		state.forwarded = true

		log.Printf(
			"[GouiaVision] device=%s dynamic_port=%d",
			d.serial, port,
		)
	}

	// 服务已就绪时，每 30 秒检查一次。
	if state.ready &&
		time.Since(state.lastHealth) >= androidVisionHealthInterval {

		if !androidVisionHealth(state.localPort) {
			state.ready = false
			log.Printf(
				"[GouiaVision] device=%s health check failed",
				d.serial,
			)
		} else {
			state.lastHealth = time.Now()
		}
	}

	if !state.ready {
		// 先检查并清理异常残留的 VisionMain，避免旧服务占用端口。
		if err := d.androidADBOK(
			ctx,
			"shell", "sh", "-c",
			androidVisionStopCommand(),
		); err != nil {
			return nil, fmt.Errorf(
				"清理旧手机识图服务失败: %w",
				err,
			)
		}

		// 启动服务，并在手机端记录真正的 app_process PID。
		output, err := d.androidADB(
			ctx,
			"shell", "sh", "-c",
			androidVisionStartCommand(),
		)
		if err != nil {
			return nil, fmt.Errorf(
				"启动手机识图服务失败: %w; 输出: %s",
				err,
				strings.TrimSpace(output),
			)
		}

		log.Printf(
			"[GouiaVision] device=%s process=%s",
			d.serial,
			strings.TrimSpace(output),
		)

		// TCP health 检查通过后，才标记为 ready。
		deadline := time.Now().Add(12 * time.Second)

		for time.Now().Before(deadline) {
			if androidVisionHealth(state.localPort) {
				state.ready = true
				state.lastHealth = time.Now()
				break
			}

			time.Sleep(300 * time.Millisecond)
		}

		if !state.ready {
			// 健康检查失败时保留 server.log，方便定位 Java 异常。
			log.Printf(
				"[GouiaVision] device=%s health timeout; check %s/server.log",
				d.serial,
				androidVisionRemoteBase,
			)

			return nil, fmt.Errorf(
				"手机识图服务启动超时，设备=%s；请检查手机端 %s/server.log",
				d.serial,
				androidVisionRemoteBase,
			)
		}

		log.Printf(
			"[GouiaVision] device=%s service ready port=%d",
			d.serial,
			state.localPort,
		)
	}
	return state, nil
}

func (d *Device) androidVisionSync(ctx context.Context) error {
	if len(assets.GouiaVisionJar) == 0 {
		return errors.New(
			"GouiaVision.jar 未嵌入 Gua；请先构建 JAR 并复制到 assets/GouiaVision.jar",
		)
	}

	if err := d.androidADBOK(
		ctx, "shell", "mkdir", "-p",
		androidVisionRemoteBase+"/.sync",
	); err != nil {
		return err
	}

	jar, err := os.CreateTemp("", "GouiaVision-*.jar")
	if err != nil {
		return err
	}

	jarPath := jar.Name()

	if _, err = jar.Write(assets.GouiaVisionJar); err != nil {
		_ = jar.Close()
		_ = os.Remove(jarPath)
		return err
	}

	if err = jar.Close(); err != nil {
		_ = os.Remove(jarPath)
		return err
	}

	defer os.Remove(jarPath)

	if err := d.androidADBOK(
		ctx,
		"push",
		jarPath,
		androidVisionRemoteBase+"/GouiaVision.jar.new",
	); err != nil {
		return fmt.Errorf("推送 GouiaVision.jar 失败: %w", err)
	}

	if err := d.androidADBOK(
		ctx,
		"shell", "mv",
		androidVisionRemoteBase+"/GouiaVision.jar.new",
		androidVisionRemoteBase+"/GouiaVision.jar",
	); err != nil {
		return err
	}

	// JAR 更新后，按真实进程命令行终止旧服务。
	// 不再依赖 server.pid，因为旧版本记录的可能是 Shell PID。
	if err := d.androidADBOK(
		ctx,
		"shell", "sh", "-c",
		androidVisionStopCommand(),
	); err != nil {
		return fmt.Errorf("停止旧手机识图服务失败: %w", err)
	}

	localDir := GetImageTemplateDir()

	if info, err := os.Stat(localDir); err != nil || !info.IsDir() {
		return fmt.Errorf("本地模板目录不可用: %s", localDir)
	}

	if err := d.androidADBOK(
		ctx, "shell", "rm", "-rf",
		androidVisionRemoteBase+"/.sync/find_pic",
	); err != nil {
		return err
	}

	if err := d.androidADBOK(
		ctx,
		"push",
		localDir,
		androidVisionRemoteBase+"/.sync/",
	); err != nil {
		return fmt.Errorf("同步模板目录失败: %w", err)
	}

	if err := d.androidADBOK(
		ctx,
		"shell", "rm", "-rf",
		androidVisionRemoteBase+"/find_pic.old",
	); err != nil {
		return err
	}

	_, _ = d.androidADB(
		ctx,
		"shell", "mv",
		androidVisionRemoteBase+"/find_pic",
		androidVisionRemoteBase+"/find_pic.old",
	)

	if err := d.androidADBOK(
		ctx,
		"shell", "mv",
		androidVisionRemoteBase+"/.sync/"+filepath.Base(localDir),
		androidVisionRemoteBase+"/find_pic",
	); err != nil {
		return err
	}

	_, _ = d.androidADB(
		ctx,
		"shell", "rm", "-rf",
		androidVisionRemoteBase+"/find_pic.old",
		androidVisionRemoteBase+"/.sync",
	)

	date := time.Now().Format("2006-01-02")

	if err := d.androidADBOK(
		ctx,
		"shell", "sh", "-c",
		"echo '"+date+"' > '"+androidVisionRemoteBase+"/.sync-date'",
	); err != nil {
		return fmt.Errorf("写入模板同步日期失败: %w", err)
	}
	log.Printf(
		"[GouiaVision] device=%s JAR 和模板已同步",
		d.serial,
	)

	return nil
}

func (d *Device) androidADB(
	ctx context.Context,
	args ...string,
) (string, error) {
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
		return string(out), fmt.Errorf(
			"adb %s: %w: %s",
			strings.Join(args, " "),
			err,
			strings.TrimSpace(string(out)),
		)
	}

	return string(out), nil
}

func (d *Device) androidADBOK(
	ctx context.Context,
	args ...string,
) error {
	_, err := d.androidADB(ctx, args...)
	return err
}

func androidVisionHealth(port int) bool {
	conn, err := net.DialTimeout(
		"tcp",
		net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
		500*time.Millisecond,
	)
	if err != nil {
		return false
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(1500 * time.Millisecond))

	if _, err := io.WriteString(
		conn,
		`{"action":"health"}`+"\n",
	); err != nil {
		return false
	}

	line, err := bufio.NewReader(conn).ReadBytes('\n')

	return err == nil &&
		bytes.Contains(line, []byte(`"service":"GouiaVision"`))
}

// AndroidVisionStatus 主动确保手机端服务可用。
func (d *Device) AndroidVisionStatus() error {
	state, err := d.ensureAndroidVision()
	if err != nil {
		return err
	}

	if !androidVisionHealth(state.localPort) {
		return errors.New("手机识图服务未就绪")
	}

	return nil
}
