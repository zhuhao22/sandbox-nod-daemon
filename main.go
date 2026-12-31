package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// 全局配置（通过 systemd 的 node.env 注入）
type Config struct {
	NodeID                 string
	NodeName               string
	ListenAddr             string
	DockerSocket           string
	TLSCertFile            string
	TLSKeyFile             string
	ClientCAFile           string
	AdvertiseURL           string
	MasterURL              string
	RegisterToken          string
	MaxSandboxes           int
	AgentImage             string
	AllowAgentDockerSocket bool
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
	apiVersion string
	socketPath string
	version    string
}

type dockerVersionInfo struct {
	Version       string `json:"Version"`
	APIVersion    string `json:"ApiVersion"`
	MinAPIVersion string `json:"MinAPIVersion"`
}

type dockerAPIError struct {
	status  int
	message string
}

func (e *dockerAPIError) Error() string {
	return e.message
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
	AutoRemove     bool              `json:"AutoRemove"`
	Binds          []string          `json:"Binds"`
	NanoCPUs       int64             `json:"NanoCpus"`
	Memory         int64             `json:"Memory"`
	MemorySwap     int64             `json:"MemorySwap"`
	NetworkMode    string            `json:"NetworkMode,omitempty"`
	CgroupnsMode   string            `json:"CgroupnsMode,omitempty"`
	IpcMode        string            `json:"IpcMode,omitempty"`
	CapDrop        []string          `json:"CapDrop"`
	SecurityOpt    []string          `json:"SecurityOpt"`
	PidsLimit      int64             `json:"PidsLimit"`
	Init           bool              `json:"Init"`
	ReadonlyRootfs bool              `json:"ReadonlyRootfs"`
	Tmpfs          map[string]string `json:"Tmpfs,omitempty"`
	LogConfig      dockerLogConfig   `json:"LogConfig"`
}

type dockerLogConfig struct {
	Type   string            `json:"Type"`
	Config map[string]string `json:"Config"`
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
	defaultMaxCPUCores    = int64(2)
	defaultMaxMemoryMB    = int64(4096)
	maxCPUCores           = int64(64)
	maxMemoryMB           = int64(65536)
	maxRequestBody        = 16 << 10
	maxSandboxLimit       = 1024
	minDockerAPIVersion   = "1.41"
	maxConcurrentRequests = 32
	retryAfterSeconds     = "5"
)

var hostnamePattern = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*\.?$`)
var imageDigestPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]*@sha256:[a-f0-9]{64}$`)
var apiVersionPattern = regexp.MustCompile(`^([0-9]+)\.([0-9]+)$`)
var engineVersionPattern = regexp.MustCompile(`^([0-9]+)\.([0-9]+)(?:\.[0-9]+)?([+-].*)?$`)
var minDockerEngineVersion = apiVersion{major: 20, minor: 10}

type apiVersion struct {
	major int
	minor int
}

func compareAPIVersions(a, b apiVersion) int {
	if a.major < b.major || (a.major == b.major && a.minor < b.minor) {
		return -1
	}
	if a.major == b.major && a.minor == b.minor {
		return 0
	}
	return 1
}

func parseAPIVersion(version string) (apiVersion, error) {
	matches := apiVersionPattern.FindStringSubmatch(version)
	if matches == nil {
		return apiVersion{}, fmt.Errorf("invalid API version")
	}
	major, err := strconv.Atoi(matches[1])
	if err != nil {
		return apiVersion{}, fmt.Errorf("invalid API version")
	}
	minor, err := strconv.Atoi(matches[2])
	if err != nil {
		return apiVersion{}, fmt.Errorf("invalid API version")
	}
	return apiVersion{major: major, minor: minor}, nil
}

func selectDockerAPIVersion(server, minimum, required string) (string, error) {
	serverVersion, err := parseAPIVersion(server)
	if err != nil {
		return "", fmt.Errorf("invalid Docker API version %q", server)
	}
	requiredVersion, err := parseAPIVersion(required)
	if err != nil {
		return "", fmt.Errorf("invalid required Docker API version %q", required)
	}
	selected := requiredVersion
	if minimum != "" {
		minimumVersion, err := parseAPIVersion(minimum)
		if err != nil {
			return "", fmt.Errorf("invalid minimum Docker API version %q", minimum)
		}
		if compareAPIVersions(minimumVersion, selected) > 0 {
			selected = minimumVersion
		}
	}
	if compareAPIVersions(serverVersion, requiredVersion) < 0 {
		return "", fmt.Errorf("requires Docker API %s or newer; server supports %s", required, server)
	}
	if compareAPIVersions(serverVersion, selected) < 0 {
		return "", fmt.Errorf("server API range does not include a compatible version")
	}
	return fmt.Sprintf("%d.%d", selected.major, selected.minor), nil
}

