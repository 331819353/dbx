// controller 啟動容器控制程式。它掛載 Docker socket，只應放在閘道可達的內部網路。
package main

import (
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"dbxgateway/internal/controller"
)

// env 讀取環境變數，未設定時使用預設值。
func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// number 讀取正數設定，格式錯誤時停止啟動。
func number(key, fallback string) float64 {
	v, err := strconv.ParseFloat(env(key, fallback), 64)
	if err != nil || v <= 0 {
		log.Fatalf("%s 必须是正数", key)
	}
	return v
}

// main 組合設定並開始服務。
func main() {
	s, err := controller.New(controller.Config{
		Socket: env("DOCKER_SOCKET", "/var/run/docker.sock"), Token: os.Getenv("CONTROLLER_TOKEN"),
		Repository: env("DBX_IMAGE_REPOSITORY", "t8y2/dbx"), GatewayContainer: env("GATEWAY_CONTAINER", "dbxgw-gateway"),
		SubnetPrefix: env("WORKSPACE_SUBNET_PREFIX", "10.213"),
		MemoryBytes:  int64(number("WORKSPACE_MEMORY_MB", "1024") * (1 << 20)), NanoCPUs: int64(number("WORKSPACE_CPUS", "2") * 1e9),
	})
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{Addr: env("CONTROLLER_LISTEN", ":9000"), Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}
