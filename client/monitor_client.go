package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/fsnotify/fsnotify"
)

const (
	ConfigFile          = "monitor_client.toml"
	DefaultPollInterval = 60
	DefaultAPIEndpoint  = "http://192.168.1.226:8080/api/status"
)

type Config struct {
	Agent     AgentConfig `toml:"agent"`
	Resources []Resource  `toml:"resources"`
}

type AgentConfig struct {
	CompanyID     string `toml:"company_id"`
	APIEndpoint   string `toml:"api_endpoint"`
	APIKey        string `toml:"api_key"`
	PollInterval  int    `toml:"poll_interval"`
	ExpireTimeout int    `toml:"expire_timeout"`
}

type Resource struct {
	Name         string `toml:"name"`
	ResourceType string `toml:"type"`
	Target       string `toml:"target"`
	Timeout      int    `toml:"timeout"`
}

type StatusReport struct {
	CompanyID     string           `json:"company_id"`
	Timestamp     string           `json:"timestamp"`
	ExpireTimeout int              `json:"expire_timeout"`
	AgentStatus   string           `json:"agent_status"`
	Resources     []ResourceStatus `json:"resources"`
}

type ResourceStatus struct {
	Name           string `json:"name"`
	ResourceType   string `json:"resource_type"`
	Target         string `json:"target"`
	Status         string `json:"status"`
	Message        string `json:"message"`
	ResponseTimeMs *int64 `json:"response_time_ms,omitempty"`
}

var (
	configMutex   sync.RWMutex
	currentConfig Config
)

func getHostname() string {
	hostname, err := os.Hostname()
	if err != nil {
		return "unknown-host"
	}
	return hostname
}

func loadConfig() Config {
	if _, err := os.Stat(ConfigFile); os.IsNotExist(err) {
		log.Println("No config file found. Using defaults (reporting self-status only).")
		return Config{
			Agent: AgentConfig{
				CompanyID:    getHostname(),
				APIEndpoint:  DefaultAPIEndpoint,
				APIKey:       "default-key",
				PollInterval: DefaultPollInterval,
			},
			Resources: []Resource{},
		}
	}

	var config Config
	if _, err := toml.DecodeFile(ConfigFile, &config); err != nil {
		log.Printf("Error parsing config: %v. Using defaults.", err)
		return Config{
			Agent: AgentConfig{
				CompanyID:    getHostname(),
				APIEndpoint:  DefaultAPIEndpoint,
				APIKey:       "default-key",
				PollInterval: DefaultPollInterval,
			},
			Resources: []Resource{},
		}
	}

	// Set defaults for missing fields
	if config.Agent.CompanyID == "" {
		config.Agent.CompanyID = getHostname()
	}
	if config.Agent.APIEndpoint == "" {
		config.Agent.APIEndpoint = DefaultAPIEndpoint
	}
	if config.Agent.APIKey == "" {
		config.Agent.APIKey = "default-key"
	}
	if config.Agent.PollInterval == 0 {
		config.Agent.PollInterval = DefaultPollInterval
	}
	if config.Agent.ExpireTimeout == 0 {
		// Default to 3x poll interval
		config.Agent.ExpireTimeout = config.Agent.PollInterval * 3
	}

	for i := range config.Resources {
		if config.Resources[i].Timeout == 0 {
			config.Resources[i].Timeout = 5
		}
	}

	log.Printf("Loaded config from %s", ConfigFile)
	return config
}

func checkPing(target string, timeout int) ResourceStatus {
	start := time.Now()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("ping", "-n", "1", "-w", fmt.Sprintf("%d", timeout*1000), target)
	} else {
		cmd = exec.Command("ping", "-c", "1", "-W", fmt.Sprintf("%d", timeout), target)
	}

	err := cmd.Run()
	elapsed := time.Since(start).Milliseconds()

	if err == nil {
		return ResourceStatus{
			Name:           target,
			ResourceType:   "ping",
			Target:         target,
			Status:         "up",
			Message:        "Ping successful",
			ResponseTimeMs: &elapsed,
		}
	}

	return ResourceStatus{
		Name:           target,
		ResourceType:   "ping",
		Target:         target,
		Status:         "down",
		Message:        "Ping failed or timed out",
		ResponseTimeMs: nil,
	}
}

