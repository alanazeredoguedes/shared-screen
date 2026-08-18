package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

func init() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
}

//go:embed viewer.html
var viewerHTML []byte

//go:embed admin.html
var adminHTML []byte

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

// ── Data types ────────────────────────────────────────────────────────────────

type Monitor struct {
	Name    string `json:"name"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	X       int    `json:"x"`
	Y       int    `json:"y"`
	Primary bool   `json:"primary"`
	Active  bool   `json:"active"`
}

type AudioSink struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Active      bool   `json:"active"`
}

type AudioApp struct {
	InputID string `json:"input_id"`
	Name    string `json:"name"`
	Blocked bool   `json:"blocked"`
}

type AppConfig struct {
	mu          sync.RWMutex
	monitor     Monitor
	audioSink   string
	blockedApps map[string]bool
}

func (c *AppConfig) getMonitor() Monitor {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.monitor
}

func (c *AppConfig) getAudioSink() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.audioSink
}

func (c *AppConfig) isBlocked(name string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.blockedApps[strings.ToLower(name)]
}

// ── Tunnel manager ────────────────────────────────────────────────────────────

type TunnelManager struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	url    string
	ready  bool
	port   string
}

func newTunnelManager(port string) *TunnelManager {
	return &TunnelManager{port: port}
}

func (t *TunnelManager) Start() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cancel != nil {
		t.cancel()
	}
	t.url = ""
	t.ready = false
	ctx, cancel := context.WithCancel(context.Background())
	t.cancel = cancel
	go t.run(ctx)
}

func (t *TunnelManager) Stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
	t.url = ""
	t.ready = false
}

func (t *TunnelManager) Restart() {
	t.Stop()
	t.Start()
}

func (t *TunnelManager) GetURL() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.url, t.ready
}

func (t *TunnelManager) run(ctx context.Context) {
	cmd := exec.CommandContext(ctx, "cloudflared", "tunnel",
		"--url", "http://localhost:"+t.port,
		"--no-autoupdate")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		log.Println("[tunnel] stderr pipe:", err)
		return
	}
	if err := cmd.Start(); err != nil {
		log.Println("[tunnel] cloudflared not found or failed to start:", err)
		return
	}
	log.Println("[tunnel] cloudflared started")
	urlRe := regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)
	scanner := bufio.NewScanner(stderr)
	for scanner.Scan() {
		line := scanner.Text()
		if m := urlRe.FindString(line); m != "" {
			t.mu.Lock()
			t.url = m
			t.ready = true
			t.mu.Unlock()
			log.Println("[tunnel] URL:", m)
		}
	}
	cmd.Wait()
	log.Println("[tunnel] cloudflared exited")
}

// ── Broadcaster ───────────────────────────────────────────────────────────────

type broadcaster struct {
	mu   sync.RWMutex
	subs map[chan []byte]struct{}
}

func newBroadcaster() *broadcaster {
	return &broadcaster{subs: make(map[chan []byte]struct{})}
}

func (b *broadcaster) subscribe() chan []byte {
	ch := make(chan []byte, 120)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch
}

func (b *broadcaster) unsubscribe(ch chan []byte) {
	b.mu.Lock()
	delete(b.subs, ch)
	b.mu.Unlock()
}

func (b *broadcaster) send(data []byte) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for ch := range b.subs {
		cp := make([]byte, len(data))
		copy(cp, data)
		select {
		case ch <- cp:
		default:
		}
	}
}

func (b *broadcaster) count() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subs)
}

// ── Globals ───────────────────────────────────────────────────────────────────

var appCfg = &AppConfig{
	blockedApps: map[string]bool{},
}

// ── main ──────────────────────────────────────────────────────────────────────

func main() {
	display := os.Getenv("DISPLAY")
	if display == "" {
		display = ":0"
	}

	portFlag := flag.String("port", "7070", "porta HTTP do servidor")
	flag.Parse()
	port := *portFlag

	ip := localIP()
	enc := detectEncoder()

	// Initialise config: detect first monitor via xrandr
	initConfig()

	fmt.Println()
	fmt.Println("╔══════════════════════════════════════════════════════╗")
	fmt.Println("║                   Screen Share                      ║")
	fmt.Println("╚══════════════════════════════════════════════════════╝")
	fmt.Println()
	fmt.Printf("  Display:  %s\n", display)
	fmt.Printf("  Encoder:  %s\n", enc)
	fmt.Println()
	fmt.Println("  ─── Admin ────────────────────────────────────────────")
	fmt.Printf("  URL: http://%s:%s\n", ip, port)
	fmt.Println()
	fmt.Println("  ─── Viewer ───────────────────────────────────────────")
	fmt.Printf("  URL: http://%s:%s/view\n", ip, port)
	fmt.Println()
	fmt.Println("  Pressione Ctrl+C para parar")
	fmt.Println()

	bc := newBroadcaster()

	// Start tunnel manager
	tunnel := newTunnelManager(port)
	if _, err := exec.LookPath("cloudflared"); err == nil {
		tunnel.Start()
	} else {
		log.Println("[tunnel] cloudflared não encontrado, tunnel desabilitado")
	}

	// Audio router
	go audioRouter(context.Background())

	// Capture lifecycle
	var (
		captureMu   sync.Mutex
		captureCtx  context.Context
		captureStop context.CancelFunc
	)

	startCapture := func() {
		captureMu.Lock()
		defer captureMu.Unlock()
		if captureCtx != nil {
			return
		}
		captureCtx, captureStop = context.WithCancel(context.Background())
		go func() {
			if err := runCapture(captureCtx, display, bc); err != nil && captureCtx.Err() == nil {
				log.Println("[!] Capture:", err)
			}
			captureMu.Lock()
			captureCtx = nil
			captureStop = nil
			captureMu.Unlock()
		}()
		go runAudioCapture(captureCtx, bc)
	}

	stopCapture := func() {
		captureMu.Lock()
		defer captureMu.Unlock()
		if captureStop != nil {
			captureStop()
			captureCtx = nil
			captureStop = nil
		}
	}

	isStreaming := func() bool {
		captureMu.Lock()
		defer captureMu.Unlock()
		return captureCtx != nil
	}

	// ── HTTP routes ───────────────────────────────────────────────────────────

	// Admin UI at /
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(adminHTML)
	})

	// Viewer at /view
	http.HandleFunc("/view", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(viewerHTML)
	})

	// Debug dump
	http.HandleFunc("/debug", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		state := audioDebugState()
		log.Println("[debug] dump solicitado via /debug")
		fmt.Fprint(w, state)
	})

	// WebSocket stream
	http.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()

		log.Printf("[+] Viewer: %s\n", r.RemoteAddr)
		ch := bc.subscribe()
		defer func() {
			bc.unsubscribe(ch)
			if bc.count() == 0 {
				stopCapture()
				log.Println("[~] Nenhum viewer — ffmpeg encerrado")
			}
			log.Printf("[-] Viewer: %s\n", r.RemoteAddr)
		}()

		startCapture()

		go func() {
			ws.SetReadLimit(128)
			for {
				if _, _, err := ws.ReadMessage(); err != nil {
					bc.unsubscribe(ch)
					return
				}
			}
		}()

		for nal := range ch {
			if err := ws.WriteMessage(websocket.BinaryMessage, nal); err != nil {
				return
			}
		}
	})

	// ── API routes ────────────────────────────────────────────────────────────

	http.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tURL, tReady := tunnel.GetURL()
		mon := appCfg.getMonitor()
		appCfg.mu.RLock()
		blocked := make([]string, 0, len(appCfg.blockedApps))
		for k, v := range appCfg.blockedApps {
			if v {
				blocked = append(blocked, k)
			}
		}
		sink := appCfg.audioSink
		appCfg.mu.RUnlock()

		json.NewEncoder(w).Encode(map[string]interface{}{
			"streaming":   isStreaming(),
			"viewers":     bc.count(),
			"encoder":     detectEncoder(),
			"tunnel_url":  tURL,
			"tunnel_ready": tReady,
			"monitor":     mon.Name,
			"audio_sink":  sink,
			"blocked_apps": blocked,
			"local_url":   fmt.Sprintf("http://%s:%s", ip, port),
		})
	})

	http.HandleFunc("/api/monitors", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		monitors := detectMonitors()
		// Mark active
		cur := appCfg.getMonitor()
		for i := range monitors {
			monitors[i].Active = monitors[i].Name == cur.Name
		}
		json.NewEncoder(w).Encode(monitors)
	})

	http.HandleFunc("/api/audio/sinks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(listAudioSinks())
	})

	http.HandleFunc("/api/audio/apps", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(listAudioApps())
	})

	http.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Monitor     string   `json:"monitor"`
			AudioSink   string   `json:"audio_sink"`
			BlockedApps []string `json:"blocked_apps"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}

		appCfg.mu.Lock()
		if req.Monitor != "" {
			// Find monitor details
			monitors := detectMonitors()
			for _, m := range monitors {
				if m.Name == req.Monitor {
					appCfg.monitor = m
					break
				}
			}
		}
		if req.AudioSink != "" {
			appCfg.audioSink = req.AudioSink
		}
		if req.BlockedApps != nil {
			appCfg.blockedApps = make(map[string]bool, len(req.BlockedApps))
			for _, a := range req.BlockedApps {
				appCfg.blockedApps[strings.ToLower(a)] = true
			}
		}
		appCfg.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})

	http.HandleFunc("/api/tunnel/restart", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		go tunnel.Restart()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})

	log.Fatal(http.ListenAndServe(":"+port, nil))
}

