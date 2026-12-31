package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com"
	"github.com"
	"github.com"
	"github.com"
	"github.com"
	"github.com"
)

// 全局配置（通过 systemd 的 node.env 注入）
type Config struct {
	NodeID        string
	NodeName      string
	ListenAddr    string
	AdvertiseURL  string
	MasterURL     string
	RegisterToken string
	MaxSandboxes  int
	AgentImage    string
}

// 主控下发的沙箱拉起请求
type SpawnRequest struct {
	BuildID     string `json:"build_id"`
	WPServer    string `json:"wp_server"`    // 如: 192.168.1.10:9000
	AgentSecret string `json:"agent_secret"` // Woodpecker 通信密钥
	MaxCPUCores int64  `json:"max_cpu_cores"`
	MaxMemoryMB int64  `json:"max_memory_mb"`
}

// 上报给 Java 主控的心跳结构
type HeartbeatPayload struct {
	NodeID          string `json:"node_id"`
	Name            string `json:"name"`
	Endpoint        string `json:"endpoint"`
	CPUCores        int    `json:"cpu_cores"`
	ActiveSandboxes int    `json:"active_sandboxes"`
	MaxSandboxes    int    `json:"max_sandboxes"`
}

var (
	cfg       Config
	dockerCli *client.Client
)

