package gateway

import (
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 网关自重启。
//
// 场景：在线更新下载完成后需要重跑 service.sh 才会真正替换二进制，
// 但那个脚本会 kill 掉当前进程 —— 如果直接在请求里执行，
// 响应还没写出去就被杀了，前端只会看到「网络错误」。
//
// 所以拆成两步：
//  1. 先返回响应告诉用户「正在重启」
//  2. 延迟一小会儿再执行重启，给响应留出送达时间
//
// 没有 root 通道时（su 不可用）退回「只重启自己的进程」：
// 至少能让新的 .pending 二进制在下次 service.sh 运行时被应用。

const (
	// restartDelay 是延迟多久再执行重启，给 HTTP 响应留出送达时间。
	restartDelay = 800 * time.Millisecond
	// runtimeDir 是运行目录（二进制从这里跑）。
	runtimeDir = "/data/local/tmp/allin-run"
)

var (
	restartMu  sync.Mutex
	restarting bool
)

// RestartPlan 描述一次重启能做到什么。
type RestartPlan struct {
	// Mode 是重启方式：script（跑 service.sh，能真正应用更新）
	// / self（只重启自己，应用不了模块文件）
	Mode string
	// Reason 给用户看的说明。
	Reason string
}

// planRestart 探测当前环境下能做到哪种重启。
func planRestart() RestartPlan {
	// 注意：不要用 os.Stat 判断 service.sh 在不在。
	// 网关以 uid 2000 运行，/data/adb/modules/allin 是 root 700，
	// 它根本看不到那个目录 —— stat 永远失败，但脚本其实好好的。
	// 只能靠「su 能不能执行」来判断。
	su := findSu()
	if su == "" {
		return RestartPlan{
			Mode:   "self",
			Reason: "当前没有 root 通道，只能重启网关进程；模块文件（新二进制）需要到管理器里点一次「运行」才会应用",
		}
	}
	// 用 su 试探能否读到脚本（root 身份下 stat 才准）
	script := filepath.Join(moduleDir, "service.sh")
	if err := exec.Command(su, "-c", "test -f "+script).Run(); err != nil {
		return RestartPlan{
			Mode:   "self",
			Reason: "有 root 通道但读不到 service.sh，只能重启网关进程",
		}
	}
	return RestartPlan{Mode: "script", Reason: "将通过 service.sh 重启并应用更新"}
}

// findSu 返回可用的 su 路径，没有则空。
func findSu() string {
	for _, su := range []string{"/system/bin/su", "/system/xbin/su", "/debug_ramdisk/su"} {
		if _, err := os.Stat(su); err == nil {
			return su
		}
	}
	// KernelSU / APatch 常见路径
	for _, su := range []string{"/data/adb/ksu/bin/su", "/data/adb/ap/bin/su"} {
		if _, err := os.Stat(su); err == nil {
			return su
		}
	}
	return ""
}

// scheduleRestart 在后台延迟执行重启，立即返回。
//
// 调用方必须先把自己的响应写完再调这个，否则响应会被重启打断。
func (s *Server) scheduleRestart() RestartPlan {
	restartMu.Lock()
	if restarting {
		restartMu.Unlock()
		return RestartPlan{Mode: "already", Reason: "已经在重启中"}
	}
	restarting = true
	restartMu.Unlock()

	plan := planRestart()

	go func() {
		time.Sleep(restartDelay)
		log.Printf("准备重启网关：mode=%s", plan.Mode)
		ok := false
		switch plan.Mode {
		case "script":
			ok = s.doRestartViaScript()
		case "self":
			ok = s.doRestartSelf()
		default:
			log.Printf("重启失败：%s", plan.Reason)
		}
		if !ok {
			// 失败必须复位锁存：否则同进程后续重试一律被「已在重启中」挡住，
			// 面板会长期显示重启中。
			restartMu.Lock()
			restarting = false
			restartMu.Unlock()
			log.Printf("重启未成功，已复位重启状态，可再次尝试")
		}
	}()

	return plan
}

// doRestartViaScript 以 root 跑 service.sh restart。
//
// 必须带 restart 参数：旧实现只跑 service.sh，而脚本看到网关健康就直接
// 「已在运行」退出 —— 手动重启永远是空操作，待应用的变更也不会生效。
// service.sh restart 会按受管 PID 停掉旧实例再拉起新的。
func (s *Server) doRestartViaScript() bool {
	su := findSu()
	script := filepath.Join(moduleDir, "service.sh")
	// 用 setsid 让它脱离当前进程组，否则父进程被杀时子进程也会被带走
	cmd := exec.Command(su, "-c", "sh "+script+" restart")
	if err := cmd.Start(); err != nil {
		log.Printf("通过 su 启动 service.sh 失败: %v，退回自重启", err)
		return s.doRestartSelf()
	}
	return true
}

// doRestartSelf 只重启网关自身进程（没有 root 时用）。
//
// 保留真实启动参数：旧实现假设固定二进制路径与 -config 默认值，
// 直接运行或换了运行目录时会拉起错误的实例。
// 启动新进程后要确认它真的接管了端口，才退出旧进程；否则保持运行，
// 避免「收到成功回执却再也没起来」。
func (s *Server) doRestartSelf() bool {
	bin := os.Args[0]
	if !filepath.IsAbs(bin) {
		if abs, err := filepath.Abs(bin); err == nil {
			bin = abs
		}
	}
	if _, err := os.Stat(bin); err != nil {
		log.Printf("自重启失败：找不到可执行文件 %s: %v", bin, err)
		return false
	}
	logPath := filepath.Join(moduleDir, "gateway.log")
	args := os.Args[1:]
	// 用 setsid 脱离进程组，这样本进程退出后新进程能继续跑。
	quoted := make([]string, 0, len(args)+1)
	quoted = append(quoted, shellQuote(bin))
	for _, a := range args {
		quoted = append(quoted, shellQuote(a))
	}
	cmd := exec.Command("/system/bin/sh", "-c",
		"setsid "+strings.Join(quoted, " ")+" >> "+shellQuote(logPath)+" 2>&1 &")
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		log.Printf("自重启：拉起新进程失败: %v", err)
		return false
	}

	// 等新实例监听端口（最多 15 秒）。新实例占用端口前旧实例还在服务，
	// 端口检测会命中自己，所以这里改为检测「出现了一个不同的 allin 进程」。
	oldPID := os.Getpid()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if newPID := findOtherGatewayPID(oldPID); newPID > 0 {
			// os.Exit 不会跑 defer，必须先同步刷盘再退。
			s.FlushAll()
			log.Printf("自重启：新实例已启动（pid=%d），退出当前进程", newPID)
			os.Exit(0)
		}
		time.Sleep(300 * time.Millisecond)
	}
	log.Printf("自重启失败：15 秒内没有检测到新实例，保持当前进程继续服务")
	return false
}

