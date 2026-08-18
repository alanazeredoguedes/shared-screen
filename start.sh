#!/usr/bin/env bash
set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PORT="${PORT:-7070}"

export PATH="$HOME/.local/bin:/usr/local/go/bin:$PATH"

# Compila se necessário
if [ ! -f "$SCRIPT_DIR/shared-screen" ]; then
  echo "[!] Binário não encontrado. Compilando..."
  cd "$SCRIPT_DIR" && go build -o shared-screen .
fi

# Libera a porta se já estiver em uso
fuser -k "${PORT}/tcp" 2>/dev/null || true
sleep 0.3

echo ""
echo "╔══════════════════════════════════════════════════════╗"
echo "║                   Shared Screen                     ║"
echo "╚══════════════════════════════════════════════════════╝"

# ── Roteamento de áudio ───────────────────────────────────────────────────────
# Estratégia:
#   1. Grava o sink de hardware ANTES de criar qualquer sink virtual
#   2. Cria ScreenShareCapture (null sink) e define como padrão do sistema
#   3. Loopback: ScreenShareCapture.monitor → hardware (usuário ouve tudo normalmente)
#   4. O audioRouter no binário move o Discord direto pro hardware (não capturado)
#   5. ffmpeg captura ScreenShareCapture.monitor — sem eco do Discord
HARDWARE_SINK=""
CAPTURE_SINK_ID=""
CAPTURE_LOOPBACK_ID=""

if command -v pactl &>/dev/null; then
  HARDWARE_SINK=$(pactl get-default-sink 2>/dev/null || true)

  if [ -n "$HARDWARE_SINK" ] && [ "$HARDWARE_SINK" != "ScreenShareCapture" ]; then
    CAPTURE_SINK_ID=$(pactl load-module module-null-sink \
      sink_name=ScreenShareCapture \
      'sink_properties=device.description=Shared\ Screen\ Capture' 2>/dev/null || true)

    if [ -n "$CAPTURE_SINK_ID" ]; then
      CAPTURE_LOOPBACK_ID=$(pactl load-module module-loopback \
        source=ScreenShareCapture.monitor \
        sink="$HARDWARE_SINK" \
        latency_msec=20 2>/dev/null || true)

      # Torna ScreenShareCapture o sink padrão — novos apps (browser, etc.) vão pra cá
      pactl set-default-sink ScreenShareCapture 2>/dev/null || true

      echo ""
      echo "  [✓] Áudio configurado — eco do Discord eliminado"
      echo "      Capturando: ScreenShareCapture.monitor"
      echo "      Discord será redirecionado para: $HARDWARE_SINK"
    fi
  fi
fi

# ── Servidor ──────────────────────────────────────────────────────────────────
"$SCRIPT_DIR/shared-screen" -port "$PORT" > /tmp/shared-screen.log 2>&1 &
SERVER_PID=$!

# Aguarda o servidor ficar pronto
for i in $(seq 1 10); do
  sleep 0.5
  if curl -sf "http://localhost:${PORT}/" -o /dev/null 2>/dev/null; then
    break
  fi
done

echo "  [✓] Servidor rodando na porta $PORT"
echo ""

# ── Túnel Cloudflare ──────────────────────────────────────────────────────────
if command -v cloudflared &>/dev/null; then
  echo "  Gerando link público... (aguarde ~10 segundos)"
  echo ""

  cloudflared tunnel --url "http://localhost:${PORT}" --no-autoupdate 2>&1 | \
  while IFS= read -r line; do
    if echo "$line" | grep -qo 'https://[a-z0-9-]*\.trycloudflare\.com'; then
      URL=$(echo "$line" | grep -o 'https://[a-z0-9-]*\.trycloudflare\.com')
      echo "  ┌──────────────────────────────────────────────────────────────┐"
      echo "  │  Envie este link para seu amigo:                             │"
      echo "  │                                                              │"
      printf  "  │  %-61s│\n" "$URL"
      echo "  │                                                              │"
      echo "  └──────────────────────────────────────────────────────────────┘"
      echo ""
      echo "  [✓] Túnel ativo — Ctrl+C para parar"
    elif echo "$line" | grep -qE "ERR|error" && ! echo "$line" | grep -qE "ICMP|ping|GID|Group"; then
      echo "  [!] $line"
    fi
  done &
  TUNNEL_PID=$!
else
  echo "  [!] cloudflared não encontrado."
  IP=$(hostname -I | awk '{print $1}')
  echo "  Acesso local:  http://${IP}:${PORT}"
fi

echo ""

# ── Cleanup ───────────────────────────────────────────────────────────────────
cleanup() {
  echo ""
  echo "  Encerrando..."
  kill "$SERVER_PID" 2>/dev/null || true
  [ -n "$TUNNEL_PID" ] && kill "$TUNNEL_PID" 2>/dev/null || true
  # Restaura o sink padrão antes de remover os módulos
  [ -n "$HARDWARE_SINK" ]        && pactl set-default-sink "$HARDWARE_SINK"     2>/dev/null || true
  [ -n "$CAPTURE_LOOPBACK_ID" ] && pactl unload-module "$CAPTURE_LOOPBACK_ID" 2>/dev/null || true
  [ -n "$CAPTURE_SINK_ID" ]     && pactl unload-module "$CAPTURE_SINK_ID"     2>/dev/null || true
  exit 0
}
trap cleanup INT TERM

wait "$SERVER_PID"
