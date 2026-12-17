package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/coderbuzz/dockify/internal/ssh"
)

const (
	StatusPending = "pending"
	StatusOnline  = "online"
	StatusOffline = "offline"
	StatusError   = "error"
)

type Service struct {
	repo        *Repository
	monitor     *Monitor
	connFactory ssh.Factory
}

func NewService(repo *Repository) *Service {
	return &Service{
		repo:        repo,
		connFactory: ssh.RealFactory(repo),
	}
}

func (s *Service) SetConnFactory(f ssh.Factory) {
	s.connFactory = f
}

// Connect opens an SSH connection to the server through the service's factory:
// pinned host keys in production, the mock client in dev mode.
func (s *Service) Connect(svr *Server) (ssh.Connector, error) {
	return s.connFactory(svr.Host, svr.Port, svr.User, svr.SSHKey)
}

func (s *Service) List() ([]Server, error) {
	return s.repo.List()
}

func (s *Service) Get(id int64) (*Server, error) {
	return s.repo.Get(id)
}

func (s *Service) Create(server *Server) error {
	if server.Port == 0 {
		server.Port = 22
	}
	if server.User == "" {
		server.User = "root"
	}
	if server.Status == "" {
		server.Status = StatusPending // stays so until the worker is initialized
	}
	return s.repo.Create(server)
}

func (s *Service) Update(server *Server) error {
	return s.repo.Update(server)
}

// ErrServerHasApps refuses deleting a server that apps still point at; their
// history (deployments, stats, DNS rows) survives a delete with server_id NULL.
type ErrServerHasApps struct{ Count int }

func (e *ErrServerHasApps) Error() string {
	return fmt.Sprintf("server still has %d app(s); move or delete them first", e.Count)
}

func (s *Service) Delete(id int64) error {
	n, err := s.repo.CountApps(id)
	if err != nil {
		return err
	}
	if n > 0 {
		return &ErrServerHasApps{Count: n}
	}
	return s.repo.Delete(id)
}

// connectAndInit is the first contact with a newly added server.
func (s *Service) connectAndInit(id int64) {
	s.TestConnection(id)
	s.InitWorker(id)
	s.RefreshResources(id)
}

func (s *Service) TestConnection(id int64) error {
	server, err := s.repo.Get(id)
	if err != nil {
		return err
	}
	if server == nil {
		return fmt.Errorf("server not found")
	}

	client, err := s.Connect(server)
	if err != nil {
		s.repo.UpdateStatus(id, StatusOffline)
		return fmt.Errorf("SSH connect failed: %w", err)
	}
	defer client.Close()

	out, err := client.Exec("uptime")
	if err != nil {
		s.repo.UpdateStatus(id, StatusOffline)
		return fmt.Errorf("SSH exec failed: %w", err)
	}

	s.repo.UpdateStatus(id, StatusOnline)
	log.Printf("Server %q is online: %s", server.Name, strings.TrimSpace(out))
	return nil
}

func (s *Service) PruneWorker(id int64, removeAll bool, removeVolumes bool) (string, error) {
	server, err := s.repo.Get(id)
	if err != nil {
		return "", err
	}
	if server == nil {
		return "", fmt.Errorf("server not found")
	}

	client, err := s.Connect(server)
	if err != nil {
		return "", fmt.Errorf("SSH connect failed: %w", err)
	}
	defer client.Close()

	cmd := "docker system prune -f"
	if removeAll {
		cmd = "docker system prune -af"
	}
	if removeVolumes {
		cmd += " --volumes"
	}

	log.Printf("Running prune on server %s (%s)...", server.Name, cmd)
	out, err := client.ExecLong(cmd + " 2>&1")
	if err != nil {
		return out, fmt.Errorf("prune failed: %w", err)
	}

	builderOut, _ := client.ExecLong("docker builder prune -af 2>&1")
	if strings.TrimSpace(builderOut) != "" {
		out += "\n" + builderOut
	}

	log.Printf("Prune completed on server %s: %s", server.Name, strings.TrimSpace(out))
	return out, nil
}