func supportsDockerEngineVersion(version string) bool {
	matches := engineVersionPattern.FindStringSubmatch(version)
	if matches == nil {
		return false
	}
	major, err := strconv.Atoi(matches[1])
	if err != nil {
		return false
	}
	minor, err := strconv.Atoi(matches[2])
	if err != nil {
		return false
	}
	versionValue := apiVersion{major: major, minor: minor}
	comparison := compareAPIVersions(versionValue, minDockerEngineVersion)
	if comparison < 0 {
		return false
	}
	if comparison == 0 && strings.HasPrefix(strings.ToLower(matches[3]), "-") {
		return false
	}
	return true
}

func isLoopbackHost(host string) bool {
	return strings.EqualFold(host, "localhost") || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback())
}

func validateServiceURL(name, raw string, requireTLS bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%s must be an absolute URL without user info, query, or fragment", name)
	}
	if net.ParseIP(u.Hostname()) == nil && !hostnamePattern.MatchString(u.Hostname()) {
		return fmt.Errorf("%s has an invalid hostname", name)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s must use http or https", name)
	}
	if requireTLS && u.Scheme != "https" && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("%s must use HTTPS unless it points to loopback", name)
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("%s has an invalid port", name)
		}
	}
	return nil
}

func validateConfig(c Config) error {
	if len(c.RegisterToken) < 32 {
		return fmt.Errorf("REGISTER_TOKEN must contain at least 32 characters")
	}
	if !c.AllowAgentDockerSocket {
		return fmt.Errorf("ALLOW_AGENT_DOCKER_SOCKET=true is required because agents need the host Docker socket")
	}
	if strings.TrimSpace(c.NodeID) == "" || len(c.NodeID) > 128 || strings.ContainsAny(c.NodeID, "\r\n\t ") {
		return fmt.Errorf("NODE_ID must be non-empty and contain no whitespace")
	}
	if c.MaxSandboxes < 1 || c.MaxSandboxes > maxSandboxLimit {
		return fmt.Errorf("MAX_SANDBOXES must be between 1 and %d", maxSandboxLimit)
	}
	if !filepath.IsAbs(c.DockerSocket) {
		return fmt.Errorf("DOCKER_SOCKET must be an absolute Unix socket path")
	}
	if len(c.NodeName) > 128 || strings.ContainsAny(c.NodeName, "\r\n") {
		return fmt.Errorf("NODE_NAME must be at most 128 characters without line breaks")
	}
	if strings.TrimSpace(c.AgentImage) == "" || strings.ContainsAny(c.AgentImage, "\r\n\t ") ||
		!imageDigestPattern.MatchString(c.AgentImage) {
		return fmt.Errorf("AGENT_IMAGE must be pinned to an immutable sha256 digest")
	}
	if err := validateServiceURL("MASTER_URL", c.MasterURL, true); err != nil {
		return err
	}
	if err := validateServiceURL("NODE_ADVERTISE_URL", c.AdvertiseURL, true); err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(c.ListenAddr)
	if err != nil {
		return fmt.Errorf("NODE_LISTEN_ADDR must include a host and port")
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return fmt.Errorf("NODE_LISTEN_ADDR has an invalid port")
	}
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		return fmt.Errorf("TLS_CERT_FILE and TLS_KEY_FILE must be configured together")
	}
	if c.ClientCAFile != "" && c.TLSCertFile == "" {
		return fmt.Errorf("CLIENT_CA_FILE requires TLS_CERT_FILE and TLS_KEY_FILE")
	}
	if !isLoopbackHost(host) && c.TLSCertFile == "" {
		return fmt.Errorf("TLS_CERT_FILE and TLS_KEY_FILE are required when NODE_LISTEN_ADDR is not loopback")
	}
	return nil
}

