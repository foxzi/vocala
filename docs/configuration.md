# Configuration / Конфигурация

## English

Vocala is configured via `config.yaml` file and/or environment variables. Env vars override YAML values.

### YAML Configuration

See `config.yaml.example` for a full documented example. Key sections:

```yaml
server:
  addr: ":8090"             # HTTP listen address
  read_timeout: 15          # seconds
  write_timeout: 30
  idle_timeout: 120

database:
  path: "vocala.db"       # SQLite file path
  chat_retention_days: 30   # Auto-delete old chat messages (0 = keep forever)

webrtc:
  nat_ip: ""                # Public IP for ICE candidates (required in Docker)
  udp_port_min: 40000       # Ephemeral UDP port range
  udp_port_max: 40200

turn:
  enabled: false
  ip: ""                    # Public IP for TURN
  port: 3478                # UDP TURN port
  tls_port: 5349            # TLS TURNS port (0 = disabled)
  tls_host: ""              # Domain for TURNS URI (must match TLS cert)
  cert_file: ""             # TLS certificate
  key_file: ""              # TLS private key

auth:
  session_days: 30
  min_password: 8
  cookie_secure: false      # Set true for HTTPS
  rate_limit_rps: 10
  rate_limit_burst: 20

security:
  allowed_origins: []       # Empty = same-origin only

storage:
  backend: "local"          # "local" or "s3"
  local:
    dir: ""                 # empty = "storage" next to the database file
  s3:                       # any S3-compatible storage; the bucket must exist
    endpoint: ""            # host[:port], no scheme
    region: ""
    bucket: ""
    prefix: "vocala/"
    access_key: ""          # prefer VOCALA_S3_ACCESS_KEY
    secret_key: ""          # prefer VOCALA_S3_SECRET_KEY
    insecure: false         # plain HTTP

recording:
  enabled: false            # server-side call recording, off by default
  tmp_dir: ""               # files being written; default <storage dir>/tmp
  max_hours: 4              # stop a forgotten recording (0 = no limit); a hard ceiling
  # Defaults of the admin's settings (Admin → Recording); keys under
  # "locked" cannot be changed in the web interface.
  # settings:
  #   audio_retention_days: "7"
  #   record.public.who: "admin"
  # locked: [record.public.who]

transcription:
  backend: "speaches"       # speaches (own whisper) or platform
  url: ""                   # speech service, e.g. http://whisper:8000; empty = off
  model: "Systran/faster-whisper-medium"  # speaches only
  key: ""                   # platform only; better VOCALA_STT_KEY
  language: "ru"            # empty = detect (speaches) or ru (platform)
```

### Environment Variables

Env vars override YAML settings:

| Variable | Default | Description |
|----------|---------|-------------|
| `VOCALA_ADDR` | `:8090` | HTTP server listen address |
| `VOCALA_DB_PATH` | `vocala.db` | Path to SQLite database file |
| `VOCALA_NAT_IP` | *(disabled)* | Host IP for WebRTC ICE candidates |
| `VOCALA_TURN_IP` | *(disabled)* | Public IP for embedded TURN server |
| `VOCALA_TURN_PORT` | `3478` | TURN UDP port |
| `VOCALA_COOKIE_SECURE` | `false` | Set `true` or `1` for HTTPS |
| `VOCALA_REGISTRATION` | `true` | Set `false` or `0` to disable public registration |
| `VOCALA_STORAGE_DIR` | *(next to the DB)* | Directory for recordings |
| `VOCALA_STORAGE_BACKEND` | `local` | `local` or `s3` |
| `VOCALA_S3_ENDPOINT`, `VOCALA_S3_BUCKET`, `VOCALA_S3_PREFIX`, `VOCALA_S3_REGION` | | S3 location |
| `VOCALA_S3_ACCESS_KEY`, `VOCALA_S3_SECRET_KEY` | | S3 keys |
| `VOCALA_S3_INSECURE` | `false` | `true` for plain HTTP |
| `VOCALA_RECORDING` | `false` | Set `true` or `1` to enable call recording |
| `VOCALA_STT_URL` | *(disabled)* | Speech service for transcripts, e.g. `http://whisper:8000`, or the platform's API domain |
| `VOCALA_STT_MODEL` | `Systran/faster-whisper-medium` | Whisper model |
| `VOCALA_STT_LANGUAGE` | `ru` | Speech language; empty = detect |
| `VOCALA_STT_BACKEND` | `speaches` | `speaches` (own whisper) or `platform` (the platform's transcription API) |
| `VOCALA_STT_KEY` | | Platform API key (`platform` backend) |

### Call Recording

Recording is off by default: turn it on with `recording.enabled: true` or `VOCALA_RECORDING=true`. Who may then record, how long recordings are kept, meetings and the API are set by an admin under **Admin → Recording** (ADR-0002); config.yaml gives the defaults (`recording.settings`) and may lock a key (`recording.locked`). Every change there is logged. By default admins record in public channels and any participant everywhere else (private channels, direct and group calls, meetings); guests never; automatic recording (it starts when the first person joins) is off. Everyone in the call sees a "REC" indicator, and people who join later are told the call is being recorded.

**Keeping recordings** (defaults): participant tracks — 24 hours once the transcript and the mixed file are ready; the mixed file of the whole call — 7 days; transcripts — forever. Recordings with less than 30 s of audio are removed when they stop. After mixing, only admins hear single tracks; only admins download audio (others listen in the browser — a guard against careless sharing, not against a determined listener). Whoever started a recording deletes it, an admin any recording. A participant of a recording, a silent one too, keeps access to it; a channel member sees the channel's recordings while a member. Mixing needs ffmpeg (a dependency of the deb package). The pre-0.9 `retention_days` is read as the transcripts' retention, with a warning: remove it from config.yaml. On a server with recordings from before 0.9 the first retention pass waits for the admin's confirmation (the page shows what it would delete).

**Meetings by link:** **New meeting** in the sidebar makes a room with a title and a link valid for 7 days. Colleagues join under their own name, anyone else as a guest with the name they give (marked "(guest)", warned about recording before the microphone). The organizer can close the meeting to newcomers, issue a new link, remove someone or end it.

**API for the platform's agent:** under Settings → **API tokens** a person creates a personal token (shown once, up to 5, with an expiry). It gives read-only `GET /api/v1/recordings`, `/api/v1/recordings/{id}/transcript`, `/api/v1/search?q=` and an MCP server at `/mcp` (streamable HTTP) with `list_recordings`, `get_transcript`, `search_transcripts` — only what the owner sees, never with admin rights. The platform connects it as a remote MCP server (`remote_http`) with the token in `Authorization: Bearer`. Search matches a piece of a word in any case and needs the `sqlite_fts5` build tag (`make build` and the packages have it). The server writes each participant's audio to its own Ogg/Opus file without re-encoding. Recording stops when someone presses the button again, when the channel has stayed empty for a minute (whoever comes back sooner, e.g. after a page reload, continues the same recording), or after `max_hours`. Channel members find recordings under **Recordings** in the channel header. Everyone who started a recording or has a track in it also finds it under **My recordings** (the button next to Settings), in any channel; this keeps recordings of group calls reachable after their channel is removed. Admins can see every recording, direct calls included, and switch My recordings to **All**. If the server cannot write a participant's file (e.g. a full disk), it tries again 10 seconds later (a WebSocket-audio client is asked to restart its recorder then); the audio in between is lost. Design: [ADR-0001](adr/0001-recording-and-transcription.md).

Regular Android calls use WebRTC like everyone else. An Android client that joined without a microphone and turned it on later sends audio over WebSocket as MediaRecorder chunks instead; that audio is stored as WebM as it arrives (the browser player shows no total length for these files). When a recording starts, the server asks these clients to restart their recorder, because only the start of a stream carries the container header; the client announces each new stream (`ws_media_stream`) before its first chunk.

### Examples

**Development (defaults):**

```bash
make run
# Listens on :8090, DB at ./vocala.db, no TURN
```

**With config file:**

```bash
./vocala -config config.yaml
```

**Docker with HTTPS:**

```bash
cp .env.example .env
# Edit .env: set VOCALA_NAT_IP to your host IP
./nginx/generate-cert.sh ./nginx/certs
docker compose up -d
# Access at https://<your-ip>
```

### TURN Server

The embedded TURN server starts automatically when TURN is enabled and a public IP is configured. `VOCALA_TURN_IP` overrides the configured IP, and `VOCALA_TURN_PORT` overrides the UDP port. If `tls_port`, `tls_host`, `cert_file`, and `key_file` are configured, Vocala also exposes TURNS for TLS-capable clients.

**When to enable TURN:**
- Users are behind corporate firewalls or symmetric NATs
- WebRTC connections fail with "ICE failed" errors
- The server is deployed on the public internet

**When TURN is NOT needed:**
- All users are on the same LAN
- Local development/testing

**TURN credentials** are generated automatically at each startup. A random shared secret is created, and the username `vocala` is used. Credentials are passed to clients through the HTML template -- no manual configuration needed.

### ICE Configuration

The server provides ICE servers to clients via a JavaScript variable injected into the page:

```javascript
// Without TURN:
window.VOCALA_ICE_SERVERS = [
    {"urls": "stun:stun.l.google.com:19302"},
    {"urls": "stun:stun1.l.google.com:19302"}
];

// With TURN:
window.VOCALA_ICE_SERVERS = [
    {"urls": "stun:stun.l.google.com:19302"},
    {"urls": "stun:stun1.l.google.com:19302"},
    {"urls": "turn:203.0.113.1:3478", "username": "vocala", "credential": "<auto-generated>"}
];
```

### Database

SQLite database is created automatically on first run. WAL mode is enabled for concurrent read/write performance. The database file location is controlled by `VOCALA_DB_PATH`.

**Docker:** The database is stored on a named volume (`vocala-data`) at `/app/data/vocala.db`, so data survives container restarts.

### Sessions

- Sessions expire after 30 days
- Expired sessions are cleaned up automatically every hour
- Session tokens are 64-character hex strings (32 bytes of entropy)
- Guest sessions are separate temporary cookies scoped to a single channel and created from `/guest/{token}` links

---

### Storage

Recordings and transcripts go to `storage.backend`: a local directory (default) or any S3-compatible storage — AWS S3, Yandex Object Storage, Selectel, MinIO, SeaweedFS, Garage. The bucket must exist; Vocala checks it at startup. A missing bucket or wrong keys turn recording off with an error in the log, while calls keep working; a storage that does not answer yet (still starting) only gives a warning, and uploads are retried. Files being recorded are written to the local disk first (`recording.tmp_dir`) and uploaded when a participant's track ends. If the storage is down at that moment, the upload is retried for a few minutes; after that the recording is marked failed, the file stays on disk and is uploaded again every 10 minutes until it succeeds. Playback reads the object with range requests, so seeking works. The default prefix is `vocala/`; an endpoint given as a URL (`https://…`) is accepted.

Switching the backend does not move existing recordings: they stay in the old place, still listed, but their audio and transcripts answer 404 until retention removes their rows. Copy them to the new storage under the same keys (`recordings/<id>/...`) if you need them.

### Transcripts

With `transcription.url` set, every finished recording is transcribed by a self-hosted speech service — [speaches](https://github.com/speaches-ai/speaches) with faster-whisper on the CPU, the same setup as our platform. Each participant's track is recognized separately, so the transcript knows who spoke; the lines are laid out on the call's timeline (`[00:01:23] Ivan: …`). One recording at a time, in the background; when it is done, the channel chat gets a notice and **Recordings** shows the text and a `.md` download.

With Docker: set `VOCALA_STT_URL=http://whisper:8000` in `.env` and run `docker compose --profile stt up -d`. The `whisper` service needs up to 4 CPUs and 4 GB of RAM and downloads the model (1.5 GB for medium) from Hugging Face on first start. Audio does not leave your network.

**Through the platform instead.** With `transcription.backend: platform`, `url` set to the platform's API domain (e.g. `https://api.platforma.example`) and a platform API key in `VOCALA_STT_KEY`, Vocala needs no whisper of its own: each track goes to the platform's meeting transcription API (`POST /v1/audio/jobs`, platform ADR-0061), which recognizes it at low priority, behind its users' voice input. A service key from *Administration → Service keys* is the one to use; transcription is off for a new key until the admin turns it on and sets the daily minutes. Things to know:

- Timestamps: a platform with nemoagent/platform#85 returns Whisper's phrases and Vocala uses them; an older one answers with one phrase per piece of about 30 s, so a back-and-forth inside half a minute is grouped by speaker.
- The daily limit counts every participant's track: an hour-long call of four is four hours of audio.
- The platform's queue is shared and slow (hours for a long call). A segment may wait up to 6 h + 4× its length.
- The platform has no language detection: an empty language means `ru`; anything but a 2–3 letter code turns transcription off.
- The audio goes to the platform over HTTPS; the platform keeps the text for 7 days.
- A refused key, used-up daily limit or unreachable platform postpones transcripts without failing them; after the limit Vocala waits until midnight UTC. A running job is remembered (`<tmp>/transcripts/platform-jobs.json`), so a restart does not upload it again.
- A track the platform will never take is skipped with a note in the transcript: WebM tracks of the WebSocket fallback on a platform without nemoagent/platform#85 (it cannot read their length), tracks over 4.5 hours (keep `recording.max_hours` at 4 or less) or longer than the key's whole daily limit.

## Русский

Vocala настраивается через файл `config.yaml` и/или переменные окружения. Переменные окружения перекрывают значения из YAML.

### YAML-конфигурация

Полный пример с комментариями -- `config.yaml.example`. Основные секции:

- `server` -- адрес, таймауты HTTP-сервера
- `database` -- путь к SQLite, `chat_retention_days` (автоочистка чата, 0 = хранить вечно)
- `webrtc` -- NAT IP, диапазон UDP-портов
- `turn` -- встроенный TURN/TURNS сервер, TLS-настройки
- `auth` -- длина сессий, минимальная длина пароля, secure cookie, rate limit
- `security` -- разрешённые origins для WebSocket
- `storage` -- где хранятся записи: `backend` (`local` или `s3`), `local.dir` (по умолчанию `storage` рядом с файлом БД), `s3.*`
- `recording` -- запись звонков: `enabled` (по умолчанию выключена), `max_hours` (жёсткий предел длины записи), `settings` (умолчания настроек админки) и `locked` (ключи, которые в админке не меняются). Прежний `retention_days` читается как срок хранения расшифровок, с предупреждением

### Переменные окружения

| Переменная | По умолчанию | Описание |
|------------|-------------|----------|
| `VOCALA_ADDR` | `:8090` | Адрес HTTP-сервера |
| `VOCALA_DB_PATH` | `vocala.db` | Путь к SQLite |
| `VOCALA_NAT_IP` | *(выключен)* | IP хоста для WebRTC ICE candidates |
| `VOCALA_TURN_IP` | *(выключен)* | Публичный IP для TURN-сервера |
| `VOCALA_TURN_PORT` | `3478` | UDP-порт TURN |
| `VOCALA_COOKIE_SECURE` | `false` | `true` или `1` для HTTPS |
| `VOCALA_REGISTRATION` | `true` | `false` или `0`, чтобы отключить публичную регистрацию |
| `VOCALA_STORAGE_DIR` | *(рядом с БД)* | Каталог для записей |
| `VOCALA_STORAGE_BACKEND` | `local` | `local` или `s3` |
| `VOCALA_S3_ENDPOINT`, `VOCALA_S3_BUCKET`, `VOCALA_S3_PREFIX`, `VOCALA_S3_REGION` | | Где лежат записи в S3 |
| `VOCALA_S3_ACCESS_KEY`, `VOCALA_S3_SECRET_KEY` | | Ключи S3 |
| `VOCALA_S3_INSECURE` | `false` | `true` — обычный HTTP |
| `VOCALA_RECORDING` | `false` | `true` или `1`, чтобы включить запись звонков |
| `VOCALA_STT_URL` | *(выключено)* | Сервис распознавания для расшифровок, например `http://whisper:8000`, или домен API платформы |
| `VOCALA_STT_MODEL` | `Systran/faster-whisper-medium` | Модель Whisper |
| `VOCALA_STT_LANGUAGE` | `ru` | Язык речи; пусто — определять |
| `VOCALA_STT_BACKEND` | `speaches` | `speaches` (свой whisper) или `platform` (API распознавания платформы) |
| `VOCALA_STT_KEY` | | Ключ API платформы (вариант `platform`) |

### Запись звонков

По умолчанию запись выключена: включите её через `recording.enabled: true` или `VOCALA_RECORDING=true`. Кто записывает, сколько хранится, встречи и API настраивает админ в **Admin → Recording** (ADR-0002); config.yaml задаёт умолчания (`recording.settings`) и может закрепить ключ (`recording.locked`), все изменения пишутся в журнал. По умолчанию в публичных каналах записывает админ, в остальных (закрытые каналы, личные и групповые звонки, встречи) — любой участник; гости — никогда; автозапись (стартует при входе первого участника) выключена. У всех в звонке горит индикатор «REC», а вошедшим позже сообщается, что идёт запись.

**Хранение** (умолчания): дорожки участников — сутки после готовых расшифровки и общего файла; общий файл всего звонка — 7 дней; расшифровки — бессрочно. Записи, где звука меньше 30 секунд, удаляются при остановке. После сведения отдельные дорожки слышит только админ; скачивает звук только админ (остальные слушают в браузере — защита от случайной раздачи, не от целенаправленной). Запустивший запись удаляет её, админ — любую. Участник записи, и молчавший тоже, сохраняет к ней доступ; участник канала видит записи канала, пока состоит в нём. Для сведения нужен ffmpeg (зависимость deb-пакета). На сервере с записями до 0.9 первая уборка ждёт подтверждения админа (страница показывает, что будет удалено).

**Встречи по ссылке:** **New meeting** в боковой панели создаёт комнату с названием и ссылкой на 7 дней. Сотрудники заходят под своим именем, остальные — гостями с указанным именем (с пометкой «(guest)» и предупреждением о записи до включения микрофона). Организатор может закрыть вход новым, выдать новую ссылку, удалить участника или завершить встречу.

**API для агента платформы:** в Settings → **API tokens** сотрудник создаёт личный токен (показывается один раз, до 5, со сроком). Он даёт только чтение: `GET /api/v1/recordings`, `/api/v1/recordings/{id}/transcript`, `/api/v1/search?q=` и MCP-сервер на `/mcp` (streamable HTTP) с `list_recordings`, `get_transcript`, `search_transcripts` — только то, что видит владелец, никогда с правами админа. Платформа подключает его как удалённый MCP-сервер (`remote_http`) с токеном в `Authorization: Bearer`. Поиск находит часть слова без учёта регистра; нужен тег сборки `sqlite_fts5` (он есть в `make build` и в пакетах). Сервер пишет звук каждого участника в свой файл Ogg/Opus без перекодирования. Запись останавливается кнопкой, когда канал пустует минуту (кто вернулся раньше, например после перезагрузки страницы, продолжает ту же запись), или через `max_hours`. Записи канала — кнопка **Recordings** в шапке канала. Кто запустил запись или есть в ней со своей дорожкой, найдёт её и в **My recordings** (кнопка рядом с настройками), в любом канале; так записи групповых звонков остаются доступны после удаления их канала. Админ видит все записи, включая личные звонки, и может переключить My recordings на **All**. Если сервер не может записать файл участника (например, кончился диск), он пробует снова через 10 секунд (клиента со звуком через WebSocket в этот момент просят перезапустить запись); звук в промежутке теряется. Решение — [ADR-0001](adr/0001-recording-and-transcription.md).

Обычные звонки с Android идут через WebRTC, как у всех. Если Android-клиент вошёл без микрофона и включил его позже, звук идёт кусками MediaRecorder по WebSocket; он сохраняется в WebM как есть (у таких файлов проигрыватель не показывает общую длину). При старте записи сервер просит такие клиенты перезапустить MediaRecorder: заголовок контейнера есть только в начале потока; о каждом новом потоке клиент сообщает (`ws_media_stream`) перед его первым куском.

### Примеры

```bash
make run                           # Дефолты: :8090, ./vocala.db
./vocala -config config.yaml     # С конфигом
```

### TURN-сервер

Встроенный TURN-сервер запускается автоматически, когда TURN включён и задан публичный IP. `VOCALA_TURN_IP` перекрывает IP из конфига, `VOCALA_TURN_PORT` перекрывает UDP-порт. Если заданы `tls_port`, `tls_host`, `cert_file` и `key_file`, Vocala также поднимает TURNS для клиентов с TLS.

**Когда включать TURN:**
- Пользователи за корпоративными файрволами или symmetric NAT
- WebRTC-соединения падают с ошибкой "ICE failed"
- Сервер развёрнут в публичном интернете

**Когда TURN не нужен:**
- Все пользователи в одной локальной сети
- Локальная разработка/тестирование

**Credentials** генерируются автоматически при каждом запуске и передаются клиентам через HTML-шаблон.

### База данных

SQLite создаётся автоматически при первом запуске. WAL-режим включён для конкурентного чтения/записи. В Docker БД хранится в named volume.

### Сессии

- Сессии истекают через 30 дней
- Протухшие сессии автоматически очищаются каждый час
- Токены -- 64-символьные hex-строки (32 байта энтропии)
- Guest-сессии используют отдельную временную cookie, привязаны к одному каналу и создаются из ссылок `/guest/{token}`

### Хранилище

Записи и расшифровки лежат там, где указывает `storage.backend`: в локальном каталоге (по умолчанию) или в любом S3-совместимом хранилище — AWS S3, Yandex Object Storage, Selectel, MinIO, SeaweedFS, Garage. Бакет должен существовать; Vocala проверяет его при старте. Нет бакета или неверные ключи — запись выключается с ошибкой в логе, а звонки работают; хранилище, которое ещё не отвечает (стартует), даёт только предупреждение, и выгрузки повторяются. Пока идёт запись, файлы пишутся на локальный диск (`recording.tmp_dir`) и выгружаются, когда заканчивается дорожка участника. Если хранилище в этот момент недоступно, выгрузка повторяется несколько минут; не вышло — запись помечается как сбойная, файл остаётся на диске и догружается раз в 10 минут, пока не получится. Воспроизведение читает объект запросами с Range, поэтому перемотка работает. Префикс по умолчанию — `vocala/`; endpoint можно указать и как URL (`https://…`).

Смена хранилища не переносит старые записи: они остаются на прежнем месте, и проиграть их нельзя, пока строки не удалит срок хранения. Если они нужны — скопируйте их в новое хранилище под теми же ключами (`recordings/<id>/...`).

### Расшифровки

Если задан `transcription.url`, каждая законченная запись расшифровывается своим сервисом распознавания — [speaches](https://github.com/speaches-ai/speaches) с faster-whisper на процессоре, как в нашей платформе. Дорожка каждого участника распознаётся отдельно, поэтому расшифровка знает, кто говорил; строки раскладываются по времени звонка (`[00:01:23] Иван: …`). По одной записи, в фоне; по готовности в чат канала приходит сообщение, а в **Recordings** — текст и скачивание `.md`.

В Docker: `VOCALA_STT_URL=http://whisper:8000` в `.env` и `docker compose --profile stt up -d`. Сервису `whisper` нужно до 4 процессоров и 4 ГБ памяти; модель (1,5 ГБ для medium) скачивается с Hugging Face при первом запуске. Звук не покидает вашу сеть.

**Через платформу.** С `transcription.backend: platform`, адресом API платформы в `url` (например `https://api.platforma.example`) и ключом API платформы в `VOCALA_STT_KEY` свой whisper не нужен: каждая дорожка уходит в API распознавания совещаний платформы (`POST /v1/audio/jobs`, ADR-0061 платформы), где распознаётся с низким приоритетом, после голосового ввода её пользователей. Нужен служебный ключ («Администрирование → Служебные ключи»); у нового ключа распознавание выключено, пока администратор его не включит и не задаст минуты в сутки. Что учесть:

- Время: платформа с nemoagent/platform#85 отдаёт фразы whisper, и Vocala берёт их; старая — по фразе на кусок около 30 секунд, тогда обмен репликами внутри полуминуты группируется по говорящим.
- Суточный предел считает дорожку каждого участника: час звонка на четверых — четыре часа звука.
- Очередь платформы общая и медленная (длинный звонок — часы). Сегмент ждёт до 6 ч + 4× его длины.
- Определять язык платформа не умеет: пустой язык — `ru`; не код из 2–3 букв — распознавание выключается.
- Звук уходит на платформу по HTTPS; текст платформа хранит 7 дней.
- Отказ ключа, исчерпанный предел или недоступная платформа откладывают расшифровку, а не проваливают её; после предела Vocala ждёт полуночи по UTC. Идущее задание запоминается (`<tmp>/transcripts/platform-jobs.json`), перезапуск не выгружает его заново.
- Дорожка, которую платформа не возьмёт никогда, пропускается с пометкой в расшифровке: WebM запасного пути через WebSocket на платформе без nemoagent/platform#85 (она не может прочитать их длину), дорожки длиннее 4,5 часа (держите `recording.max_hours` не больше 4) или длиннее всего суточного предела ключа.
