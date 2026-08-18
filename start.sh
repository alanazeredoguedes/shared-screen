#!/usr/bin/env bash
set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PORT="${PORT:-7070}"

export PATH="$HOME/.local/bin:/usr/local/go/bin:$PATH"

# Compila se necessário
if [ ! -f "$SCRIPT_DIR/screen-share" ]; then
  echo "[!] Binário não encontrado. Compilando..."
  cd "$SCRIPT_DIR" && go build -o screen-share .
fi

# Libera a porta se já estiver em uso
fuser -k "${PORT}/tcp" 2>/dev/null || true
sleep 0.3

echo ""
echo "╔══════════════════════════════════════════════════════╗"
echo "║                   Screen Share                      ║"
echo "╚══════════════════════════════════════════════════════╝"

# ── Isolar áudio do Discord ───────────────────────────────────────────────────
# Cria um sink virtual para onde o Discord é redirecionado automaticamente.
# Um loopback garante que você ainda ouça o Discord normalmente.
# O default.monitor (capturado pelo ffmpeg) fica sem o áudio do Discord.
DISCORD_ISOLATE_ID=""
DISCORD_LOOPBACK_ID=""

if command -v pactl &>/dev/null; then
  DISCORD_ISOLATE_ID=$(pactl load-module module-null-sink \
    sink_name=DiscordIsolated \
    'sink_properties=device.description=Discord\ Isolado' 2>/dev/null || true)

  if [ -n "$DISCORD_ISOLATE_ID" ]; then
    DISCORD_LOOPBACK_ID=$(pactl load-module module-loopback \
      source=DiscordIsolated.monitor \
      latency_msec=20 2>/dev/null || true)
    echo ""
    echo "  [✓] Discord isolado — eco eliminado automaticamente"
    echo "      (Apps detectados como Discord/Electron serão redirecionados)"
  else
    echo ""
    echo "  [!] Não foi possível criar sink de isolamento do Discord"
  fi
fi

# ── Servidor ──────────────────────────────────────────────────────────────────
"$SCRIPT_DIR/screen-share" -port "$PORT" > /tmp/screen-share.log 2>&1 &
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
  [ -n "$TUNNEL_PID" ]           && kill "$TUNNEL_PID" 2>/dev/null || true
  # Remover o loopback antes do sink para o PA mover o Discord de volta sozinho
  [ -n "$DISCORD_LOOPBACK_ID" ]  && pactl unload-module "$DISCORD_LOOPBACK_ID" 2>/dev/null || true
  [ -n "$DISCORD_ISOLATE_ID" ]   && pactl unload-module "$DISCORD_ISOLATE_ID"  2>/dev/null || true
  exit 0
}
trap cleanup INT TERM

wait "$SERVER_PID"