// findOtherGatewayPID 找一个不是 exclude 的 allin 网关进程。
func findOtherGatewayPID(exclude int) int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == exclude {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		cmdline := strings.ReplaceAll(string(raw), "\x00", " ")
		if strings.Contains(cmdline, "allin") && strings.Contains(cmdline, "-config") {
			return pid
		}
	}
	return 0
}

// shellQuote 给单引号安全地包一层。
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// RestartSupported 判断是否支持自动重启（用于面板显示）。
func RestartSupported() (bool, string) {
	p := planRestart()
	return p.Mode != "", p.Reason
}

// handleRestart 处理面板的「重启网关」请求。
//
//	POST /api/restart
func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "只支持 POST"})
		return
	}
	plan := planRestart()
	if plan.Mode == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok": false, "error": plan.Reason,
			"hint": "请到模块管理器里点一次「运行」，或重启手机。",
		})
		return
	}

	// 先写响应，再安排重启 —— 顺序不能反
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"mode":   plan.Mode,
		"reason": plan.Reason,
		"hint":   "网关将在约 1 秒后重启，页面会自动重连。",
	})
	s.scheduleRestart()
}

// RestartPendingBinaryHint 判断是否有待应用的新二进制（用于面板提示）。
func RestartPendingBinaryHint() bool {
	// 模块目录读不到（uid 2000 vs root 700），只能查自己有权访问的 stage 目录
	if _, err := os.Stat(filepath.Join(runtimeDir, "stage", "allin-update.zip")); err == nil {
		return true
	}
	if su := findSu(); su != "" {
		out, err := exec.Command(su, "-c",
			"ls "+filepath.Join(moduleDir, "bin", "allin.pending")+" "+
				filepath.Join(moduleDir, "service.sh.pending")+" 2>/dev/null").Output()
		if err == nil && len(out) > 0 {
			return true
		}
	}
	return false
}

// pidAlive 判断进程是否还活着（自重启后用不到，留给诊断接口）。
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return exec.Command("/system/bin/sh", "-c", "kill -0 "+strconv.Itoa(pid)).Run() == nil
}
