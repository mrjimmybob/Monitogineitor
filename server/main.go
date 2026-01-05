package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	_ "github.com/lib/pq"
)

const (
	ConfigFile           = "server_config.toml"
	DefaultPollInterval  = 60
	DefaultAPIEndpoint   = "https://monitor.yourdomain.com/api/status"
	DefaultExpireTimeout = 180 // 3 minutes default
)

type ServerConfig struct {
	Database DatabaseConfig `toml:"database"`
	Server   HTTPConfig     `toml:"server"`
	Timeout  TimeoutConfig  `toml:"timeout"`
}

type DatabaseConfig struct {
	Host     string `toml:"host"`
	Port     string `toml:"port"`
	User     string `toml:"user"`
	Password string `toml:"password"`
	Name     string `toml:"name"`
}

type HTTPConfig struct {
	Port   string `toml:"port"`
	APIKey string `toml:"api_key"`
}

type TimeoutConfig struct {
	DefaultExpireSeconds int `toml:"default_expire_seconds"`
}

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
	AgentStatus   string           `json:"agent_status"`
	ExpireTimeout int              `json:"expire_timeout"`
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

type CompanySummary struct {
	CompanyID        string
	LastSeen         time.Time
	AgentStatus      string
	IsExpired        bool
	TotalResources   int
	UpResources      int
	DownResources    int
	UnknownResources int
	ExpireTimeout    int
}

type ResourceDetail struct {
	Name           string
	ResourceType   string
	Target         string
	Status         string
	Message        string
	ResponseTimeMs *int64
	LastChecked    time.Time
}

var (
	db           *sql.DB
	serverConfig ServerConfig
)

func getHostname() string {
	hostname, err := os.Hostname()
	if err != nil {
		return "unknown-host"
	}
	return hostname
}

func loadServerConfig() ServerConfig {
	// Try to load from TOML file first
	if _, err := os.Stat(ConfigFile); err == nil {
		var config ServerConfig
		if _, err := toml.DecodeFile(ConfigFile, &config); err == nil {
			log.Printf("Loaded server config from %s", ConfigFile)
			return config
		} else {
			log.Printf("Error parsing server config: %v. Falling back to env/defaults.", err)
		}
	}

	// Fall back to environment variables or defaults
	return ServerConfig{
		Database: DatabaseConfig{
			Host:     getEnv("DB_HOST", "192.168.1.226"),
			Port:     getEnv("DB_PORT", "5432"),
			User:     getEnv("DB_USER", "valperserver"),
			Password: getEnv("DB_PASSWORD", "w0D1t1m3!"),
			Name:     getEnv("DB_NAME", "monitorineitor"),
		},
		Server: HTTPConfig{
			Port:   getEnv("SERVER_PORT", "8080"),
			APIKey: getEnv("API_KEY", "t3s-mon-Bx9nMyG8dmy7cflwNLhyAgaa3D3a0eLS"),
		},
		Timeout: TimeoutConfig{
			DefaultExpireSeconds: 180,
		},
	}
}

