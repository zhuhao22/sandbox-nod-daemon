package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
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

type dockerClient struct {
	httpClient *http.Client
	baseURL    string
}

type dockerContainer struct {
	ID     string            `json:"Id"`
	Labels map[string]string `json:"Labels"`
}

type dockerContainerCreateResponse struct {
	ID       string   `json:"Id"`
	Warnings []string `json:"Warnings"`
}

type dockerHostConfig struct {
	AutoRemove  bool     `json:"AutoRemove"`
	Binds       []string `json:"Binds"`
	NanoCPUs    int64    `json:"NanoCpus"`
	Memory      int64    `json:"Memory"`
	NetworkMode string   `json:"NetworkMode,omitempty"`
}

type dockerCreateConfig struct {
	Image      string            `json:"Image"`
	Labels     map[string]string `json:"Labels"`
	Env        []string          `json:"Env"`
	HostConfig dockerHostConfig  `json:"HostConfig"`
}

var (
	cfg       Config
	dockerCli *dockerClient
	sandboxMu sync.Mutex
)

var buildIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

const (
	defaultMaxCPUCores = int64(2)
	defaultMaxMemoryMB = int64(4096)
	maxCPUCores        = int64(64)
	maxMemoryMB        = int64(65536)
)

func newDockerClient() (*dockerClient, error) {
	socket := "/var/run/docker.sock"
	baseURL := "http://docker"
	var transport *http.Transport
	if host := os.Getenv("DOCKER_HOST"); strings.HasPrefix(host, "unix://") {
		socket = strings.TrimPrefix(host, "unix://")
		transport = &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		}
	} else if host := os.Getenv("DOCKER_HOST"); strings.HasPrefix(host, "tcp://") {
		baseURL = "http://" + strings.TrimPrefix(host, "tcp://")
		transport = &http.Transport{}
	} else {
		transport = &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		}
	}
	return &dockerClient{
		httpClient: &http.Client{Transport: transport, Timeout: 30 * time.Second},
		baseURL:    baseURL,
	}, nil
}

func (d *dockerClient) do(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, d.baseURL+path, reader)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		message := strings.TrimSpace(string(data))
		if message == "" {
			message = resp.Status
		}
		return data, resp.StatusCode, fmt.Errorf("%s", message)
	}
	return data, resp.StatusCode, nil
}

func (d *dockerClient) networkCreate(ctx context.Context, name string, labels map[string]string) error {
	body := map[string]any{"Name": name, "Driver": "bridge", "Labels": labels}
	_, _, err := d.do(ctx, http.MethodPost, "/networks/create", body)
	return err
}

func (d *dockerClient) networkRemove(ctx context.Context, name string) error {
	_, _, err := d.do(ctx, http.MethodDelete, "/networks/"+url.PathEscape(name), nil)
	return err
}

func (d *dockerClient) containerCreate(ctx context.Context, config dockerCreateConfig, name string) (*dockerContainerCreateResponse, error) {
	path := "/containers/create"
	if name != "" {
		path += "?name=" + url.QueryEscape(name)
	}
	data, _, err := d.do(ctx, http.MethodPost, path, config)
	if err != nil {
		return nil, err
	}
	var response dockerContainerCreateResponse
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (d *dockerClient) containerStart(ctx context.Context, id string) error {
	_, _, err := d.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil)
	return err
}

func (d *dockerClient) containerList(ctx context.Context, all bool, labels map[string]string) ([]dockerContainer, error) {
	path := "/containers/json?"
	params := url.Values{}
	if all {
		params.Set("all", "1")
	}
	if len(labels) > 0 {
		filtersJSON, _ := json.Marshal(map[string][]string{
			"label": dockerLabelValues(labels),
		})
		params.Set("filters", string(filtersJSON))
	}
	path += params.Encode()
	data, _, err := d.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var containers []dockerContainer
	if err := json.Unmarshal(data, &containers); err != nil {
		return nil, err
	}
	return containers, nil
}

func dockerLabelValues(labels map[string]string) []string {
	values := make([]string, 0, len(labels))
	for key, value := range labels {
		values = append(values, key+"="+value)
	}
	return values
}

func (d *dockerClient) containerRemove(ctx context.Context, id string) error {
	_, _, err := d.do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id)+"?force=1&v=1", nil)
	return err
}

type dockerVolume struct {
	Name string `json:"Name"`
}