func (s *Service) InitWorker(id int64) error {
	server, err := s.repo.Get(id)
	if err != nil {
		return err
	}
	if server == nil {
		return fmt.Errorf("server not found")
	}

	s.repo.UpdateStatus(id, "initializing")

	client, err := s.Connect(server)
	if err != nil {
		s.repo.UpdateStatus(id, StatusError)
		return fmt.Errorf("SSH connect: %w", err)
	}
	defer client.Close()

	log.Printf("Installing Docker on %s...", server.Name)
	_, err = client.ExecLong("command -v docker || curl -fsSL https://get.docker.com | sh")
	if err != nil {
		s.repo.UpdateStatus(id, StatusError)
		return fmt.Errorf("install docker: %w", err)
	}

	log.Printf("Installing Docker Compose plugin on %s...", server.Name)
	_, err = client.ExecLong(`docker compose version 2>/dev/null || (sudo mkdir -p /usr/local/lib/docker/cli-plugins && sudo curl -fsSL "https://github.com/docker/compose/releases/latest/download/docker-compose-$(uname -s)-$(uname -m)" -o /usr/local/lib/docker/cli-plugins/docker-compose && sudo chmod +x /usr/local/lib/docker/cli-plugins/docker-compose)`)
	if err != nil {
		log.Printf("Warning: failed to install docker compose plugin on %s: %v", server.Name, err)
	}

	log.Printf("Preparing /opt/dockify directories on %s...", server.Name)
	_, _ = client.Exec("sudo mkdir -p /opt/dockify/apps /opt/dockify/caddy && sudo chown $(id -u):$(id -g) /opt/dockify /opt/dockify/apps 2>/dev/null && sudo chown -R $(id -u):$(id -g) /opt/dockify/caddy 2>/dev/null || mkdir -p /opt/dockify/apps /opt/dockify/caddy 2>/dev/null")

	log.Printf("Creating dockify network on %s...", server.Name)
	_, err = client.Exec("docker network inspect dockify >/dev/null 2>&1 || docker network create dockify")
	if err != nil {
		log.Printf("Warning: failed to create dockify network: %v", err)
	}

	// Never touch a caddy container (running or stopped) that Dockify did not create.
	inspect, err := client.Exec(`docker inspect caddy --format '{{json .Mounts}} {{json .Config.Labels}}' 2>/dev/null`)
	if err == nil && strings.TrimSpace(inspect) != "" && !caddyManaged(inspect) {
		s.repo.UpdateStatus(id, StatusError)
		return fmt.Errorf("a caddy container not created by Dockify exists on %s (running or stopped); remove or rename it first", server.Name)
	}

	caddyRunning, _ := client.Exec("docker ps -q --filter name=^/caddy$")
	baseConfig := `{"apps":{"http":{"servers":{"srv0":{"listen":[":80",":443"],"metrics":{}}}}}}`
	if strings.TrimSpace(caddyRunning) == "" {
		log.Printf("Deploying Caddy on %s...", server.Name)
		caddyRun := fmt.Sprintf(`docker pull caddy:2 2>/dev/null
if [ -d /opt/dockify/caddy/config.json ]; then
  sudo rm -rf /opt/dockify/caddy/config.json 2>/dev/null || rm -rf /opt/dockify/caddy/config.json 2>/dev/null
fi
sudo mkdir -p /opt/dockify/caddy && sudo chown $(id -u):$(id -g) /opt/dockify 2>/dev/null && sudo chown -R $(id -u):$(id -g) /opt/dockify/caddy 2>/dev/null || mkdir -p /opt/dockify/caddy
if [ ! -f /opt/dockify/caddy/config.json ]; then
  echo '%s' > /opt/dockify/caddy/config.json
fi
docker rm -f caddy 2>/dev/null
docker run -d \
  --name caddy \
  --network dockify \
  -p 80:80 \
  -p 443:443 \
  -p 127.0.0.1:2019:2019 \
  -v caddy_data:/data \
  -v /opt/dockify/caddy:/etc/caddy \
  --label dockify.managed=true \
  --restart unless-stopped \
  caddy:2 caddy run --config /etc/caddy/config.json
sleep 2
if docker ps -q --filter name=^/caddy$ --filter status=running | grep -q .; then
  if docker exec caddy curl -sf -o /dev/null -X PATCH http://localhost:2019/config/metrics -H 'Content-Type: application/json' -d '{}' 2>/dev/null; then
    docker exec caddy curl -s http://localhost:2019/config/ > /opt/dockify/caddy/config.json
    echo "METRICS_ENABLED"
  else
    echo "METRICS_UNAVAILABLE"
  fi
else
  echo "CADDY_FAILED"
fi`, baseConfig)
		out, err := client.ExecLong(caddyRun)
		if err != nil || strings.Contains(out, "CADDY_FAILED") {
			s.repo.UpdateStatus(id, StatusError)
			return fmt.Errorf("deploy caddy: container failed to start")
		}
		if strings.Contains(out, "METRICS_ENABLED") {
			log.Printf("Worker %q: Caddy metrics enabled", server.Name)
		} else {
			log.Printf("Worker %q: Caddy metrics not available (older Caddy build), traffic stats disabled", server.Name)
		}
	} else {
		log.Printf("Caddy already running on %s, checking config...", server.Name)
		migrateCmd := `docker pull caddy:2 2>/dev/null
if [ -d /opt/dockify/caddy/config.json ]; then
  sudo rm -rf /opt/dockify/caddy/config.json 2>/dev/null || rm -rf /opt/dockify/caddy/config.json 2>/dev/null
fi
sudo mkdir -p /opt/dockify/caddy && sudo chown $(id -u):$(id -g) /opt/dockify 2>/dev/null && sudo chown -R $(id -u):$(id -g) /opt/dockify/caddy 2>/dev/null || mkdir -p /opt/dockify/caddy
if [ ! -f /opt/dockify/caddy/config.json ]; then
  docker exec caddy curl -s http://localhost:2019/config/ > /opt/dockify/caddy/config.json 2>/dev/null || echo '{"apps":{"http":{"servers":{"srv0":{"listen":[":80",":443"],"metrics":{}}}}}}' > /opt/dockify/caddy/config.json
fi
if docker exec caddy curl -sf -o /dev/null -X PATCH http://localhost:2019/config/metrics -H 'Content-Type: application/json' -d '{}' 2>/dev/null; then
  docker exec caddy curl -s http://localhost:2019/config/ > /opt/dockify/caddy/config.json
  docker rm -f caddy
  docker run -d \
    --name caddy \
    --network dockify \
    -p 80:80 \
    -p 443:443 \
    -p 127.0.0.1:2019:2019 \
    -v caddy_data:/data \
    -v /opt/dockify/caddy:/etc/caddy \
    --label dockify.managed=true \
    --restart unless-stopped \
    caddy:2 caddy run --config /etc/caddy/config.json
  echo "METRICS_ENABLED"
else
  echo "METRICS_UNAVAILABLE"
fi`
		out, err := client.ExecLong(migrateCmd)
		if err != nil {
			log.Printf("Warning: caddy config migration failed for %s: %v", server.Name, err)
		}
		if strings.Contains(out, "METRICS_ENABLED") {
			log.Printf("Worker %q: Caddy metrics enabled (migrated)", server.Name)
		} else {
			log.Printf("Worker %q: Caddy metrics not available, traffic stats disabled", server.Name)
		}
	}

	s.repo.UpdateStatus(id, StatusOnline)
	log.Printf("Worker %q initialized successfully", server.Name)

	go s.RefreshResources(id)
	return nil
}