// ── Config initialisation ─────────────────────────────────────────────────────

func initConfig() {
	monitors := detectMonitors()
	appCfg.mu.Lock()
	defer appCfg.mu.Unlock()

	// Pick first monitor (prefer primary)
	for _, m := range monitors {
		if m.Primary {
			appCfg.monitor = m
			break
		}
	}
	if appCfg.monitor.Name == "" && len(monitors) > 0 {
		appCfg.monitor = monitors[0]
	}

	// Default blocked apps (lowercase — isBlocked normaliza antes de comparar)
	appCfg.blockedApps = map[string]bool{
		"discord":  true,
		"electron": true,
	}
}

// ── Monitor detection ─────────────────────────────────────────────────────────

// detectMonitors parses `xrandr --listmonitors` output.
// Example lines:
//
//	0: +*HDMI-1 1920/527x1080/296+0+0  HDMI-1
//	1: +DP-1 2560/597x1440/336+1920+0  DP-1
func detectMonitors() []Monitor {
	out, err := exec.Command("xrandr", "--listmonitors").Output()
	if err != nil {
		log.Println("[monitor] xrandr error:", err)
		return nil
	}

	// matches: 1920/527x1080/296+0+0
	re := regexp.MustCompile(`(\d+)/\d+x(\d+)/\d+\+(\d+)\+(\d+)`)
	var monitors []Monitor
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		// Must start with a digit index like "0:" or "1:"
		colonIdx := strings.Index(line, ":")
		if colonIdx < 0 {
			continue
		}
		_, err := strconv.Atoi(strings.TrimSpace(line[:colonIdx]))
		if err != nil {
			continue
		}
		rest := line[colonIdx+1:]
		isPrimary := strings.Contains(rest, "*")

		m := re.FindStringSubmatch(rest)
		if m == nil {
			continue
		}
		w, _ := strconv.Atoi(m[1])
		h, _ := strconv.Atoi(m[2])
		x, _ := strconv.Atoi(m[3])
		y, _ := strconv.Atoi(m[4])

		// Name: last field on the line
		fields := strings.Fields(rest)
		name := ""
		if len(fields) > 0 {
			name = fields[len(fields)-1]
		}

		monitors = append(monitors, Monitor{
			Name:    name,
			Width:   w,
			Height:  h,
			X:       x,
			Y:       y,
			Primary: isPrimary,
		})
	}
	return monitors
}