func (d *dockerClient) volumeList(ctx context.Context, labels map[string]string) ([]dockerVolume, error) {
	path := "/volumes"
	if len(labels) > 0 {
		filtersJSON, _ := json.Marshal(map[string][]string{
			"label": dockerLabelValues(labels),
		})
		path += "?filters=" + url.QueryEscape(string(filtersJSON))
	}
	data, _, err := d.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var response struct {
		Volumes []dockerVolume `json:"Volumes"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, err
	}
	return response.Volumes, nil
}

func (d *dockerClient) volumeRemove(ctx context.Context, name string) error {
	_, _, err := d.do(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(name)+"?force=1", nil)
	return err
}

func loadConfig() {
	maxJobs, _ := strconv.Atoi(getEnv("MAX_SANDBOXES", "4"))
	if maxJobs < 1 {
		maxJobs = 4
	}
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

func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// 鉴权中间件：校验 Java 主控请求头中的 Token
func authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if cfg.RegisterToken != "" && r.Header.Get("X-Node-Token") != cfg.RegisterToken {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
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
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if !buildIDPattern.MatchString(req.BuildID) {
		writeJSONError(w, http.StatusBadRequest, "invalid build_id")
		return
	}
	if req.MaxCPUCores == 0 {
		req.MaxCPUCores = defaultMaxCPUCores
	}
	if req.MaxMemoryMB == 0 {
		req.MaxMemoryMB = defaultMaxMemoryMB
	}
	if req.MaxCPUCores < 0 || req.MaxCPUCores > maxCPUCores {
		writeJSONError(w, http.StatusBadRequest, "max_cpu_cores must be between 1 and 64")
		return
	}
	if req.MaxMemoryMB < 0 || req.MaxMemoryMB > maxMemoryMB {
		writeJSONError(w, http.StatusBadRequest, "max_memory_mb must be between 1 and 65536")
		return
	}

	sandboxMu.Lock()
	defer sandboxMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	active, err := dockerCli.containerList(ctx, false, map[string]string{"managed_by": "yunxiao-sandbox"})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to count active sandboxes")
		return
	}
	if len(active) >= cfg.MaxSandboxes {
		writeJSONError(w, http.StatusConflict, "maximum sandbox capacity reached")
		return
	}

	netName := fmt.Sprintf("sandbox-net-%s", req.BuildID)
	targetLabel := fmt.Sprintf("%s-%s", cfg.NodeID, req.BuildID)
	labels := map[string]string{
		"managed_by": "yunxiao-sandbox",
		"build_id":   req.BuildID,
		"created_at": strconv.FormatInt(time.Now().Unix(), 10),
	}

	// 1. 创建专属 Bridge 隔离网络
	if err := dockerCli.networkCreate(ctx, netName, labels); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("network create: %v", err))
		return
	}

	cConfig := dockerCreateConfig{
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
		HostConfig: dockerHostConfig{
			AutoRemove:  true,
			Binds:       []string{"/var/run/docker.sock:/var/run/docker.sock"},
			NanoCPUs:    req.MaxCPUCores * 1e9,
			Memory:      req.MaxMemoryMB * 1024 * 1024,
			NetworkMode: netName,
		},
	}

	resp, err := dockerCli.containerCreate(ctx, cConfig, fmt.Sprintf("wp-agent-%s", req.BuildID))
	if err != nil {
		cleanupBuildResources(req.BuildID)
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("container create: %v", err))
		return
	}

	if err := dockerCli.containerStart(ctx, resp.ID); err != nil {
		cleanupBuildResources(req.BuildID)
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("container start: %v", err))
		return
	}

	log.Printf("[Spawn] 沙箱已启动 | BuildID=%s | ContainerID=%s", req.BuildID, resp.ID)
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
		writeJSONError(w, http.StatusBadRequest, "build_id required")
		return
	}
	if !buildIDPattern.MatchString(buildID) {
		writeJSONError(w, http.StatusBadRequest, "invalid build_id")
		return
	}
	sandboxMu.Lock()
	defer sandboxMu.Unlock()
	cleanupBuildResources(buildID)
	log.Printf("[Destroy] 沙箱已回收 | BuildID=%s", buildID)
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"destroyed"}`))
}

// 彻底清理指定 BuildID 的所有容器、卷和网络
func cleanupBuildResources(buildID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	containers, _ := dockerCli.containerList(ctx, true, map[string]string{
		"build_id":   buildID,
		"managed_by": "yunxiao-sandbox",
	})
	for _, c := range containers {
		_ = dockerCli.containerRemove(ctx, c.ID)
	}

	vols, _ := dockerCli.volumeList(ctx, map[string]string{
		"build_id":   buildID,
		"managed_by": "yunxiao-sandbox",
	})
	for _, v := range vols {
		_ = dockerCli.volumeRemove(ctx, v.Name)
	}

	_ = dockerCli.networkRemove(ctx, fmt.Sprintf("sandbox-net-%s", buildID))
}

// 后台协程 1：每 5 秒向 Java 主控中心上报心跳与当前并发数
func startHeartbeatLoop() {
	httpClient := &http.Client{Timeout: 4 * time.Second}
	ticker := time.NewTicker(5 * time.Second)
	for range ticker.C {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		containers, err := dockerCli.containerList(ctx, false, map[string]string{"managed_by": "yunxiao-sandbox"})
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

		req, err := http.NewRequest(http.MethodPost, cfg.MasterURL+"/api/nodes/heartbeat", bytes.NewBuffer(payload))
		if err != nil {
			log.Printf("[Heartbeat] 创建上报请求失败: %v", err)
			continue
		}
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
		containers, err := dockerCli.containerList(ctx, true, map[string]string{"managed_by": "yunxiao-sandbox"})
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
					sandboxMu.Lock()
					cleanupBuildResources(buildID)
					sandboxMu.Unlock()
				}
			}
		}
	}
}

func main() {
	loadConfig()

	var err error
	dockerCli, err = newDockerClient()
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