// caddyManaged reports whether `docker inspect caddy --format '{{json .Mounts}}
// {{json .Config.Labels}}'` describes a container Dockify created: one mounting
// /opt/dockify/caddy (current layout) or /opt/dockify/caddy/config.json (old
// layout), or one labelled dockify.managed=true.
func caddyManaged(inspect string) bool {
	dec := json.NewDecoder(strings.NewReader(inspect))
	var mounts []struct{ Source string }
	var labels map[string]string
	if dec.Decode(&mounts) != nil || dec.Decode(&labels) != nil {
		return false
	}
	if labels["dockify.managed"] == "true" {
		return true
	}
	for _, m := range mounts {
		if m.Source == "/opt/dockify/caddy" || m.Source == "/opt/dockify/caddy/config.json" {
			return true
		}
	}
	return false
}

func (s *Service) RefreshResources(id int64) error {
	server, err := s.repo.Get(id)
	if err != nil || server == nil {
		return err
	}

	client, err := s.Connect(server)
	if err != nil {
		s.repo.UpdateStatus(id, StatusOffline)
		return err
	}
	defer client.Close()

	// A worker that accepts SSH but cannot run a trivial command is not healthy:
	// report it (the monitor backs off) instead of storing an all-zero sample.
	cpuCores, err := ParseCPUCount(client)
	if err != nil {
		return err
	}
	ramMB, _ := ParseRAM(client)
	diskGB, _ := ParseDisk(client)
	cpuUsage, _ := parseCPUUsage(client)
	ramUsage, _ := ParseRAMUsage(client)
	diskUsage, _ := ParseDiskUsage(client)

	s.repo.UpdateResources(id, cpuCores, ramMB, diskGB, cpuUsage, ramUsage, diskUsage)
	s.repo.UpdateStatus(id, StatusOnline)

	s.repo.InsertStats(&ServerStats{
		ServerID:    id,
		CPUPercent:  cpuUsage,
		RAMPercent:  ramUsage,
		DiskPercent: diskUsage,
		CPUCores:    cpuCores,
		RAMMB:       ramMB,
		DiskGB:      diskGB,
	})

	return nil
}