// ── Audio sinks ───────────────────────────────────────────────────────────────

func listAudioSinks() []AudioSink {
	cmd := exec.Command("pactl", "list", "sinks")
	cmd.Env = append(os.Environ(), "LANG=C", "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}

	curSink := appCfg.getAudioSink()
	if curSink == "" {
		raw, _ := exec.Command("pactl", "get-default-sink").Output()
		curSink = strings.TrimSpace(string(raw))
	}

	var sinks []AudioSink
	var cur AudioSink
	inSink := false

	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "Sink #") {
			if inSink && cur.Name != "" && cur.Name != "ScreenShareCapture" {
				cur.Active = cur.Name == curSink
				sinks = append(sinks, cur)
			}
			cur = AudioSink{}
			inSink = true
			continue
		}
		if !inSink {
			continue
		}
		if strings.HasPrefix(t, "Name:") {
			cur.Name = strings.TrimSpace(strings.TrimPrefix(t, "Name:"))
		} else if strings.HasPrefix(t, "Description:") {
			cur.Description = strings.TrimSpace(strings.TrimPrefix(t, "Description:"))
		}
	}
	if inSink && cur.Name != "" && cur.Name != "ScreenShareCapture" {
		cur.Active = cur.Name == curSink
		sinks = append(sinks, cur)
	}
	return sinks
}

