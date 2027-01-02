package main

import (
	"log"
	"os"
	"runtime"
	"strings"
)

// mainIsTermux 判断主进程是否运行在 Termux（启动阶段允许 root）。
func mainIsTermux() bool {
	if os.Getenv("TERMUX_VERSION") != "" || os.Getenv("TERMUX_MAIN_PACKAGE_FORMAT") != "" {
		return true
	}
	for _, k := range []string{"PREFIX", "HOME"} {
		if strings.Contains(os.Getenv(k), "com.termux") {
			return true
		}
	}
	return false
}

// checkMainNonRoot 在非 root 区间发现主进程 euid==0 时打 ERROR 并退出。
func checkMainNonRoot(stage string) {
	if runtime.GOOS == "windows" {
		return
	}
	if os.Geteuid() == 0 {
		log.Printf("fedbridge: ERROR 非 root 区间检测到 root: stage=%s euid=%d uid=%d",
			stage, os.Geteuid(), os.Getuid())
		os.Exit(1)
	}
}

// checkMainStartup 启动检查：Linux 桌面/APK 主进程不得以 root 运行；
// macOS（u+s/sudo 启动）与 Termux（sudo/tsu 启动）允许 root 到 InitVirTun 降权前；
// Windows 管理员例外。
func checkMainStartup() {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" || mainIsTermux() {
		return
	}
	checkMainNonRoot("main.start")
}