func loadConfig() Config {
	if _, err := os.Stat("monitor_config.toml"); os.IsNotExist(err) {
		log.Println("No config file found. Using defaults (reporting self-status only).")
		return Config{
			Agent: AgentConfig{
				CompanyID:     getHostname(),
				APIEndpoint:   DefaultAPIEndpoint,
				APIKey:        "default-key",
				PollInterval:  DefaultPollInterval,
				ExpireTimeout: DefaultExpireTimeout,
			},
			Resources: []Resource{},
		}
	}

	var config Config
	if _, err := toml.DecodeFile("monitor_config.toml", &config); err != nil {
		log.Printf("Error parsing config: %v. Using defaults.", err)
		return Config{
			Agent: AgentConfig{
				CompanyID:     getHostname(),
				APIEndpoint:   DefaultAPIEndpoint,
				APIKey:        "default-key",
				PollInterval:  DefaultPollInterval,
				ExpireTimeout: DefaultExpireTimeout,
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
		config.Agent.ExpireTimeout = DefaultExpireTimeout
	}

	for i := range config.Resources {
		if config.Resources[i].Timeout == 0 {
			config.Resources[i].Timeout = 5
		}
	}

	log.Printf("Loaded config from monitor_config.toml")
	return config
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func initDB() error {
	connStr := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable",
		serverConfig.Database.Host, serverConfig.Database.Port,
		serverConfig.Database.User, serverConfig.Database.Password,
		serverConfig.Database.Name)

	var err error
	db, err = sql.Open("postgres", connStr)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %v", err)
	}

	if err = db.Ping(); err != nil {
		return fmt.Errorf("failed to ping database: %v", err)
	}

	// Create tables with expire_timeout column
	schema := `
	CREATE TABLE IF NOT EXISTS companies (
		company_id VARCHAR(255) PRIMARY KEY,
		last_seen TIMESTAMP NOT NULL,
		agent_status VARCHAR(50) NOT NULL,
		expire_timeout INTEGER NOT NULL DEFAULT 180,
		created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS resources (
		id SERIAL PRIMARY KEY,
		company_id VARCHAR(255) NOT NULL,
		name VARCHAR(255) NOT NULL,
		resource_type VARCHAR(50) NOT NULL,
		target VARCHAR(500) NOT NULL,
		status VARCHAR(50) NOT NULL,
		message TEXT,
		response_time_ms INTEGER,
		last_checked TIMESTAMP NOT NULL,
		FOREIGN KEY (company_id) REFERENCES companies(company_id) ON DELETE CASCADE
	);

	CREATE INDEX IF NOT EXISTS idx_company_id ON resources(company_id);
	CREATE INDEX IF NOT EXISTS idx_last_checked ON resources(last_checked);
	
	-- Add expire_timeout column if it doesn't exist (for existing databases)
	DO $$ 
	BEGIN
		IF NOT EXISTS (
			SELECT 1 FROM information_schema.columns 
			WHERE table_name='companies' AND column_name='expire_timeout'
		) THEN
			ALTER TABLE companies ADD COLUMN expire_timeout INTEGER NOT NULL DEFAULT 180;
		END IF;
	END $$;
	`

	_, err = db.Exec(schema)
	if err != nil {
		return fmt.Errorf("failed to create schema: %v", err)
	}

	log.Println("✓ Database initialized successfully")
	return nil
}

func handleStatusReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Check API key
	authHeader := r.Header.Get("Authorization")
	expectedAuth := "Bearer " + serverConfig.Server.APIKey
	if authHeader != expectedAuth {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var report StatusReport
	if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	// Use default expire timeout if not provided
	if report.ExpireTimeout == 0 {
		report.ExpireTimeout = serverConfig.Timeout.DefaultExpireSeconds
	}

	// Begin transaction
	tx, err := db.Begin()
	if err != nil {
		log.Printf("Failed to begin transaction: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	// Upsert company with expire_timeout
	timestamp, _ := time.Parse(time.RFC3339, report.Timestamp)
	if timestamp.IsZero() {
		timestamp = time.Now()
	}

	_, err = tx.Exec(`
		INSERT INTO companies (company_id, last_seen, agent_status, expire_timeout)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (company_id) 
		DO UPDATE SET last_seen = $2, agent_status = $3, expire_timeout = $4
	`, report.CompanyID, timestamp, report.AgentStatus, report.ExpireTimeout)

	if err != nil {
		log.Printf("Failed to upsert company: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	// Delete old resources for this company
	_, err = tx.Exec(`DELETE FROM resources WHERE company_id = $1`, report.CompanyID)
	if err != nil {
		log.Printf("Failed to delete old resources: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	// Insert new resources
	for _, resource := range report.Resources {
		_, err = tx.Exec(`
			INSERT INTO resources (company_id, name, resource_type, target, status, message, response_time_ms, last_checked)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		`, report.CompanyID, resource.Name, resource.ResourceType, resource.Target,
			resource.Status, resource.Message, resource.ResponseTimeMs, timestamp)

		if err != nil {
			log.Printf("Failed to insert resource: %v", err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
	}

	if err = tx.Commit(); err != nil {
		log.Printf("Failed to commit transaction: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	log.Printf("✓ Received status report from %s (%d resources, expires in %ds)",
		report.CompanyID, len(report.Resources), report.ExpireTimeout)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func getCompanySummaries() ([]CompanySummary, error) {
	rows, err := db.Query(`
		SELECT 
			c.company_id,
			c.last_seen,
			c.agent_status,
			c.expire_timeout,
			COUNT(r.id) as total,
			COUNT(CASE WHEN r.status = 'up' THEN 1 END) as up,
			COUNT(CASE WHEN r.status = 'down' THEN 1 END) as down,
			COUNT(CASE WHEN r.status NOT IN ('up', 'down') THEN 1 END) as unknown
		FROM companies c
		LEFT JOIN resources r ON c.company_id = r.company_id
		GROUP BY c.company_id, c.last_seen, c.agent_status, c.expire_timeout
		ORDER BY c.company_id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var summaries []CompanySummary
	now := time.Now()

	for rows.Next() {
		var s CompanySummary
		err := rows.Scan(&s.CompanyID, &s.LastSeen, &s.AgentStatus, &s.ExpireTimeout,
			&s.TotalResources, &s.UpResources, &s.DownResources, &s.UnknownResources)
		if err != nil {
			return nil, err
		}

		// Check if expired
		expireDuration := time.Duration(s.ExpireTimeout) * time.Second
		s.IsExpired = now.Sub(s.LastSeen) > expireDuration

		summaries = append(summaries, s)
	}

	return summaries, nil
}

func getCompanyResources(companyID string) ([]ResourceDetail, error) {
	rows, err := db.Query(`
		SELECT name, resource_type, target, status, message, response_time_ms, last_checked
		FROM resources
		WHERE company_id = $1
		ORDER BY name
	`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var resources []ResourceDetail
	for rows.Next() {
		var r ResourceDetail
		err := rows.Scan(&r.Name, &r.ResourceType, &r.Target, &r.Status,
			&r.Message, &r.ResponseTimeMs, &r.LastChecked)
		if err != nil {
			return nil, err
		}
		resources = append(resources, r)
	}

	return resources, nil
}

func handleDashboard(w http.ResponseWriter, r *http.Request) {
	summaries, err := getCompanySummaries()
	if err != nil {
		log.Printf("Failed to get summaries: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	tmpl := template.Must(template.New("dashboard").Parse(dashboardTemplate))
	tmpl.Execute(w, summaries)
}

func handleCompanyDetail(w http.ResponseWriter, r *http.Request) {
	companyID := strings.TrimPrefix(r.URL.Path, "/company/")
	if companyID == "" {
		http.Error(w, "Company ID required", http.StatusBadRequest)
		return
	}

	resources, err := getCompanyResources(companyID)
	if err != nil {
		log.Printf("Failed to get resources: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	data := struct {
		CompanyID string
		Resources []ResourceDetail
	}{
		CompanyID: companyID,
		Resources: resources,
	}

	tmpl := template.Must(template.New("company").Parse(companyTemplate))
	tmpl.Execute(w, data)
}

func handleSSE(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			summaries, err := getCompanySummaries()
			if err != nil {
				log.Printf("SSE error: %v", err)
				return
			}

			data, _ := json.Marshal(summaries)
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()

		case <-r.Context().Done():
			return
		}
	}
}

func main() {
	log.SetFlags(log.Ldate | log.Ltime)
	log.Println("Starting monitoring server...")

	serverConfig = loadServerConfig()

	if err := initDB(); err != nil {
		log.Fatalf("Database initialization failed: %v", err)
	}

	http.HandleFunc("/api/status", handleStatusReport)
	http.HandleFunc("/", handleDashboard)
	http.HandleFunc("/company/", handleCompanyDetail)
	http.HandleFunc("/events", handleSSE)

	addr := ":" + serverConfig.Server.Port
	log.Printf("Server listening on %s", addr)
	log.Printf("Dashboard: http://localhost%s", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}

const dashboardTemplate = `
<!DOCTYPE html>
<html>
<head>
    <title>Monitoring Dashboard</title>
    <meta charset="utf-8">
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <style>
        * { margin: 0; padding: 0; box-sizing: border-box; }
        body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', sans-serif; background: #f5f5f5; padding: 20px; }
        h1 { margin-bottom: 30px; color: #333; }
        .container { max-width: 1200px; margin: 0 auto; }
        .company-card { background: white; padding: 20px; margin-bottom: 15px; border-radius: 8px; box-shadow: 0 2px 4px rgba(0,0,0,0.1); }
        .company-card.expired { border-left: 4px solid #ff9800; }
        .company-header { display: flex; justify-content: space-between; align-items: center; margin-bottom: 15px; }
        .company-name { font-size: 1.2em; font-weight: bold; color: #333; }
        .agent-status { padding: 4px 12px; border-radius: 12px; font-size: 0.85em; }
        .agent-status.running { background: #d4edda; color: #155724; }
        .agent-status.offline { background: #f8d7da; color: #721c24; }
        .agent-status.expired { background: #fff3cd; color: #856404; }
        .stats { display: flex; gap: 20px; }
        .stat { display: flex; align-items: center; gap: 8px; }
        .stat-value { font-size: 1.5em; font-weight: bold; }
        .stat-label { color: #666; font-size: 0.9em; }
        .stat.up .stat-value { color: #28a745; }
        .stat.down .stat-value { color: #dc3545; }
        .stat.unknown .stat-value { color: #ffc107; }
        .last-seen { color: #666; font-size: 0.9em; margin-top: 10px; }
        .last-seen.warning { color: #ff9800; font-weight: 500; }
        a { color: #007bff; text-decoration: none; }
        a:hover { text-decoration: underline; }
    </style>
</head>
<body>
    <div class="container">
        <h1>🖥️ Monitoring Dashboard</h1>
        <div id="companies">
            {{range .}}
            <div class="company-card {{if .IsExpired}}expired{{end}}">
                <div class="company-header">
                    <a href="/company/{{.CompanyID}}" class="company-name">{{.CompanyID}}</a>
                    <span class="agent-status {{if .IsExpired}}expired{{else}}{{.AgentStatus}}{{end}}">
                        {{if .IsExpired}}⚠ EXPIRED{{else}}{{.AgentStatus}}{{end}}
                    </span>
                </div>
                <div class="stats">
                    <div class="stat">
                        <span class="stat-label">Total:</span>
                        <span class="stat-value">{{.TotalResources}}</span>
                    </div>
                    <div class="stat up">
                        <span class="stat-label">Up:</span>
                        <span class="stat-value">{{.UpResources}}</span>
                    </div>
                    <div class="stat down">
                        <span class="stat-label">Down:</span>
                        <span class="stat-value">{{.DownResources}}</span>
                    </div>
                    {{if gt .UnknownResources 0}}
                    <div class="stat unknown">
                        <span class="stat-label">Unknown:</span>
                        <span class="stat-value">{{.UnknownResources}}</span>
                    </div>
                    {{end}}
                </div>
                <div class="last-seen {{if .IsExpired}}warning{{end}}">
                    Last seen: {{.LastSeen.Format "2006-01-02 15:04:05"}}
                    {{if .IsExpired}}(No data for {{.ExpireTimeout}}+ seconds){{end}}
                </div>
            </div>
            {{else}}
            <p>No companies reporting yet.</p>
            {{end}}
        </div>
    </div>
    <script>
        const evtSource = new EventSource('/events');
        evtSource.onmessage = (e) => {
            const data = JSON.parse(e.data);
            if (JSON.stringify(data) !== localStorage.getItem('lastData')) {
                localStorage.setItem('lastData', JSON.stringify(data));
                location.reload();
            }
        };
    </script>
</body>
</html>
`

const companyTemplate = `
<!DOCTYPE html>
<html>
<head>
    <title>{{.CompanyID}} - Resources</title>
    <meta charset="utf-8">
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <style>
        * { margin: 0; padding: 0; box-sizing: border-box; }
        body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', sans-serif; background: #f5f5f5; padding: 20px; }
        .container { max-width: 1200px; margin: 0 auto; }
        h1 { margin-bottom: 10px; color: #333; }
        .back-link { display: inline-block; margin-bottom: 20px; color: #007bff; text-decoration: none; }
        .back-link:hover { text-decoration: underline; }
        .resource { background: white; padding: 15px 20px; margin-bottom: 10px; border-radius: 6px; border-left: 4px solid #ddd; }
        .resource.up { border-left-color: #28a745; }
        .resource.down { border-left-color: #dc3545; }
        .resource.degraded { border-left-color: #ffc107; }
        .resource-header { display: flex; justify-content: space-between; align-items: center; margin-bottom: 8px; }
        .resource-name { font-weight: bold; font-size: 1.1em; }
        .status-badge { padding: 4px 12px; border-radius: 12px; font-size: 0.85em; font-weight: 500; }
        .status-badge.up { background: #d4edda; color: #155724; }
        .status-badge.down { background: #f8d7da; color: #721c24; }
        .status-badge.degraded { background: #fff3cd; color: #856404; }
        .resource-details { display: grid; grid-template-columns: auto 1fr; gap: 8px; color: #666; font-size: 0.9em; }
        .label { font-weight: 500; color: #333; }
    </style>
</head>
<body>
    <div class="container">
        <a href="/" class="back-link">← Back to Dashboard</a>
        <h1>{{.CompanyID}}</h1>
        <p style="color: #666; margin-bottom: 20px;">{{len .Resources}} resources monitored</p>
        
        {{range .Resources}}
        <div class="resource {{.Status}}">
            <div class="resource-header">
                <span class="resource-name">{{.Name}}</span>
                <span class="status-badge {{.Status}}">{{.Status}}</span>
            </div>
            <div class="resource-details">
                <span class="label">Type:</span>
                <span>{{.ResourceType}}</span>
                <span class="label">Target:</span>
                <span>{{.Target}}</span>
                <span class="label">Message:</span>
                <span>{{.Message}}</span>
                {{if .ResponseTimeMs}}
                <span class="label">Response:</span>
                <span>{{.ResponseTimeMs}}ms</span>
                {{end}}
                <span class="label">Checked:</span>
                <span>{{.LastChecked.Format "2006-01-02 15:04:05"}}</span>
            </div>
        </div>
        {{else}}
        <p>No resources found for this company.</p>
        {{end}}
    </div>
</body>
</html>
`
