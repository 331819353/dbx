// gateway 啟動對外的登入閘道、權限申請頁與工作區代理。
package main

import (
	"context"
	"log"
	"os/signal"
	"syscall"

	"dbxgateway/internal/gateway"
)

// main 載入設定並運行到收到停止訊號。
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cfg, err := gateway.LoadConfig()
	if err != nil {
		log.Fatal(err)
	}
	if err := gateway.Run(ctx, cfg); err != nil {
		log.Fatal(err)
	}
}