func validWoodpeckerServer(server string) bool {
	host, port, err := net.SplitHostPort(server)
	if err != nil || host == "" {
		return false
	}
	if net.ParseIP(host) == nil && !hostnamePattern.MatchString(host) {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && n <= 65535
}

func newDockerClient() (*dockerClient, error) {
	socket := cfg.DockerSocket
	if host := os.Getenv("DOCKER_HOST"); host != "" {
		if !strings.HasPrefix(host, "unix://") {
			return nil, fmt.Errorf("DOCKER_HOST must use a local Unix socket")
		}
		socket = strings.TrimPrefix(host, "unix://")
	}
	if !filepath.IsAbs(socket) {
		return nil, fmt.Errorf("DOCKER_SOCKET must be an absolute Unix socket path")
	}
	if strings.ContainsAny(socket, ":\r\n\x00") {
		return nil, fmt.Errorf("DOCKER_SOCKET contains unsupported characters")
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	d := &dockerClient{
		httpClient: &http.Client{Transport: transport, Timeout: 10 * time.Second},
		baseURL:    "http://docker",
		socketPath: socket,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data, _, err := d.do(ctx, http.MethodGet, "/version", nil)
	if err != nil {
		return nil, fmt.Errorf("query Docker Engine version: %w", err)
	}
	var info dockerVersionInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, fmt.Errorf("decode Docker Engine version: %w", err)
	}
	if !supportsDockerEngineVersion(info.Version) {
		return nil, fmt.Errorf("Docker Engine %s is unsupported: requires Docker Engine 20.10 or newer", info.Version)
	}
	d.apiVersion, err = selectDockerAPIVersion(info.APIVersion, info.MinAPIVersion, minDockerAPIVersion)
	if err != nil {
		return nil, fmt.Errorf("Docker Engine %s is unsupported: %w", info.Version, err)
	}
	d.version = info.Version
	return d, nil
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
	apiPath := path
	if d.apiVersion != "" {
		apiPath = "/v" + d.apiVersion + path
	}
	req, err := http.NewRequestWithContext(ctx, method, d.baseURL+apiPath, reader)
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
		return data, resp.StatusCode, &dockerAPIError{status: resp.StatusCode, message: message}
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

func loadConfig() error {
	maxJobs, err := strconv.Atoi(getEnv("MAX_SANDBOXES", "4"))
	if err != nil || maxJobs < 1 {
		return fmt.Errorf("MAX_SANDBOXES must be a positive integer")
	}
	cfg = Config{
		NodeID:                 getEnv("NODE_ID", "node-default"),
		NodeName:               getEnv("NODE_NAME", "sandbox-node"),
		ListenAddr:             getEnv("NODE_LISTEN_ADDR", "127.0.0.1:9090"),
		DockerSocket:           getEnv("DOCKER_SOCKET", "/var/run/docker.sock"),
		TLSCertFile:            getEnv("TLS_CERT_FILE", ""),
		TLSKeyFile:             getEnv("TLS_KEY_FILE", ""),
		ClientCAFile:           getEnv("CLIENT_CA_FILE", ""),
		AdvertiseURL:           getEnv("NODE_ADVERTISE_URL", "http://127.0.0.1:9090"),
		MasterURL:              strings.TrimRight(getEnv("MASTER_URL", "http://127.0.0.1:80"), "/"),
		RegisterToken:          getEnv("REGISTER_TOKEN", ""),
		MaxSandboxes:           maxJobs,
		AgentImage:             getEnv("AGENT_IMAGE", ""),
		AllowAgentDockerSocket: getEnv("ALLOW_AGENT_DOCKER_SOCKET", "") == "true",
	}
	return validateConfig(cfg)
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

func writeCapacityUnavailable(w http.ResponseWriter) {
	writeRetryableUnavailable(w, "maximum sandbox capacity reached")
}

func writeRetryableUnavailable(w http.ResponseWriter, message string) {
	w.Header().Set("Retry-After", retryAfterSeconds)
	writeJSONError(w, http.StatusServiceUnavailable, message)
}

// 鉴权中间件：校验 Java 主控请求头中的 Token
func authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		provided := r.Header.Get("X-Node-Token")
		if len(cfg.RegisterToken) < 32 || len(provided) != len(cfg.RegisterToken) ||
			subtle.ConstantTimeCompare([]byte(provided), []byte(cfg.RegisterToken)) != 1 {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func limitMiddleware(slots chan struct{}, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
			next.ServeHTTP(w, r)
		default:
			log.Printf("[HTTP] Request capacity reached | Method=%s | Path=%s | RetryAfter=%s", r.Method, r.URL.Path, retryAfterSeconds)
			writeRetryableUnavailable(w, "server is busy")
		}
	})
}

// POST /sandbox/spawn : 创建专属隔离网络并拉起一次性 Agent 沙箱
func handleSpawn(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "content type must be application/json")
		return
	}
	defer r.Body.Close()
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var req SpawnRequest
	if err := decoder.Decode(&req); err != nil || req.BuildID == "" {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if !buildIDPattern.MatchString(req.BuildID) {
		writeJSONError(w, http.StatusBadRequest, "invalid build_id")
		return
	}
	if !validWoodpeckerServer(req.WPServer) {
		writeJSONError(w, http.StatusBadRequest, "invalid wp_server")
		return
	}
	if len(req.AgentSecret) < 1 || len(req.AgentSecret) > 4096 {
		writeJSONError(w, http.StatusBadRequest, "invalid agent_secret")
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

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	active, err := dockerCli.containerList(ctx, false, map[string]string{"managed_by": "yunxiao-sandbox"})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to count active sandboxes")
		return
	}
	if len(active) >= cfg.MaxSandboxes {
		log.Printf("[Spawn] Sandbox capacity reached | BuildID=%s | ActiveSandboxes=%d | MaxSandboxes=%d | RetryAfter=%s", req.BuildID, len(active), cfg.MaxSandboxes, retryAfterSeconds)
		writeCapacityUnavailable(w)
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
		log.Printf("[Spawn] Network create failed | BuildID=%s | Error=%v", req.BuildID, err)
		writeJSONError(w, http.StatusInternalServerError, "failed to create sandbox network")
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
			"TMPDIR=/tmp",
			"HOME=/tmp",
			"XDG_CACHE_HOME=/tmp/.cache",
		},
		HostConfig: dockerHostConfig{
			AutoRemove:     true,
			Binds:          []string{dockerCli.socketPath + ":/var/run/docker.sock"},
			NanoCPUs:       req.MaxCPUCores * 1e9,
			Memory:         req.MaxMemoryMB * 1024 * 1024,
			MemorySwap:     req.MaxMemoryMB * 1024 * 1024,
			NetworkMode:    netName,
			CgroupnsMode:   "private",
			IpcMode:        "private",
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			PidsLimit:      512,
			Init:           true,
			ReadonlyRootfs: true,
			Tmpfs:          map[string]string{"/tmp": "rw,noexec,nosuid,size=64m"},
			LogConfig: dockerLogConfig{
				Type:   "json-file",
				Config: map[string]string{"max-size": "10m", "max-file": "3"},
			},
		},
	}

	resp, err := dockerCli.containerCreate(ctx, cConfig, fmt.Sprintf("wp-agent-%s", req.BuildID))
	if err != nil {
		if cleanupErr := cleanupBuildResources(req.BuildID); cleanupErr != nil {
			log.Printf("[Spawn] Cleanup after create failure failed | BuildID=%s | Error=%v", req.BuildID, cleanupErr)
		}
		log.Printf("[Spawn] Container create failed | BuildID=%s | Error=%v", req.BuildID, err)
		writeJSONError(w, http.StatusInternalServerError, "failed to create sandbox agent")
		return
	}

	if err := dockerCli.containerStart(ctx, resp.ID); err != nil {
		if cleanupErr := cleanupBuildResources(req.BuildID); cleanupErr != nil {
			log.Printf("[Spawn] Cleanup after start failure failed | BuildID=%s | Error=%v", req.BuildID, cleanupErr)
		}
		log.Printf("[Spawn] Container start failed | BuildID=%s | Error=%v", req.BuildID, err)
		writeJSONError(w, http.StatusInternalServerError, "failed to start sandbox agent")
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
	if err := cleanupBuildResources(buildID); err != nil {
		log.Printf("[Destroy] Sandbox cleanup failed | BuildID=%s | Error=%v", buildID, err)
		writeJSONError(w, http.StatusInternalServerError, "failed to fully clean up sandbox resources")
		return
	}
	log.Printf("[Destroy] 沙箱已回收 | BuildID=%s", buildID)
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"destroyed"}`))
}

// 彻底清理指定 BuildID 的所有容器、卷和网络
func cleanupBuildResources(buildID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var cleanupErrors []error
	containers, err := dockerCli.containerList(ctx, true, map[string]string{
		"build_id":   buildID,
		"managed_by": "yunxiao-sandbox",
	})
	if err != nil {
		cleanupErrors = append(cleanupErrors, fmt.Errorf("list containers: %w", err))
	} else {
		for _, c := range containers {
			if err := dockerCli.containerRemove(ctx, c.ID); err != nil && !isDockerNotFound(err) {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("remove container %s: %w", c.ID, err))
			}
		}
	}

	vols, err := dockerCli.volumeList(ctx, map[string]string{
		"build_id":   buildID,
		"managed_by": "yunxiao-sandbox",
	})
	if err != nil {
		cleanupErrors = append(cleanupErrors, fmt.Errorf("list volumes: %w", err))
	} else {
		for _, v := range vols {
			if err := dockerCli.volumeRemove(ctx, v.Name); err != nil && !isDockerNotFound(err) {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("remove volume %s: %w", v.Name, err))
			}
		}
	}

	if err := dockerCli.networkRemove(ctx, fmt.Sprintf("sandbox-net-%s", buildID)); err != nil && !isDockerNotFound(err) {
		cleanupErrors = append(cleanupErrors, fmt.Errorf("remove network: %w", err))
	}
	return errors.Join(cleanupErrors...)
}

func isDockerNotFound(err error) bool {
	var apiErr *dockerAPIError
	return errors.As(err, &apiErr) && apiErr.status == http.StatusNotFound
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
		if err != nil {
			log.Printf("[Heartbeat] 无法读取活动沙箱: %v", err)
			continue
		}
		activeCount = len(containers)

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
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			log.Printf("[Heartbeat] 主控返回 HTTP %d", resp.StatusCode)
		}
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
			if !buildIDPattern.MatchString(buildID) {
				continue
			}
			if createdAt, err := strconv.ParseInt(createdStr, 10, 64); err == nil && buildID != "" {
				if now-createdAt > 7200 { // 超过 2 小时强制回收
					log.Printf("[Reaper] 发现超时孤儿沙箱，执行兜底回收 | BuildID=%s", buildID)
					sandboxMu.Lock()
					if err := cleanupBuildResources(buildID); err != nil {
						log.Printf("[Reaper] Cleanup failed | BuildID=%s | Error=%v", buildID, err)
					}
					sandboxMu.Unlock()
				}
			}
		}
	}
}

func main() {
	if err := loadConfig(); err != nil {
		log.Fatalf("配置无效: %v", err)
	}

	var err error
	dockerCli, err = newDockerClient()
	if err != nil {
		log.Fatalf("初始化 Docker 客户端失败: %v", err)
	}

	go startHeartbeatLoop()
	go startOrphanReaperLoop()

	mux := http.NewServeMux()
	requestSlots := make(chan struct{}, maxConcurrentRequests)
	mux.Handle("/sandbox/spawn", limitMiddleware(requestSlots, http.HandlerFunc(authMiddleware(handleSpawn))))
	mux.Handle("/sandbox/destroy", limitMiddleware(requestSlots, http.HandlerFunc(authMiddleware(handleDestroy))))

	log.Printf("沙箱节点守护进程已启动 | NodeID=%s | Listen=%s | Master=%s", cfg.NodeID, cfg.ListenAddr, cfg.MasterURL)
	log.Printf("SECURITY WARNING: Woodpecker agents have host Docker socket access; only run trusted builds")
	log.Printf("Docker Engine=%s | Docker API=%s", dockerCli.version, dockerCli.apiVersion)
	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           mux,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      45 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	if cfg.ClientCAFile != "" {
		caPEM, err := os.ReadFile(cfg.ClientCAFile)
		if err != nil {
			log.Fatalf("读取 CLIENT_CA_FILE 失败: %v", err)
		}
		clientCAs := x509.NewCertPool()
		if !clientCAs.AppendCertsFromPEM(caPEM) {
			log.Fatalf("CLIENT_CA_FILE 不包含有效的 CA 证书")
		}
		server.TLSConfig.ClientAuth = tls.RequireAndVerifyClientCert
		server.TLSConfig.ClientCAs = clientCAs
	}
	shutdownCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-shutdownCtx.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			log.Printf("HTTP 服务优雅关闭失败: %v", err)
		}
	}()
	if cfg.TLSCertFile != "" {
		err = server.ListenAndServeTLS(cfg.TLSCertFile, cfg.TLSKeyFile)
	} else {
		err = server.ListenAndServe()
	}
	if err != nil && err != http.ErrServerClosed {
		log.Fatalf("HTTP 服务异常退出: %v", err)
	}
}
