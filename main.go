package main

import (
	"context"
	_ "embed"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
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

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

// broadcaster fans out NAL units from one ffmpeg process to N viewers.
type broadcaster struct {
	mu   sync.RWMutex
	subs map[chan []byte]struct{}
}

func newBroadcaster() *broadcaster {
	return &broadcaster{subs: make(map[chan []byte]struct{})}
}

func (b *broadcaster) subscribe() chan []byte {
	ch := make(chan []byte, 120) // 4s buffer at 30fps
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
		default: // slow viewer: drop this frame
		}
	}
}

func (b *broadcaster) count() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subs)
}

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

	fmt.Println()
	fmt.Println("╔══════════════════════════════════════════════════════╗")
	fmt.Println("║                   Screen Share                      ║")
	fmt.Println("╚══════════════════════════════════════════════════════╝")
	fmt.Println()
	fmt.Printf("  Display:  %s\n", display)
	fmt.Printf("  Encoder:  %s\n", enc)
	fmt.Println()
	fmt.Println("  ─── Mesma rede (Wi-Fi / LAN) ────────────────────────")
	fmt.Printf("  URL: http://%s:%s\n", ip, port)
	fmt.Println()
	fmt.Println("  ─── Internet (gratuito, via cloudflared) ───────────")
	fmt.Println("  Em outro terminal rode:")
	fmt.Printf("    cloudflared tunnel --url http://localhost:%s\n", port)
	fmt.Println("  Envie a URL gerada para seu amigo")
	fmt.Println()
	fmt.Println("  Pressione Ctrl+C para parar")
	fmt.Println()

	bc := newBroadcaster()

	// Automatically move Discord sink-inputs to the isolated sink (created by
	// start.sh) so its audio is not captured and re-transmitted to viewers.
	go audioRouter(context.Background())

	// Single ffmpeg process, started on first viewer, stopped on last disconnect.
	var (
		captureMu  sync.Mutex
		captureCtx context.Context
		captureStop context.CancelFunc
	)

	startCapture := func() {
		captureMu.Lock()
		defer captureMu.Unlock()
		if captureCtx != nil {
			return // already running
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

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(viewerHTML)
	})

	http.HandleFunc("/debug", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		state := audioDebugState()
		log.Println("[debug] dump solicitado via /debug")
		fmt.Fprint(w, state)
	})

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

		// Detect viewer disconnecting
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

	log.Fatal(http.ListenAndServe(":"+port, nil))
}

// runCapture runs ffmpeg and fans out NAL units to bc until ctx is cancelled.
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
		// Byte 0: message type — 0=video, 1=audio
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

// runAudioCapture streams PCM s16le stereo 44100Hz from the PulseAudio monitor
// (system audio output) to all WebSocket viewers, prefixed with type byte 0x01.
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

	const chunkSize = 4096 // ~23ms @ 44100Hz s16le stereo
	raw := make([]byte, chunkSize)
	for {
		if ctx.Err() != nil {
			return
		}
		n, err := io.ReadFull(stdout, raw)
		if n > 0 {
			pkt := make([]byte, 1+n)
			pkt[0] = 1 // audio type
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

// audioMonitorSource returns ScreenShareCapture.monitor when start.sh created
// that dedicated sink; otherwise falls back to the default sink monitor.
func audioMonitorSource() string {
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

// audioRouter periodically routes sink-inputs so that:
//   - Discord goes to the real hardware sink (not captured)
//   - Every other app with an application identity goes to ScreenShareCapture
//
// Streams without application identity (loopback modules, etc.) are left alone.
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

var discordProcessNames = []string{"discord", "electron"}

func isDiscordProperty(line string) bool {
	lower := strings.ToLower(line)
	if !strings.Contains(line, "application.name") &&
		!strings.Contains(line, "application.process.binary") &&
		!strings.Contains(line, "application.process.id") {
		return false
	}
	for _, name := range discordProcessNames {
		if strings.Contains(lower, name) {
			return true
		}
	}
	return false
}

// findHardwareSink returns the first sink that is not one of our virtual sinks.
// We check by name because PipeWire reports all sinks with driver "PipeWire",
// making the driver column useless for distinguishing null sinks from hardware.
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

// sinkIndexMap builds a numeric-index → sink-name map from pactl list short sinks.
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

	// Force C locale so pactl outputs English headers regardless of system language.
	cmd := exec.Command("pactl", "list", "sink-inputs")
	cmd.Env = append(os.Environ(), "LANG=C", "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		log.Printf("[audio] ERRO pactl list sink-inputs: %v\n", err)
		return
	}

	var inputID, currentIdx, appName string
	var isDiscord, hasAppIdent bool

	flush := func() {
		if inputID == "" {
			return
		}
		currentName := idxMap[currentIdx]
		tag := "ignorado (sem app identity)"
		if hasAppIdent {
			if isDiscord {
				if currentName != hwSink {
					if err := exec.Command("pactl", "move-sink-input", inputID, hwSink).Run(); err == nil {
						tag = fmt.Sprintf("MOVIDO → %s (hardware, não capturado)", hwSink)
					} else {
						tag = fmt.Sprintf("ERRO ao mover Discord: %v", err)
					}
				} else {
					tag = "Discord já no hardware ✓"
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
		log.Printf("[audio]   sink-input #%s  app=%q  discord=%v  sink=%s  → %s\n",
			inputID, appName, isDiscord, currentName, tag)
	}

	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "Sink Input #"):
			flush()
			inputID = strings.TrimPrefix(t, "Sink Input #")
			currentIdx, appName, isDiscord, hasAppIdent = "", "", false, false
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
			if isDiscordProperty(t) {
				isDiscord = true
			}
		}
	}
	flush()
}

func buildFFmpegArgs(display string) (string, []string) {
	input := []string{
		"-loglevel", "warning",
		"-f", "x11grab",
		"-r", "30",
		"-i", display,
	}
	output := []string{
		"-vf", "scale=1920:1080",
		"-pix_fmt", "yuv420p",
		"-bf", "0",
		"-g", "30", // keyframe a cada 1s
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
		return "h264_nvenc (GPU)", concat(input, enc, output)
	}

	enc := []string{
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-tune", "zerolatency",
		"-profile:v", "baseline",
		"-level", "3.1",
		"-b:v", "2000k",
	}
	return "libx264 (CPU)", concat(input, enc, output)
}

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
