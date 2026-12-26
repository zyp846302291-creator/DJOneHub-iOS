// DJOneHub 模块侧服务（第 1 步：控制面）
//
// 目标架构：iPhone App 直连模块（USB-C ECM 网卡 192.168.225.1），
// 本服务跑在模块内部，提供原来 Mac 主服务 + 代理的核心能力：
//   - HTTP API：/api/status /api/sms /api/sms/send（与 App 现有客户端兼容的字段子集）
//   - WebSocket 信令：/ws（call_state 推送，兼容 App 的 SignalingClient）
//
// 运行环境：高通 MDM9607（armv7, Linux 3.18.44, 43MB 内存）
// AT 通道：/dev/at_usb0（模块内部直连，不经 USB 枚举）
package main

import (
	"context"
	"flag"
	"log"
	"time"

	"github.com/iniwex5/vohive/internal/config"
	"github.com/iniwex5/vohive/internal/modem"
)

func main() {
	listen := flag.String("listen", "192.168.225.1:7575", "HTTP/WS listen address (ECM 网卡地址)")
	atPort := flag.String("at", "/dev/smd9", "AT 串口设备（模块内部 smd 通道）")
	flag.Parse()

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.Printf("DJOneHub module-service starting (listen=%s at=%s)", *listen, *atPort)

	// 1. AT Manager：复用 server 仓库的完整 AT 协议栈
	mgr, err := modem.New(config.DeviceConfig{
		ID:     "module",
		Name:   "QDC507 Module",
		ATPort: *atPort,
	})
	if err != nil {
		log.Fatalf("modem.New: %v", err)
	}

	if err := mgr.Start(); err != nil {
		log.Fatalf("modem.Start: %v", err)
	}

	// 2. 等 AT 就绪（模块内部串口，几秒内应就绪）
	if !mgr.WaitReady(30 * time.Second) {
		log.Printf("WARN: AT 通道 30 秒未就绪，继续启动（后续请求会失败重试）")
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if imei, err := mgr.QueryIMEI(); err == nil {
			log.Printf("AT 就绪，IMEI=%s", imei)
		} else {
			_ = ctx
			log.Printf("AT 就绪（IMEI 查询失败: %v）", err)
		}
		cancel()
	}

	// 3. 启动 HTTP + WS 服务
	srv := NewServer(mgr, *listen)
	log.Fatal(srv.Run())
}
