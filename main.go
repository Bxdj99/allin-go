// Command allin 是手机上的 AI 网关：对外暴露 OpenAI / Anthropic 兼容接口，
// 对内按 provider/model 路由到各家上游，并附带 WorkBuddy 每日签到。
//
// 用法：
//
//	allin -config /data/adb/modules/allin/data/config.json
//	allin -addr 127.0.0.1:6868
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	// 内嵌 IANA 时区库。
	//
	// Android 上 Go 读不到系统时区：时区数据被打包在
	// /apex/com.android.tzdata/etc/tz/tzdata（单一 tzdata 文件，Go 不认），
	// /system/usr/share/zoneinfo 根本不存在，环境变量里也没有 TZ。
	// 不内嵌的话 time.LoadLocation("Asia/Shanghai") 会失败，
	// time.Now() 一律返回 UTC —— 实测导致 keepaliveHours=[22]
	// 在本地 06:00 才触发，看起来像「Token 保活从未执行」。
	_ "time/tzdata"

	"allin/internal/config"
	"allin/internal/gateway"
	"allin/internal/netfix"
)

func main() {
	// root 消费端调用：验签 + 校验包结构，成功时打印版本号。
	// 必须在 flag 解析之前处理，避免把子命令当成未知参数。
	if len(os.Args) > 1 && os.Args[1] == "update-verify" {
		if len(os.Args) != 4 {
			fmt.Fprintln(os.Stderr, "用法: allin update-verify <zip> <sig>")
			os.Exit(2)
		}
		version, err := gateway.VerifyUpdateArchive(os.Args[2], os.Args[3])
		if err != nil {
			fmt.Fprintf(os.Stderr, "更新包校验失败: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(version)
		return
	}

	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[allin] ")

	// 时区必须在任何「按小时判断」的逻辑之前定好。
	// 网关进程是 setuidgid 2000 起的，读不到 Android 的属性服务，
	// 所以这里既读 TZ 环境变量，也自己从 getprop 兜底。
	resolveLocalTimeZone()

	defCfg := defaultConfigPath()
	cfgPath := flag.String("config", defCfg, "配置文件路径")
	addr := flag.String("addr", "", "覆盖监听地址，例如 127.0.0.1:6868")
	flag.Parse()

	// Android 上没有 /etc/resolv.conf，必须先装带兜底的 DNS 解析器
	dns := netfix.Setup()
	log.Printf("DNS 服务器: %v", dns)

	store, err := config.NewStoreWithMirror(*cfgPath, mirrorConfigPath(*cfgPath))
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}
	cfg := store.Snapshot()

	// 日志总开关：接上可控 Writer，并按配置恢复开关状态。
	// 必须在开始输出日志之前接，否则前几行会漏过去。
	gateway.SetupLogging()
	gateway.SetLogEnabled(cfg.Server.LogCaptureEnabled())

	listen := *addr
	if listen == "" {
		listen = net.JoinHostPort(cfg.Server.Host, strconv.Itoa(cfg.Server.Port))
	}

	srv := gateway.New(store)
	// 后台任务：Token 到期前自动刷新
	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	srv.Start(bgCtx)
	httpSrv := &http.Server{
		Addr:              listen,
		Handler:           srv,
		ReadHeaderTimeout: 20 * time.Second,
		IdleTimeout:       120 * time.Second,
		// 不设 WriteTimeout：流式响应可能持续很久
	}

	if cfg.Server.AuthKeyOrigin == "first-run-random" {
		// 不在常规日志里输出完整口令：日志会被采集/分享，
		// 而来源字段是持久化的，旧实现等于每次启动都打印一次管理凭据。
		// 用户需要口令时走面板/管理器的显式展示入口。
		log.Printf("首次启动，已生成网关口令（已写入配置文件，不在日志中显示）")
	}
	log.Printf("配置文件: %s", *cfgPath)
	log.Printf("监听: http://%s/v1  （模型列表 /v1/models，面板 /）", listen)

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	// autoSyncModels=true 的供应商在后台同步一次模型目录（只追加，不覆盖）。
	// 放 goroutine 里跑：启动不该被上游网络状况拖住。
	go srv.StartAutoSyncModels(context.Background())

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	select {
	case err := <-errCh:
		log.Fatalf("监听失败: %v", err)
	case sig := <-stop:
		log.Printf("收到信号 %v，正在退出", sig)
	}

	// 退出前把统计刷盘：被 kill 时 ctx 不一定来得及走完，
	// 定期落盘会丢掉最后一段（实测重启后 requests 从 11 掉回 7）。
	// 账号用量、Key 配额与账本同样要同步落盘，不能只刷质量统计。
	srv.FlushAll()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(ctx); err != nil {
		log.Printf("关闭时出错: %v", err)
	}
	log.Printf("已退出")
}

// resolveLocalTimeZone 把进程的本地时区对齐到手机系统时区。
//
// 背景（2026-12-02 实测）：
//
//	gateway.log 末行时间戳 2026/12/01 17:39:43，同一文件 mtime 是
//	2026-12-02 01:39:43 +0800 —— 差整 8 小时。进程里 time.Now() 返回 UTC。
//
// 后果不是「日志时间不好看」这么轻：keepaliveHours=[22] 是按 time.Now().Hour()
// 比的，UTC 22 点 = 本地 06:00，于是「每日 Token 保活」永远在凌晨跑，
// 白天看日志一条都没有，现象就是「保活从未生效」。
//
// 三段兜底，任意一段成功就够：
//  1. 环境变量 TZ（service.sh / guard.sh 里设了就用）
//  2. 读 Android 属性 persist.sys.timezone（setprop 是全局的，2000 也能读）
//  3. 都失败就用内置的 Asia/Shanghai
//
// 注意：这里改的是 time.Local，只在 main 启动最早期调用一次，
// 之后所有 time.Now() 都带上正确时区。
func resolveLocalTimeZone() {
	cands := []string{}

	if v := strings.TrimSpace(os.Getenv("TZ")); v != "" {
		cands = append(cands, v)
	}
	// getprop 在 Android 上是 toybox 内置命令，任何 uid 都能读持久属性。
	for _, cmd := range [][]string{
		{"/system/bin/getprop", "persist.sys.timezone"},
		{"getprop", "persist.sys.timezone"},
	} {
		out, err := exec.Command(cmd[0], cmd[1:]...).Output()
		if err != nil {
			continue
		}
		if v := strings.TrimSpace(string(out)); v != "" {
			cands = append(cands, v)
		}
	}
	cands = append(cands, "Asia/Shanghai")

	var tried []string
	for _, name := range cands {
		loc, err := time.LoadLocation(name)
		if err != nil || loc == nil {
			tried = append(tried, name+"(不可用)")
			continue
		}
		time.Local = loc
		log.Printf("时区: %s（当前 %s）", name, time.Now().Format("2006-01-02 15:04:05 -0700"))
		return
	}
	// 连内嵌 tzdata 都失败说明二进制没带 time/tzdata，只能留在 UTC。
	log.Printf("警告: 时区解析全部失败（%v），保持 UTC；按小时触发的任务会偏移", tried)
}

// defaultConfigPath 优先用 KSU 模块目录，其次工作目录。
func defaultConfigPath() string {
	const moduleData = "/data/adb/modules/allin/data"
	if st, err := os.Stat(moduleData); err == nil && st.IsDir() {
		return filepath.Join(moduleData, "config.json")
	}
	if st, err := os.Stat("/data/adb/modules/allin"); err == nil && st.IsDir() {
		_ = os.MkdirAll(moduleData, 0o700)
		return filepath.Join(moduleData, "config.json")
	}
	wd, err := os.Getwd()
	if err != nil {
		return "config.json"
	}
	return filepath.Join(wd, "config.json")
}

// mirrorConfigPath 推导「影子配置路径」。
//
// 模块化部署下配置有两份：
//
//	运行目录 /data/local/tmp/allin-run/data/config.json  ← 网关读写
//	模块目录 /data/adb/modules/allin/data/config.json   ← 权威盘，重启时覆盖运行目录
//
// 以前只有 guard.sh 每 10 分钟回写一次，这 10 分钟窗口里重启就会回退
// （2026-12-03 实测：Trae 同步到 94 个模型，重启后只剩 2 个默认值）。
//
// 这里按运行目录的固定结构反推权威盘路径；结构不匹配就返回空，
// 退化成单文件行为 —— 绝不因为推导失败让网关起不来。
func mirrorConfigPath(runPath string) string {
	// 只处理标准的 /data/local/tmp/allin-run/data/config.json 形态。
	const runDir = "/data/local/tmp/allin-run/data/"
	const modDir = "/data/adb/modules/allin/data/"
	abs, err := filepath.Abs(runPath)
	if err != nil {
		return ""
	}
	if !strings.HasPrefix(abs, runDir) {
		return ""
	}
	return modDir + strings.TrimPrefix(abs, runDir)
}
