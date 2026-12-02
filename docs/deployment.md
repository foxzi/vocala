# Deployment / Развёртывание

## English

### Quick Start: deb Package + Nginx

The fastest way to deploy Vocala on a Debian/Ubuntu server.

**1. Install the package:**

```bash
sudo dpkg -i vocala_0.1.0_amd64.deb
```

This installs:
- `/usr/bin/vocala` -- server binary
- `/etc/vocala/config.yaml` -- server config (created from default on first install)
- `/etc/vocala/config.yaml.example` -- full documented config example
- `/etc/vocala/nginx.conf.example` -- Nginx reverse proxy config
- `/usr/lib/systemd/system/vocala.service` -- systemd unit
- `/usr/share/vocala/web/` -- templates and static files
- `/usr/share/doc/vocala/` -- documentation

**2. Edit config:**

```bash
sudo vim /etc/vocala/config.yaml
```

Key settings to change:

```yaml
server:
  addr: "127.0.0.1:8090"    # bind to localhost (Nginx will proxy)

auth:
  cookie_secure: true        # required for HTTPS

turn:
  enabled: true
  ip: "YOUR_PUBLIC_IP"       # your server's public IP
  port: 3478
  tls_port: 5349             # TURNS for mobile clients (optional)
  tls_host: "YOUR_DOMAIN"   # must match TLS certificate
  cert_file: "/etc/letsencrypt/live/YOUR_DOMAIN/fullchain.pem"
  key_file: "/etc/letsencrypt/live/YOUR_DOMAIN/privkey.pem"
```

**3. Set up Nginx:**

```bash
# Install Nginx
sudo apt install nginx

# Copy example config
sudo cp /etc/vocala/nginx.conf.example /etc/nginx/sites-available/vocala.conf

# Edit: replace YOUR_DOMAIN with your domain
sudo sed -i 's/YOUR_DOMAIN/voice.example.com/g' /etc/nginx/sites-available/vocala.conf

# Enable site
sudo ln -s /etc/nginx/sites-available/vocala.conf /etc/nginx/sites-enabled/

# Get TLS certificate
sudo apt install certbot python3-certbot-nginx
sudo certbot --nginx -d voice.example.com

# Test and reload
sudo nginx -t && sudo systemctl reload nginx
```

**4. Open firewall:**

```bash
sudo ufw allow 80/tcp       # HTTP (Let's Encrypt + redirect)
sudo ufw allow 443/tcp      # HTTPS
sudo ufw allow 3478/udp     # TURN
sudo ufw allow 5349/tcp     # TURNS (optional, for mobile)
sudo ufw allow 40000:40200/udp  # WebRTC media
```

**5. Start Vocala:**

```bash
sudo systemctl start vocala
sudo systemctl status vocala

# Check version
vocala -version
```

**6. Register first user:**

Open `https://voice.example.com` in your browser. The first registered user automatically becomes the admin. If public registration is not desired, set `registration_enabled: false` in `config.yaml` or `VOCALA_REGISTRATION=false` after bootstrapping the initial admin account.

### Network Diagram

```
Internet
    |
    +-- TCP 443 (HTTPS) --> Nginx --> Vocala :8090
    +-- TCP 80  (HTTP)  --> Nginx (redirect to HTTPS)
    |
    +-- UDP 3478 (TURN)        --> Vocala TURN (direct)
    +-- TCP 5349 (TURNS/TLS)   --> Vocala TURNS (direct)
    +-- UDP 40000-40200 (RTP)  --> Vocala SFU (direct)
```

Nginx proxies HTTP/WebSocket only. TURN, TURNS, and WebRTC media traffic go directly to the Vocala process.

### Package Contents

| Path | Description |
|------|-------------|
| `/usr/bin/vocala` | Server binary |
| `/etc/vocala/config.yaml` | Active config (not overwritten on upgrade) |
| `/etc/vocala/config.yaml.default` | Default config template |
| `/etc/vocala/config.yaml.example` | Full documented example |
| `/etc/vocala/nginx.conf.example` | Nginx reverse proxy config |
| `/usr/lib/systemd/system/vocala.service` | Systemd service unit |
| `/usr/share/vocala/web/` | Templates and static files |
| `/usr/share/doc/vocala/` | Documentation (architecture, config, deployment, security) |
| `/var/lib/vocala/` | Data directory (SQLite database) |

### Upgrading

