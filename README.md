# shared-screen

Compartilhamento de tela P2P para Linux. Quem compartilha roda um binário; quem assiste abre um link no browser — sem instalar nada, sem conta, sem servidor pago.

## Como funciona

```
sua tela
   │
   ▼
ffmpeg (x11grab) → H264 Annex-B
   │
   ▼
Go server → WebSocket → Browser
                            │
                       WebCodecs API
                       Web Audio API
                            │
                         Canvas
```

O servidor captura a tela com **ffmpeg** (usando GPU NVIDIA via `h264_nvenc` se disponível, senão `libx264` por software). Os frames H264 e o áudio do sistema são transmitidos via **WebSocket** para o browser do viewer, que decodifica e renderiza usando a API **WebCodecs** — nativa em Chrome/Edge, sem plugins.

A conexão passa pela sua rede local (Wi-Fi/LAN) ou por um **túnel Cloudflare gratuito** para acesso pela internet. Tudo é 100% gratuito e sem limite de tempo.

### Isolamento de áudio do Discord

Se você estiver em uma chamada de voz no Discord enquanto compartilha a tela, o `start.sh` configura automaticamente o roteamento de áudio no PulseAudio:

```
Browser, YouTube, etc. ─→ ScreenShareCapture (null sink) ─→ ffmpeg captura
                                    │
                                 loopback
                                    ↓
Discord ────────────────────→ Hardware sink (fone de ouvido)
```

- O sink `ScreenShareCapture` se torna o padrão do sistema — novos apps (incluindo o browser) vão para ele automaticamente.
- O áudio do Discord é movido diretamente para o sink de hardware, passando do fone de ouvido mas **sem aparecer no monitor capturado pelo ffmpeg**.
- Resultado: o viewer ouve o áudio do sistema (YouTube, etc.) sem nenhum eco da sua voz no Discord.

## Recursos

- Video H264 a 30fps, 1080p, ~2Mbps
- Áudio do sistema em tempo real (PCM stereo 44100Hz)
- Múltiplos viewers simultâneos
- ffmpeg só roda enquanto há alguém assistindo
- Fullscreen, zoom com scroll, barra de status auto-hide
- Controle de volume e mute no browser
- Túnel Cloudflare integrado no script de inicialização

## Pré-requisitos

**Para compartilhar (Linux):**

- Go 1.21+
- ffmpeg com suporte a `x11grab` (captura de tela) e `pulse` (áudio)
- PulseAudio ou PipeWire com camada de compatibilidade PulseAudio
- `cloudflared` — apenas para acesso via internet (opcional para LAN)

**Para assistir:**

- Chrome 94+, Edge 94+ ou Opera 80+ (requer a API WebCodecs)
- Firefox e Safari **não** são suportados

### Instalando dependências

```bash
# Ubuntu / Debian
sudo apt install ffmpeg

# cloudflared (opcional, para túnel via internet)
wget -q https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-amd64.deb
sudo dpkg -i cloudflared-linux-amd64.deb
```

Para instalar o Go: https://go.dev/doc/install

## Instalação

```bash
git clone https://github.com/alanazeredoguedes/shared-screen
cd shared-screen
go build -o shared-screen .
```

## Uso

### Modo fácil (script completo)

```bash
./start.sh
```

O script:
1. Compila o binário se necessário
2. Configura o roteamento de áudio (isola Discord automaticamente)
3. Sobe o servidor
4. Gera um link público via Cloudflare Tunnel e exibe no terminal

Envie o link gerado para quem vai assistir. Pressione `Ctrl+C` para encerrar tudo e restaurar o áudio ao estado original.

> **Dica:** abra o browser com o conteúdo que quer compartilhar **após** rodar `start.sh`, para garantir que ele use o sink de captura correto.

### Modo manual

```bash
# Sobe só o servidor
./shared-screen

# Em outro terminal, gera o link público
cloudflared tunnel --url http://localhost:7070
```

### Opções

```
-port string   Porta HTTP (padrão: 7070)
```

A variável de ambiente `DISPLAY` é usada para determinar qual tela capturar (padrão: `:0`).

### Rede local (sem internet)

Se o viewer estiver na mesma rede Wi-Fi/LAN, não precisa do Cloudflare. O servidor exibe o endereço local ao iniciar:

```
URL: http://192.168.1.x:7070
```

## Estrutura do projeto

```
shared-screen/
├── main.go        # Servidor HTTP/WS, captura ffmpeg, broadcaster, roteamento de áudio
├── h264reader.go  # Leitor de NAL units H264 Annex-B (implementação própria)
├── viewer.html    # Interface do viewer (embarcada no binário via go:embed)
├── start.sh       # Script de inicialização com túnel Cloudflare e isolamento de áudio
├── go.mod
└── go.sum
```

## Tecnologias

| Componente | Tecnologia |
|---|---|
| Backend | Go + gorilla/websocket |
| Captura de vídeo | ffmpeg x11grab → H264 |
| Captura de áudio | ffmpeg PulseAudio → PCM s16le |
| Isolamento Discord | PulseAudio null sink + roteamento dinâmico |
| Decoder no browser | WebCodecs API |
| Áudio no browser | Web Audio API |
| Túnel internet | Cloudflare Tunnel (gratuito, sem conta) |

## Licença

MIT