// ── Audio apps ────────────────────────────────────────────────────────────────

func listAudioApps() []AudioApp {
	cmd := exec.Command("pactl", "list", "sink-inputs")
	cmd.Env = append(os.Environ(), "LANG=C", "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}

	var apps []AudioApp
	var inputID, appName string
	inInput := false

	flush := func() {
		if !inInput || appName == "" {
			return
		}
		apps = append(apps, AudioApp{
			InputID: inputID,
			Name:    appName,
			Blocked: appCfg.isBlocked(appName),
		})
	}

	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "Sink Input #") {
			flush()
			inputID = strings.TrimPrefix(t, "Sink Input #")
			appName = ""
			inInput = true
			continue
		}
		if !inInput {
			continue
		}
		if strings.Contains(t, "application.name =") {
			parts := strings.SplitN(t, "=", 2)
			if len(parts) == 2 {
				appName = strings.Trim(strings.TrimSpace(parts[1]), "\"")
			}
		}
	}
	flush()
	return apps
}

// ── Capture ───────────────────────────────────────────────────────────────────

func runCapture(ctx context.Context, display string, bc *broadcaster) error {
	enc, args := buildFFmpegArgs(display)
	log.Printf("[>] Capturando com %s\n", enc)

	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Stderr = os.Stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer cmd.Wait()

	reader := newNALReader(stdout)
	count := 0

	for {
		if ctx.Err() != nil {
			return nil
		}
		nal, err := reader.next()
		if err != nil {
			return err
		}
		if len(nal) == 0 {
			continue
		}
		typed := make([]byte, 1+len(nal))
		typed[0] = 0
		copy(typed[1:], nal)
		bc.send(typed)
		count++
		if count <= 5 || count == 30 {
			log.Printf("[>] NAL #%d type=%d size=%d\n", count, nal[0]&0x1F, len(nal))
		}
	}
}

func runAudioCapture(ctx context.Context, bc *broadcaster) {
	src := audioMonitorSource()
	log.Printf("[audio] Capturando de: %s\n", src)

	args := []string{
		"-loglevel", "error",
		"-f", "pulse",
		"-i", src,
		"-c:a", "pcm_s16le",
		"-ar", "44100",
		"-ac", "2",
		"-f", "s16le",
		"pipe:1",
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Println("[audio] pipe:", err)
		return
	}
	if err := cmd.Start(); err != nil {
		log.Println("[audio] ffmpeg start (sem áudio):", err)
		return
	}
	defer cmd.Wait()

	const chunkSize = 4096
	raw := make([]byte, chunkSize)
	for {
		if ctx.Err() != nil {
			return
		}
		n, err := io.ReadFull(stdout, raw)
		if n > 0 {
			pkt := make([]byte, 1+n)
			pkt[0] = 1
			copy(pkt[1:], raw[:n])
			bc.send(pkt)
		}
		if err != nil {
			if ctx.Err() == nil {
				log.Println("[audio] leitura encerrada:", err)
			}
			return
		}
	}
}