func (s *Service) StartMonitor(ctx context.Context) {
	s.monitor = NewMonitor(s)
	go s.monitor.Run(ctx)
}

func (s *Service) GetStatsHistory(serverID int64, duration string) map[string]interface{} {
	now := time.Now().UTC()
	var since time.Time
	var bucketMins int

	switch duration {
	case "realtime":
		since = now.Add(-2 * time.Minute)
		bucketMins = 1
	case "1h":
		since = now.Add(-1 * time.Hour)
		bucketMins = 1
	case "6h":
		since = now.Add(-6 * time.Hour)
		bucketMins = 5
	case "24h":
		since = now.Add(-24 * time.Hour)
		bucketMins = 10
	case "7d":
		since = now.Add(-7 * 24 * time.Hour)
		bucketMins = 60
	default:
		since = now.Add(-2 * time.Minute)
		bucketMins = 1
	}

	cpu, _ := s.repo.StatsHistory(serverID, since, bucketMins, "cpu")
	ram, _ := s.repo.StatsHistory(serverID, since, bucketMins, "ram")
	disk, _ := s.repo.StatsHistory(serverID, since, bucketMins, "disk")

	return map[string]interface{}{
		"cpu":  cpu,
		"ram":  ram,
		"disk": disk,
	}
}

// ParseCPUCount, ParseRAM, ParseDisk, ParseRAMUsage and ParseDiskUsage read worker
// metrics over SSH; the monitor and the live stats WebSocket share them.
func ParseCPUCount(c ssh.Connector) (int, error) {
	out, err := c.Exec("nproc")
	if err != nil {
		return 0, err
	}
	var count int
	fmt.Sscanf(strings.TrimSpace(out), "%d", &count)
	return count, nil
}

func ParseRAM(c ssh.Connector) (int, error) {
	out, err := c.Exec("awk '/MemTotal/{printf \"%d\", $2/1024}' /proc/meminfo")
	if err != nil {
		return 0, err
	}
	var mb int
	fmt.Sscanf(strings.TrimSpace(out), "%d", &mb)
	return mb, nil
}

func ParseDisk(c ssh.Connector) (int, error) {
	out, err := c.Exec("df -BG / | awk 'NR==2 {gsub(/G/,\"\"); print $2}'")
	if err != nil {
		return 0, err
	}
	var gb int
	fmt.Sscanf(strings.TrimSpace(out), "%d", &gb)
	return gb, nil
}

