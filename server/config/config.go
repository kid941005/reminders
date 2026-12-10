package config

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Config struct {
	Port               int
	DataDir            string
	WebDir             string
	UploadDir          string
	LogMode            string
	JWTSecret          string
	DBPath             string
	ShowVersion        bool
	ShowHelp           bool
	ResetAdminPassword bool
	AppName            string
	RateLimit          int
	CORSOrigin         string
	LogDir             string
	LogRetentionDays   int
	LogConsole         bool
	// DeviceType 标识部署形态（docker|空），仅用于匿名统计上报的
	// 平台分布；不参与任何业务逻辑。
	DeviceType string
	// DisableStats 关闭匿名使用统计上报（也可用环境变量 DISABLE_STATS=1）。
	DisableStats bool
}

var C Config

// Parse 解析启动参数与环境变量，并在返回前准备好数据目录。
//
// 目录创建失败会直接返回错误而不是被忽略：容器里常见的情况是数据卷由
// root 创建、进程却以非 root 用户运行，若继续启动，后续初始化只会在
// 建日志/建数据库时抛出更难定位的错误，表现为容器反复重启。
func Parse() (Config, error) {
	flag.IntVar(&C.Port, "port", 8906, "服务监听端口（环境变量 PORT）")
	flag.StringVar(&C.DataDir, "data-dir", "./data", "数据目录：数据库、上传文件、日志（环境变量 DATA_DIR）")
	flag.StringVar(&C.WebDir, "web-dir", "./", "前端静态文件目录")
	flag.StringVar(&C.UploadDir, "upload-dir", "", "上传文件目录（默认 <data-dir>/uploads）")
	flag.StringVar(&C.LogMode, "logmode", "release", "日志模式：release 或 debug（环境变量 ENV）")
	flag.BoolVar(&C.ShowVersion, "version", false, "显示版本信息后退出")
	flag.BoolVar(&C.ShowHelp, "help", false, "显示帮助信息")
	flag.BoolVar(&C.ShowHelp, "h", false, "显示帮助信息")
	flag.BoolVar(&C.ResetAdminPassword, "reset-admin-password", false, "随机生成新的管理员密码并打印到终端后退出")
	flag.IntVar(&C.RateLimit, "rate-limit", 20, "公开接口每分钟最大请求数，0 表示不限（环境变量 RATE_LIMIT）")
	flag.StringVar(&C.CORSOrigin, "cors-origin", "*", "允许的 CORS 来源，* 表示全部（环境变量 CORS_ORIGIN）")
	flag.IntVar(&C.LogRetentionDays, "log-retention-days", 30, "日志文件保留天数，0 表示永久保留（环境变量 LOG_RETENTION_DAYS）")
	flag.BoolVar(&C.LogConsole, "log-console", false, "同时将运行日志输出到终端（默认 false，环境变量 LOG_CONSOLE）")
	flag.StringVar(&C.DeviceType, "device-type", "", "部署形态标识（docker，仅用于匿名统计的平台分布，环境变量 DEVICE_TYPE）")
	flag.BoolVar(&C.DisableStats, "disable-stats", true, "禁用匿名使用统计上报（本发行版默认 true；可用 -disable-stats=false 或 DISABLE_STATS=0 开启）")
	flag.Usage = PrintHelp
	flag.Parse()

	// `smallgo help` (positional) or `-help`/`-h` both request help. Help and
	// version are print-and-exit modes, so return early without creating the
	// data directory as a side effect.
	if flag.NArg() > 0 && flag.Arg(0) == "help" {
		C.ShowHelp = true
	}
	if C.ShowHelp || C.ShowVersion {
		return C, nil
	}

	if v := os.Getenv("PORT"); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			C.Port = i
		}
	}
	if v := os.Getenv("DATA_DIR"); v != "" {
		C.DataDir = v
	}
	if v := os.Getenv("DB_PATH"); v != "" {
		C.DBPath = v
	}
	if v := os.Getenv("ENV"); v != "" {
		C.LogMode = v
	}
	if v := os.Getenv("RATE_LIMIT"); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			C.RateLimit = i
		}
	}
	if v := os.Getenv("CORS_ORIGIN"); v != "" {
		C.CORSOrigin = v
	}
	if v := os.Getenv("LOG_RETENTION_DAYS"); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			C.LogRetentionDays = i
		}
	}
	if v := os.Getenv("LOG_CONSOLE"); v != "" {
		if enabled, err := strconv.ParseBool(v); err == nil {
			C.LogConsole = enabled
		}
	}
	if v := os.Getenv("DEVICE_TYPE"); v != "" {
		C.DeviceType = v
	}
	// 统计上报默认关闭（独立发行版不内置上报端点）。这里允许环境变量双向
	// 覆盖：DISABLE_STATS=1 保持关闭，DISABLE_STATS=0 显式开启——否则默认值
	// 改成 true 之后，环境变量将没有任何办法把它打开。
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("DISABLE_STATS"))); v != "" {
		C.DisableStats = v == "1" || v == "true"
	}

	if C.UploadDir == "" {
		C.UploadDir = filepath.Join(C.DataDir, "uploads")
	}
	if C.DBPath == "" {
		C.DBPath = filepath.Join(C.DataDir, "db", "reminder.db")
	}
	C.LogDir = filepath.Join(C.DataDir, "logs")

	if err := EnsureDataDirs(C.DataDir, C.UploadDir); err != nil {
		return C, err
	}

	return C, nil
}