// audioMonitorSource returns the PulseAudio monitor source to capture.
// Uses appCfg.audioSink when configured, otherwise falls back to ScreenShareCapture
// or the system default.
func audioMonitorSource() string {
	sink := appCfg.getAudioSink()
	if sink != "" {
		return sink + ".monitor"
	}
	// Legacy fallback: use ScreenShareCapture if present
	out, _ := exec.Command("pactl", "list", "short", "sinks").Output()
	if strings.Contains(string(out), "ScreenShareCapture") {
		return "ScreenShareCapture.monitor"
	}
	out, err := exec.Command("pactl", "get-default-sink").Output()
	if err != nil {
		return "default.monitor"
	}
	return strings.TrimSpace(string(out)) + ".monitor"
}

// ── Audio router ──────────────────────────────────────────────────────────────

func audioRouter(ctx context.Context) {
	log.Println("[audio] Router iniciado")
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			routeSinkInputs()
		}
	}
}

func findHardwareSink() string {
	out, err := exec.Command("pactl", "list", "short", "sinks").Output()
	if err != nil {
		return ""
	}
	virtual := map[string]bool{"ScreenShareCapture": true, "DiscordIsolated": true}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && !virtual[f[1]] {
			return f[1]
		}
	}
	return ""
}

func sinkIndexMap() map[string]string {
	m := make(map[string]string)
	out, _ := exec.Command("pactl", "list", "short", "sinks").Output()
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 {
			m[f[0]] = f[1]
		}
	}
	return m
}

func routeSinkInputs() {
	hwSink := findHardwareSink()
	if hwSink == "" {
		log.Println("[audio] WARN: nenhum hardware sink encontrado")
		return
	}

	idxMap := sinkIndexMap()
	captureExists := false
	for _, name := range idxMap {
		if name == "ScreenShareCapture" {
			captureExists = true
			break
		}
	}

	if !captureExists {
		log.Println("[audio] WARN: ScreenShareCapture não existe — rode ./start.sh")
	}

	log.Printf("[audio] hwSink=%s  captureExists=%v  sinks=%v\n", hwSink, captureExists, idxMap)

	cmd := exec.Command("pactl", "list", "sink-inputs")
	cmd.Env = append(os.Environ(), "LANG=C", "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		log.Printf("[audio] ERRO pactl list sink-inputs: %v\n", err)
		return
	}

	var inputID, currentIdx, appName string
	var hasAppIdent bool

	flush := func() {
		if inputID == "" {
			return
		}
		currentName := idxMap[currentIdx]
		tag := "ignorado (sem app identity)"
		if hasAppIdent {
			// Use appCfg.blockedApps to decide routing
			if appCfg.isBlocked(appName) {
				if currentName != hwSink {
					if err := exec.Command("pactl", "move-sink-input", inputID, hwSink).Run(); err == nil {
						tag = fmt.Sprintf("MOVIDO → %s (hardware, não capturado)", hwSink)
					} else {
						tag = fmt.Sprintf("ERRO ao mover app bloqueado: %v", err)
					}
				} else {
					tag = fmt.Sprintf("já no hardware ✓ (%s)", hwSink)
				}
			} else if captureExists {
				if currentName != "ScreenShareCapture" {
					if err := exec.Command("pactl", "move-sink-input", inputID, "ScreenShareCapture").Run(); err == nil {
						tag = "MOVIDO → ScreenShareCapture (será capturado)"
					} else {
						tag = fmt.Sprintf("ERRO ao mover app: %v", err)
					}
				} else {
					tag = "já em ScreenShareCapture ✓"
				}
			} else {
				tag = fmt.Sprintf("em %s (sem ScreenShareCapture)", currentName)
			}
		}
		log.Printf("[audio]   sink-input #%s  app=%q  blocked=%v  sink=%s  → %s\n",
			inputID, appName, appCfg.isBlocked(appName), currentName, tag)
	}

	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "Sink Input #"):
			flush()
			inputID = strings.TrimPrefix(t, "Sink Input #")
			currentIdx, appName, hasAppIdent = "", "", false
		case strings.HasPrefix(t, "Sink:"):
			if parts := strings.Fields(t); len(parts) >= 2 {
				currentIdx = parts[1]
			}
		default:
			if strings.Contains(t, "application.name =") {
				hasAppIdent = true
				parts := strings.SplitN(t, "=", 2)
				if len(parts) == 2 {
					appName = strings.Trim(strings.TrimSpace(parts[1]), "\"")
				}
			}
			if strings.Contains(t, "application.process.binary") {
				hasAppIdent = true
			}
		}
	}
	flush()
}