func checkHTTP(target string, timeout int) ResourceStatus {
	start := time.Now()
	client := &http.Client{
		Timeout: time.Duration(timeout) * time.Second,
	}

	resp, err := client.Get(target)
	elapsed := time.Since(start).Milliseconds()

	if err != nil {
		return ResourceStatus{
			Name:           target,
			ResourceType:   "http",
			Target:         target,
			Status:         "down",
			Message:        fmt.Sprintf("Connection failed: %v", err),
			ResponseTimeMs: nil,
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return ResourceStatus{
			Name:           target,
			ResourceType:   "http",
			Target:         target,
			Status:         "up",
			Message:        fmt.Sprintf("HTTP %d OK", resp.StatusCode),
			ResponseTimeMs: &elapsed,
		}
	}

	return ResourceStatus{
		Name:           target,
		ResourceType:   "http",
		Target:         target,
		Status:         "degraded",
		Message:        fmt.Sprintf("HTTP %d", resp.StatusCode),
		ResponseTimeMs: &elapsed,
	}
}

func checkTCP(target string, timeout int) ResourceStatus {
	start := time.Now()

	conn, err := net.DialTimeout("tcp", target, time.Duration(timeout)*time.Second)
	elapsed := time.Since(start).Milliseconds()

	if err != nil {
		return ResourceStatus{
			Name:           target,
			ResourceType:   "tcp",
			Target:         target,
			Status:         "down",
			Message:        "TCP connection failed or timed out",
			ResponseTimeMs: nil,
		}
	}
	conn.Close()

	return ResourceStatus{
		Name:           target,
		ResourceType:   "tcp",
		Target:         target,
		Status:         "up",
		Message:        "TCP connection successful",
		ResponseTimeMs: &elapsed,
	}
}

func checkResource(resource Resource) ResourceStatus {
	switch resource.ResourceType {
	case "ping":
		return checkPing(resource.Target, resource.Timeout)
	case "http", "https":
		return checkHTTP(resource.Target, resource.Timeout)
	case "tcp":
		return checkTCP(resource.Target, resource.Timeout)
	default:
		return ResourceStatus{
			Name:           resource.Name,
			ResourceType:   resource.ResourceType,
			Target:         resource.Target,
			Status:         "unknown",
			Message:        fmt.Sprintf("Unknown resource type: %s", resource.ResourceType),
			ResponseTimeMs: nil,
		}
	}
}

func pollAndReport(config Config) {
	var resourceStatuses []ResourceStatus

	for _, resource := range config.Resources {
		status := checkResource(resource)
		log.Printf("  %s [%s]: %s", resource.Name, resource.ResourceType, status.Status)
		resourceStatuses = append(resourceStatuses, status)
	}

	report := StatusReport{
		CompanyID:     config.Agent.CompanyID,
		Timestamp:     time.Now().UTC().Format(time.RFC3339),
		AgentStatus:   "running",
		ExpireTimeout: config.Agent.ExpireTimeout,
		Resources:     resourceStatuses,
	}

	jsonData, err := json.Marshal(report)
	if err != nil {
		log.Printf("✗ Failed to marshal report: %v", err)
		return
	}

	req, err := http.NewRequest("POST", config.Agent.APIEndpoint, bytes.NewBuffer(jsonData))
	if err != nil {
		log.Printf("✗ Failed to create request: %v", err)
		return
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", config.Agent.APIKey))

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("✗ Failed to send report: %v", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		log.Println("✓ Report sent successfully to VPS")
	} else {
		log.Printf("✗ API returned status: %d", resp.StatusCode)
	}
}

func watchConfig() {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		log.Printf("Failed to create file watcher: %v", err)
		return
	}
	defer watcher.Close()

	err = watcher.Add(ConfigFile)
	if err != nil {
		log.Printf("Failed to watch config file: %v", err)
		return
	}

	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if event.Op&fsnotify.Write == fsnotify.Write {
				// Wait a bit to ensure file write is complete
				time.Sleep(500 * time.Millisecond)
				log.Println("\n⟳ Config file changed, reloading...")
				newConfig := loadConfig()
				configMutex.Lock()
				currentConfig = newConfig
				configMutex.Unlock()
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			log.Printf("Watcher error: %v", err)
		}
	}
}

func main() {
	log.SetFlags(log.Ldate | log.Ltime)
	log.Println("Starting monitoring client...")

	currentConfig = loadConfig()

	// Start config file watcher
	go watchConfig()

	// Main polling loop
	for {
		configMutex.RLock()
		config := currentConfig
		configMutex.RUnlock()

		log.Printf("\n→ Polling resources for company: %s", config.Agent.CompanyID)
		pollAndReport(config)

		log.Printf("⏱ Waiting %d seconds until next poll...\n", config.Agent.PollInterval)
		time.Sleep(time.Duration(config.Agent.PollInterval) * time.Second)
	}
}