// EnsureDataDirs 创建数据目录及固定子目录，并验证数据目录确实可写。
// 只创建不探测时，root 所有、权限 0755 的旧数据卷会“创建成功”，直到
// 写日志或打开 SQLite 才失败；这里用一个临时文件尽早暴露权限问题。
func EnsureDataDirs(dataDir, uploadDir string) error {
	dirs := []string{
		dataDir,
		filepath.Join(dataDir, "db"),
		filepath.Join(dataDir, "logs"),
		filepath.Join(dataDir, "uploads"),
		uploadDir,
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("创建数据目录 %s 失败: %w", dir, err)
		}
	}

	probe, err := os.CreateTemp(dataDir, ".write-check-*")
	if err != nil {
		return fmt.Errorf("数据目录 %s 不可写: %w", dataDir, err)
	}
	name := probe.Name()
	probe.Close()
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("数据目录 %s 清理写入测试文件失败: %w", dataDir, err)
	}
	return nil
}

// PrintHelp prints a user-facing guide to the startup parameters. It is wired
// as flag.Usage so it also shows on invalid flags.
func PrintHelp() {
	fmt.Print(`提醒事项 — 简洁可靠的多渠道提醒应用

用法:
  reminder [选项]
  reminder help            显示本帮助
  reminder -version        显示版本信息

启动参数:
  -port int
        服务监听端口（默认 8906，环境变量 PORT）
  -data-dir string
        数据目录，存放数据库、上传文件与日志（默认 "./data"，环境变量 DATA_DIR）
  -web-dir string
        前端静态文件目录（默认 "./"）
  -upload-dir string
        上传文件目录（默认 "<data-dir>/uploads"）
  -logmode string
        日志模式：release 或 debug（默认 "release"，环境变量 ENV）
  -rate-limit int
        公开接口每分钟最大请求数，0 表示不限（默认 20，环境变量 RATE_LIMIT）
  -cors-origin string
        允许的 CORS 来源，* 表示全部（默认 "*"，环境变量 CORS_ORIGIN）
  -log-retention-days int
        日志文件保留天数，0 表示永久保留（默认 30，环境变量 LOG_RETENTION_DAYS）
  -log-console
        同时将运行日志输出到终端（默认 false，环境变量 LOG_CONSOLE）
  -device-type string
        部署形态标识（docker，仅用于匿名统计的平台分布，环境变量 DEVICE_TYPE）
  -disable-stats
        禁用匿名使用统计上报（本发行版默认 true；可用 -disable-stats=false
        或 DISABLE_STATS=0 开启，且仍需配置 STATS_ENDPOINT）
  -reset-admin-password
        随机生成新的管理员密码并打印到终端后退出
  -version
        显示版本信息后退出
  -help, -h
        显示本帮助

环境变量:
  PORT、DATA_DIR、DB_PATH、ENV、RATE_LIMIT、CORS_ORIGIN、LOG_RETENTION_DAYS、
  LOG_CONSOLE、DEVICE_TYPE、DISABLE_STATS
  环境变量的优先级高于启动参数。

示例:
  reminder -port 8906 -data-dir /var/lib/reminder
  DATA_DIR=/app/data RATE_LIMIT=0 reminder
`)
}