// ── FFmpeg args ───────────────────────────────────────────────────────────────

func buildFFmpegArgs(display string) (string, []string) {
	mon := appCfg.getMonitor()

	var inputArgs []string
	if mon.Width > 0 {
		inputArgs = []string{
			"-loglevel", "warning",
			"-f", "x11grab",
			"-r", "30",
			"-video_size", fmt.Sprintf("%dx%d", mon.Width, mon.Height),
			"-i", fmt.Sprintf("%s+%d,%d", display, mon.X, mon.Y),
		}
	} else {
		inputArgs = []string{
			"-loglevel", "warning",
			"-f", "x11grab",
			"-r", "30",
			"-i", display,
		}
	}

	output := []string{
		"-vf", "scale=1920:1080",
		"-pix_fmt", "yuv420p",
		"-bf", "0",
		"-g", "30",
		"-f", "h264",
		"pipe:1",
	}

	if detectEncoder() == "h264_nvenc (GPU)" {
		enc := []string{
			"-c:v", "h264_nvenc",
			"-preset", "p4",
			"-rc", "cbr",
			"-b:v", "2000k",
			"-maxrate", "2500k",
			"-profile:v", "baseline",
		}
		return "h264_nvenc (GPU)", concat(inputArgs, enc, output)
	}

	enc := []string{
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-tune", "zerolatency",
		"-profile:v", "baseline",
		"-level", "3.1",
		"-b:v", "2000k",
	}
	return "libx264 (CPU)", concat(inputArgs, enc, output)
}

// ── Utilities ─────────────────────────────────────────────────────────────────

func concat(slices ...[]string) []string {
	var out []string
	for _, s := range slices {
		out = append(out, s...)
	}
	return out
}

func detectEncoder() string {
	out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output()
	if err != nil {
		return "libx264 (CPU)"
	}
	if strings.Contains(string(out), "h264_nvenc") {
		return "h264_nvenc (GPU)"
	}
	return "libx264 (CPU)"
}

func localIP() string {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return "localhost"
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}

func runCmd(env []string, name string, args ...string) string {
	cmd := exec.Command(name, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Sprintf("ERRO (%v): %s", err, strings.TrimSpace(string(out)))
	}
	if len(out) == 0 {
		return "(sem output)"
	}
	return string(out)
}

func audioDebugState() string {
	var b strings.Builder
	cenv := append(os.Environ(), "LANG=C", "LC_ALL=C")

	b.WriteString("=== pactl info ===\n")
	b.WriteString(runCmd(cenv, "pactl", "info"))

	b.WriteString("\n\n=== SINKS (pactl list short sinks) ===\n")
	b.WriteString(runCmd(cenv, "pactl", "list", "short", "sinks"))

	b.WriteString("\n\n=== DEFAULT SINK ===\n")
	b.WriteString(runCmd(cenv, "pactl", "get-default-sink"))

	b.WriteString("\n\n=== HARDWARE SINK (detectado pelo binario) ===\n")
	b.WriteString(findHardwareSink())

	b.WriteString("\n\n=== AUDIO CAPTURE SOURCE ===\n")
	b.WriteString(audioMonitorSource())

	b.WriteString("\n\n=== SINK-INPUTS (pactl list short sink-inputs) ===\n")
	b.WriteString(runCmd(cenv, "pactl", "list", "short", "sink-inputs"))

	b.WriteString("\n\n=== SINK-INPUTS (detalhado) ===\n")
	b.WriteString(runCmd(cenv, "pactl", "list", "sink-inputs"))

	b.WriteString("\n\n=== SOURCES (pactl list short sources) ===\n")
	b.WriteString(runCmd(cenv, "pactl", "list", "short", "sources"))

	return b.String()
}