```bash
sudo dpkg -i vocala_NEW_VERSION_amd64.deb
# Service restarts automatically
```

Config at `/etc/vocala/config.yaml` is preserved on upgrade.

**Upgrading to 0.9 with recording on:** back up `/var/lib/vocala` first; `apt install ffmpeg` if the package manager did not (mixing); remove `recording.retention_days` from config.yaml (it now means the transcripts' retention); then open **Admin → Recording**: the first retention pass waits for your confirmation and shows what it would delete.

### Corporate Installation (Authentik)

One Vocala for the company, people sign in with their corporate account:

1. Install the package (0.9+) and nginx as above; `apt install ffmpeg`.
2. In Authentik create an OAuth2/OpenID provider and an application; redirect URI `https://<server>/auth/oauth/<provider name>/callback` (see [oauth.md](oauth.md)). Add it under `oauth.providers` in config.yaml; password sign-in stays available next to it.
3. Turn recording on (`recording.enabled: true`), and transcription through the platform: `VOCALA_STT_BACKEND=platform`, `VOCALA_STT_URL=https://api.<platform>`, `VOCALA_STT_KEY=<service key with meeting transcription on>` in a root-only environment file (`EnvironmentFile=` in a systemd drop-in).
4. Sign in first: the first user is the admin. Make other admins under **Admin**; set who records where under **Admin → Recording** (by default: admins in public channels, anyone in the rest).
5. People leaving the company: deactivate them under **Admin** — their sessions, API tokens and open calls end at once.
6. Agents of the platform: each person creates an API token under Settings → API tokens and connects `https://<server>/mcp` in the platform as a remote MCP server.

### Local Development

```bash
make run                    # build and run
make build                  # build binary only
./vocala -version           # check version
./vocala -config my.yaml    # custom config
```

### Docker

```bash
cp .env.example .env
# Edit .env: set VOCALA_NAT_IP to your host IP

# With self-signed cert:
./nginx/generate-cert.sh ./nginx/certs

docker compose up -d
# Access at https://<your-ip>
```

### Firewall Rules

| Port | Protocol | Service | Access |
|------|----------|---------|--------|
| 80 | TCP | HTTP (Nginx) | Public (redirect to HTTPS) |
| 443 | TCP | HTTPS (Nginx) | Public |
| 3478 | UDP | TURN | Public |
| 5349 | TCP | TURNS (TLS) | Public (optional, for mobile) |
| 40000-40200 | UDP | WebRTC media (RTP) | Public |
| 8090 | TCP | Vocala HTTP | Localhost only (behind Nginx) |

### Health Check

```bash
curl -o /dev/null -w "%{http_code}" http://localhost:8090/login
# Expected: 200
```

---

## Русский

### Быстрый старт: deb-пакет + Nginx

Самый быстрый способ развернуть Vocala на Debian/Ubuntu сервере.

**1. Установка пакета:**

```bash
sudo dpkg -i vocala_0.1.0_amd64.deb
```

Устанавливается:
- `/usr/bin/vocala` -- бинарник сервера
- `/etc/vocala/config.yaml` -- конфиг (создаётся при первой установке)
- `/etc/vocala/nginx.conf.example` -- пример конфига Nginx
- `/usr/lib/systemd/system/vocala.service` -- systemd юнит
- `/usr/share/vocala/web/` -- шаблоны и статика
- `/usr/share/doc/vocala/` -- документация

**2. Настройка конфига:**

```bash
sudo vim /etc/vocala/config.yaml
```

Ключевые настройки:

```yaml
server:
  addr: "127.0.0.1:8090"    # только localhost (Nginx проксирует)

auth:
  cookie_secure: true        # обязательно для HTTPS

turn:
  enabled: true
  ip: "ВАШ_ПУБЛИЧНЫЙ_IP"
  tls_host: "ВАШ_ДОМЕН"     # должен совпадать с TLS-сертификатом
  cert_file: "/etc/letsencrypt/live/ВАШ_ДОМЕН/fullchain.pem"
  key_file: "/etc/letsencrypt/live/ВАШ_ДОМЕН/privkey.pem"
```

**3. Настройка Nginx:**

```bash
# Установка Nginx
sudo apt install nginx

# Копирование примера конфига
sudo cp /etc/vocala/nginx.conf.example /etc/nginx/sites-available/vocala.conf

# Замена YOUR_DOMAIN на ваш домен
sudo sed -i 's/YOUR_DOMAIN/voice.example.com/g' /etc/nginx/sites-available/vocala.conf

# Включение сайта
sudo ln -s /etc/nginx/sites-available/vocala.conf /etc/nginx/sites-enabled/

# Получение TLS-сертификата
sudo apt install certbot python3-certbot-nginx
sudo certbot --nginx -d voice.example.com

# Проверка и перезагрузка
sudo nginx -t && sudo systemctl reload nginx
```

**4. Файрвол:**

```bash
sudo ufw allow 80/tcp       # HTTP
sudo ufw allow 443/tcp      # HTTPS
sudo ufw allow 3478/udp     # TURN
sudo ufw allow 5349/tcp     # TURNS (опционально, для мобильных)
sudo ufw allow 40000:40200/udp  # WebRTC media
```

**5. Запуск:**

```bash
sudo systemctl start vocala
sudo systemctl status vocala
vocala -version
```

**6. Регистрация:** откройте `https://voice.example.com` в браузере. Первый пользователь автоматически становится админом. Если публичная регистрация не нужна, после создания первого администратора установите `registration_enabled: false` в `config.yaml` или `VOCALA_REGISTRATION=false`.

### Обновление

```bash
sudo dpkg -i vocala_НОВАЯ_ВЕРСИЯ_amd64.deb
# Сервис перезапускается автоматически
```

Конфиг `/etc/vocala/config.yaml` сохраняется при обновлении.

**Обновление до 0.9 с включённой записью:** сначала резервная копия `/var/lib/vocala`; `apt install ffmpeg`, если пакетный менеджер не поставил его сам (сведение дорожек); убрать `recording.retention_days` из config.yaml (теперь это срок хранения расшифровок); затем открыть **Admin → Recording**: первая уборка ждёт подтверждения и показывает, что будет удалено.

### Корпоративная установка (Authentik)

Одна Vocala на компанию, вход корпоративной учётной записью:

1. Пакет (0.9+) и nginx, как выше; `apt install ffmpeg`.
2. В Authentik — провайдер OAuth2/OpenID и приложение; redirect URI `https://<сервер>/auth/oauth/<имя провайдера>/callback` (см. [oauth.md](oauth.md)). Провайдер — в `oauth.providers` config.yaml; вход по паролю остаётся рядом.
3. Включить запись (`recording.enabled: true`) и распознавание через платформу: `VOCALA_STT_BACKEND=platform`, `VOCALA_STT_URL=https://api.<платформа>`, `VOCALA_STT_KEY=<служебный ключ с распознаванием совещаний>` — в файле окружения только для root (`EnvironmentFile=` в drop-in systemd).
4. Войти первым: первый пользователь — админ. Остальных админов назначить в **Admin**; кто где записывает — в **Admin → Recording** (по умолчанию: в публичных каналах админы, в остальных — любой).
5. Уход сотрудника — отключить его в **Admin**: сессии, API-токены и открытые звонки обрываются сразу.
6. Агенты платформы: каждый создаёт API-токен в Settings → API tokens и подключает `https://<сервер>/mcp` в платформе как удалённый MCP-сервер.

### Схема сети

```
Интернет
    |
    +-- TCP 443 (HTTPS) --> Nginx --> Vocala :8090
    +-- TCP 80  (HTTP)  --> Nginx (редирект на HTTPS)
    |
    +-- UDP 3478 (TURN)        --> Vocala TURN (напрямую)
    +-- TCP 5349 (TURNS/TLS)   --> Vocala TURNS (напрямую)
    +-- UDP 40000-40200 (RTP)  --> Vocala SFU (напрямую)
```

Nginx проксирует только HTTP/WebSocket. TURN, TURNS и WebRTC media идут напрямую к процессу Vocala.

### Содержимое пакета

| Путь | Описание |
|------|----------|
| `/usr/bin/vocala` | Бинарник сервера |
| `/etc/vocala/config.yaml` | Активный конфиг (не перезаписывается при обновлении) |
| `/etc/vocala/nginx.conf.example` | Пример конфига Nginx |
| `/usr/lib/systemd/system/vocala.service` | Systemd юнит |
| `/usr/share/vocala/web/` | Шаблоны и статика |
| `/usr/share/doc/vocala/` | Документация |
| `/var/lib/vocala/` | Директория данных (SQLite) |