func loadConfig() {
	maxJobs, _ := strconv.Atoi(getEnv("MAX_SANDBOXES", "4"))
	cfg = Config{
		NodeID:        getEnv("NODE_ID", "node-default"),
		NodeName:      getEnv("NODE_NAME", "sandbox-node"),
		ListenAddr:    getEnv("NODE_LISTEN_ADDR", "0.0.0.0:9090"),
		AdvertiseURL:  getEnv("NODE_ADVERTISE_URL", "http://127.0.0.1:9090"),
		MasterURL:     strings.TrimRight(getEnv("MASTER_URL", "http://127.0.0.1:80"), "/"),
		RegisterToken: getEnv("REGISTER_TOKEN", ""),
		MaxSandboxes:  maxJobs,
		AgentImage:    getEnv("AGENT_IMAGE", "woodpeckerci/woodpecker-agent:v3.21.0"),
	}
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// 鉴权中间件：校验 Java 主控请求头中的 Token
func authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if cfg.RegisterToken != "" && r.Header.Get("X-Node-Token") != cfg.RegisterToken {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// POST /sandbox/spawn : 创建专属隔离网络并拉起一次性 Agent 沙箱
func handleSpawn(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req SpawnRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.BuildID == "" {
		http.Error(w, `{"error":"invalid request"}`, http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	netName := fmt.Sprintf("sandbox-net-%s", req.BuildID)
	targetLabel := fmt.Sprintf("%s-%s", cfg.NodeID, req.BuildID)
	labels := map[string]string{
		"managed_by": "yunxiao-sandbox",
		"build_id":   req.BuildID,
		"created_at": strconv.FormatInt(time.Now().Unix(), 10),
	}

	// 1. 创建专属 Bridge 隔离网络
	if _, err := dockerCli.NetworkCreate(ctx, netName, types.NetworkCreate{
		Driver: "bridge",
		Labels: labels,
	}); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"network create: %v"}`, err), http.StatusInternalServerError)
		return
	}

	// 2. 配置临时 Agent 容器（单任务退出 + 精准标签路由 + 资源硬限额）
	if req.MaxCPUCores <= 0 {
		req.MaxCPUCores = 2
	}
	if req.MaxMemoryMB <= 0 {
		req.MaxMemoryMB = 4096
	}

	cConfig := &container.Config{
		Image:  cfg.AgentImage,
		Labels: labels,
		Env: []string{
			fmt.Sprintf("WOODPECKER_SERVER=%s", req.WPServer),
			fmt.Sprintf("WOODPECKER_AGENT_SECRET=%s", req.AgentSecret),
			"WOODPECKER_MAX_WORKFLOWS=1",
			"WOODPECKER_TIMEOUT=60s",
			fmt.Sprintf("WOODPECKER_BACKEND_DOCKER_NETWORK=%s", netName),
			fmt.Sprintf("WOODPECKER_AGENT_LABELS=node_target=%s", targetLabel),
		},
	}
	hConfig := &container.HostConfig{
		AutoRemove: true,
		Binds:      []string{"/var/run/docker.sock:/var/run/docker.sock"},
		Resources: container.Resources{
			NanoCPUs: req.MaxCPUCores * 1e9,
			Memory:   req.MaxMemoryMB * 1024 * 1024,
		},
	}
	nConfig := &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{netName: {}},
	}

	resp, err := dockerCli.ContainerCreate(ctx, cConfig, hConfig, nConfig, nil, fmt.Sprintf("wp-agent-%s", req.BuildID))
	if err != nil {
		cleanupBuildResources(req.BuildID)
		http.Error(w, fmt.Sprintf(`{"error":"container create: %v"}`, err), http.StatusInternalServerError)
		return
	}

	if err := dockerCli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		cleanupBuildResources(req.BuildID)
		http.Error(w, fmt.Sprintf(`{"error":"container start: %v"}`, err), http.StatusInternalServerError)
		return
	}

	log.Printf("[Spawn] 沙箱已启动 | BuildID=%s | ContainerID=%s", req.BuildID, resp.ID[:12])
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"spawned"}`))
}

// DELETE /sandbox/destroy?build_id=xxx : 构建结束瞬间彻底销毁关联容器、卷与隔离网络
func handleDestroy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	buildID := r.URL.Query().Get("build_id")
	if buildID == "" {
		http.Error(w, `{"error":"build_id required"}`, http.StatusBadRequest)
		return
	}
	cleanupBuildResources(buildID)
	log.Printf("[Destroy] 沙箱已回收 | BuildID=%s", buildID)
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"destroyed"}`))
}

// 彻底清理指定 BuildID 的所有容器、卷和网络
func cleanupBuildResources(buildID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	f := filters.NewArgs()
	f.Add("label", fmt.Sprintf("build_id=%s", buildID))

	containers, _ := dockerCli.ContainerList(ctx, container.ListOptions{All: true, Filters: f})
	for _, c := range containers {
		_ = dockerCli.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	}

	vols, _ := dockerCli.VolumeList(ctx, volume.ListOptions{Filters: f})
	for _, v := range vols.Volumes {
		_ = dockerCli.VolumeRemove(ctx, v.Name, true)
	}

	_ = dockerCli.NetworkRemove(ctx, fmt.Sprintf("sandbox-net-%s", buildID))
}

// 后台协程 1：每 5 秒向 Java 主控中心上报心跳与当前并发数
func startHeartbeatLoop() {
	httpClient := &http.Client{Timeout: 4 * time.Second}
	ticker := time.NewTicker(5 * time.Second)
	for range ticker.C {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		f := filters.NewArgs()
		f.Add("label", "managed_by=yunxiao-sandbox")
		containers, err := dockerCli.ContainerList(ctx, container.ListOptions{Filters: f})
		cancel()

		activeCount := 0
		if err == nil {
			activeCount = len(containers)
		}

		payload, _ := json.Marshal(HeartbeatPayload{
			NodeID:          cfg.NodeID,
			Name:            cfg.NodeName,
			Endpoint:        cfg.AdvertiseURL,
			CPUCores:        runtime.NumCPU(),
			ActiveSandboxes: activeCount,
			MaxSandboxes:    cfg.MaxSandboxes,
		})

		req, _ := http.NewRequest(http.MethodPost, cfg.MasterURL+"/api/nodes/heartbeat", bytes.NewBuffer(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Node-Token", cfg.RegisterToken)

		resp, err := httpClient.Do(req)
		if err != nil {
			log.Printf("[Heartbeat] 上报主控失败: %v", err)
			continue
		}
		resp.Body.Close()
	}
}

// 后台协程 2：孤儿沙箱巡检（自动清理存活超过 2 小时的异常残留资源）
func startOrphanReaperLoop() {
	ticker := time.NewTicker(1 * time.Minute)
	for range ticker.C {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		f := filters.NewArgs()
		f.Add("label", "managed_by=yunxiao-sandbox")
		containers, err := dockerCli.ContainerList(ctx, container.ListOptions{All: true, Filters: f})
		cancel()
		if err != nil {
			continue
		}

		now := time.Now().Unix()
		for _, c := range containers {
			createdStr := c.Labels["created_at"]
			buildID := c.Labels["build_id"]
			if createdAt, err := strconv.ParseInt(createdStr, 10, 64); err == nil && buildID != "" {
				if now-createdAt > 7200 { // 超过 2 小时强制回收
					log.Printf("[Reaper] 发现超时孤儿沙箱，执行兜底回收 | BuildID=%s", buildID)
					cleanupBuildResources(buildID)
				}
			}
		}
	}
}

func main() {
	loadConfig()

	var err error
	dockerCli, err = client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		log.Fatalf("初始化 Docker 客户端失败: %v", err)
	}

	go startHeartbeatLoop()
	go startOrphanReaperLoop()

	mux := http.NewServeMux()
	mux.HandleFunc("/sandbox/spawn", authMiddleware(handleSpawn))
	mux.HandleFunc("/sandbox/destroy", authMiddleware(handleDestroy))

	log.Printf("沙箱节点守护进程已启动 | NodeID=%s | Listen=%s | Master=%s", cfg.NodeID, cfg.ListenAddr, cfg.MasterURL)
	if err := http.ListenAndServe(cfg.ListenAddr, mux); err != nil {
		log.Fatalf("HTTP 服务异常退出: %v", err)
	}
}