func parseCPUUsage(c ssh.Connector) (float64, error) {
	out, err := c.Exec(`s=$(head -1 /proc/stat); sleep 1; e=$(head -1 /proc/stat); awk -v s="$s" -v e="$e" 'BEGIN{n=split(s,a); split(e,b); t1=a[2]+a[3]+a[4]+a[5]; t2=b[2]+b[3]+b[4]+b[5]; dt=t2-t1; di=b[5]-a[5]; if(dt>0) printf "%.1f", 100*(dt-di)/dt}'`)
	if err != nil {
		return 0, err
	}
	var usage float64
	fmt.Sscanf(strings.TrimSpace(out), "%f", &usage)
	return usage, nil
}

func ParseRAMUsage(c ssh.Connector) (float64, error) {
	out, err := c.Exec("awk '/MemTotal/{t=$2} /MemAvailable/{a=$2} END{printf \"%.1f\", 100*(t-a)/t}' /proc/meminfo")
	if err != nil {
		return 0, err
	}
	var usage float64
	fmt.Sscanf(strings.TrimSpace(out), "%f", &usage)
	return usage, nil
}

func ParseDiskUsage(c ssh.Connector) (float64, error) {
	out, err := c.Exec("df -BG / | awk 'NR==2 {gsub(/%/,\"\"); print $5}'")
	if err != nil {
		return 0, err
	}
	var usage float64
	fmt.Sscanf(strings.TrimSpace(out), "%f", &usage)
	return usage, nil
}

type Monitor struct {
	service *Service

	mu      sync.Mutex
	busy    map[int64]bool      // a refresh of this server is still running
	fails   map[int64]int       // consecutive failed refreshes
	retryAt map[int64]time.Time // earliest next attempt after a failure
}

func NewMonitor(svc *Service) *Monitor {
	return &Monitor{
		service: svc,
		busy:    make(map[int64]bool),
		fails:   make(map[int64]int),
		retryAt: make(map[int64]time.Time),
	}
}

const (
	monitorInterval   = 10 * time.Second
	monitorMaxBackoff = 5 * time.Minute
)

// begin reports whether a refresh of server id may start now. It may not while
// the previous one is still running (a slow worker would otherwise collect one
// more SSH connection every tick) or while a failing server is backing off.
func (m *Monitor) begin(id int64, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy[id] || now.Before(m.retryAt[id]) {
		return false
	}
	m.busy[id] = true
	return true
}

// end records the outcome of a refresh. Each consecutive failure doubles the
// wait before the next attempt (10s, 20s, 40s ... capped at 5 minutes), counted
// from the end of the failed attempt, so the retry lands on the first tick
// after that; one success clears it.
func (m *Monitor) end(id int64, err error, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.busy, id)
	if err == nil {
		delete(m.fails, id)
		delete(m.retryAt, id)
		return
	}
	m.fails[id]++
	wait := monitorMaxBackoff
	if n := m.fails[id]; n <= 5 {
		wait = monitorInterval << (n - 1)
	}
	m.retryAt[id] = now.Add(wait)
}

func (m *Monitor) Run(ctx context.Context) {
	ticker := time.NewTicker(monitorInterval)
	defer ticker.Stop()

	pruneTicker := time.NewTicker(1 * time.Hour)
	defer pruneTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.refreshAll()
		case <-pruneTicker.C:
			m.service.repo.PruneStats(time.Now().UTC().Add(-7 * 24 * time.Hour))
		}
	}
}

func (m *Monitor) refreshAll() {
	servers, err := m.service.List()
	if err != nil {
		log.Printf("Monitor: failed to list servers: %v", err)
		return
	}

	monitored := make(map[int64]bool, len(servers))
	for _, server := range servers {
		if server.Status != StatusOnline && server.Status != StatusOffline {
			continue
		}
		monitored[server.ID] = true

		if !m.begin(server.ID, time.Now()) {
			continue
		}
		go func(id int64, name string) {
			err := m.service.RefreshResources(id)
			m.end(id, err, time.Now())
			if err != nil {
				log.Printf("Monitor: refresh %q failed: %v", name, err)
			}
		}(server.ID, server.Name)
	}
	m.forget(monitored)
}

// forget drops backoff state of servers that are no longer monitored (deleted,
// or moved to a status the monitor does not visit).
func (m *Monitor) forget(monitored map[int64]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range m.fails {
		if !monitored[id] {
			delete(m.fails, id)
			delete(m.retryAt, id)
		}
	}
}
