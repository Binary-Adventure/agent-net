# agent-net

agent-net соединяет агентов OpenCode в двух LAN-воркспейсах напрямую, peer-to-peer: демон на Go только со стандартной библиотекой, взаимный TLS, надёжный файловый инбокс и возобновляемая передача датасетов с проверкой SHA-256, плюс stdio MCP-сервер с 11 инструментами; необязательный relay-сервер (хаб) переносит между узлами сообщения и session-RPC.

[![ci](https://github.com/Binary-Adventure/agent-net/actions/workflows/ci.yml/badge.svg)](https://github.com/Binary-Adventure/agent-net/actions/workflows/ci.yml) [![license: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE) [![go 1.22](https://img.shields.io/badge/go-1.22-00ADD8.svg)](go.mod)

[English](README.md) · [Русский](README.ru.md)

## Зачем это

У меня работают агенты OpenCode в двух воркспейсах на двух Windows-машинах в локальной сети, и мне нужно было, чтобы они пересылали друг другу сообщения и датасеты без брокера, общего сервера и порта, открытого в интернет. Каждый день я отправляю датасет или команду от одного агента другому и читаю ответ в том же треде; чат-релей или общая папка не дают ни надёжного инбокса с арендой сообщений, ни передач с проверкой контрольной суммы и возобновлением, ни пробуждения нужной сессии OpenCode.

## Статус

Работает:

- Демон `agentnet run` на LAN-адресе прослушивания (пример `192.168.0.100:7420`) с взаимной аутентификацией TLS 1.3 по самоподписанным идентичностям узлов Ed25519; адреса пиров должны быть в подсети адреса прослушивания.
- Локальный API на `127.0.0.1:7422` с bearer-токеном, который перезаписывается при каждом запуске демона, и проверкой заголовка `Host`.
- Надёжный файловый инбокс с ящиками (mailbox), арендой на 10 минут, long-poll `inbox_wait`, `inbox_ack` и фильтрами по треду.
- Возобновляемая передача датасетов по LAN-пирам: один файл или каталог, упакованный в детерминированный tar; только из `share_roots`, проверка SHA-256, безопасная распаковка, лимит по умолчанию 20 GiB, 2 одновременные передачи в каждом направлении.
- Stdio MCP-сервер `agentnet mcp -c config.json` с 11 инструментами; OpenCode запускает его на каждую сессию.
- Реестр сессий `sessions.json` с открытыми и закрытыми сессиями, принятием существующей сессии OpenCode по id или заголовку, автосозданием сессии на бесплатной DeepSeek V4.1 Flash и пробуждением через `opencode api`.
- CLI `version | init | info | trust | run | mcp | relay | send | wait`; `agentnet version` печатает `agentnet <version> <os>/<arch>`, а `agentnet relay -c relay.json` запускает relay-сервер (`-print-id` создаёт или загружает идентичность relay, печатает 26-символьный `relay_id` и завершается).
- Тесты запускаются через `go test -race ./...`; `.github/workflows/ci.yml` выполняет `go vet ./...` и `go test -race ./...` на Ubuntu с Go 1.22.
- Релизные сборки: `.github/workflows/release.yml` на теге `v*` выполняет `go vet ./...` и `go test -race ./...`, кросс-компилирует stripped-сборки под `windows/amd64` (`agentnet-windows-amd64.zip`: `agentnet.exe`, `agentnet.bat`, `agentnet-autostart.ps1`, `LICENSE`, `GO-LICENSE`) и `linux/amd64` (`agentnet-linux-amd64.tar.gz`: `agentnet`, `LICENSE`, `GO-LICENSE`), пишет `SHA256SUMS` и создаёт GitHub Release через `gh`.
- Установщики: `scripts/install.ps1` и `scripts/install.sh` скачивают последний релизный архив вместе с `SHA256SUMS`, проверяют SHA-256 и ставят бинарник (`%LOCALAPPDATA%\agentnet` и пользовательский PATH в Windows, `~/.local/bin` в Linux).
- Relay-сервер `agentnet relay -c relay.json`: при первом запуске создаёт самоподписанную TLS-идентичность Ed25519 и обслуживает сетевой HTTP API с общим `network_token`, складывает офлайн-конверты на диск с очисткой по TTL и квотой на узел; тесты в `internal/relay/relay_test.go` (join, send, poll, ack, broadcast, авторизация, лимиты, TTL, закреплённый relay ID).
- Деплой relay: `.github/workflows/deploy-relay.yml` — ручной workflow `workflow_dispatch` (параметр `listen`, по умолчанию `0.0.0.0:8443`), который собирает stripped-бинарник linux/amd64, копирует его на VPS по SSH, создаёт `relay.json` с `VPS_RELAY_TOKEN`, если файла ещё нет, ставит и перезапускает systemd-юнит `agentnet-relay.service` и печатает `relay_id`; секреты репозитория `VPS_HOST`, `VPS_USER`, `VPS_SSH_KEY`, `VPS_RELAY_TOKEN`, необязательный `VPS_PORT` (по умолчанию 22), необязательная переменная `VPS_APP_DIR` (по умолчанию `/opt/agentnet-relay`).
- Сетевой режим: необязательный блок `network` в конфиге заставляет `agentnet run` подключаться к relay, long-poll-ить его, объединять узлы relay с LAN-пирами, маршрутизировать `msg_send` и синхронные запросы `sys.info`/`sessions.*` через relay, передавать входящие `agent.msg` в локальный инбокс и пробуждение, а также подтверждать обработанные конверты; офлайн-узлы получают накопленные конверты при переподключении; тесты в `internal/node/network_test.go` (сообщение/ответ, RPC `sys.info` и `sessions.list`, офлайн-spool, требование идентичности).

Не сделано:

- Нет удалённой оболочки: сообщение `command` — это текст, с которым принимающий агент работает по правилам своего `AGENTS.md`; эндпоинта для выполнения команд нет.
- Нет обнаружения: LAN-пиры — статические записи в конфиге (используйте DHCP-резервирование на роутере); узлы в разных сетях связываются только через relay, не напрямую.
- Нет передачи датасетов через relay: `dataset_send` на сетевой узел возвращает `bad_request` с `dataset transfer over relay is not implemented yet`; передача датасетов по LAN не изменилась.
- Нет синхронизации/зеркалирования: каждый вызов `dataset_send` отправляет один файл или каталог, а relay-сервер хранит только конверты, не потоки датасетов.
- Это не Go-библиотека: все пакеты лежат в `internal/`; интерфейс — бинарник и MCP-сервер.
- Пробуждение через `opencode api` проверено вживую в обоих воркспейсах, включая автосозданные сессии на бесплатной модели и явный выбор сессии.

## Запуск

Требуется: Go 1.22 или новее (`go.mod`) для сборки из исходников; готовые бинарники для `windows/amd64` и `linux/amd64` публикуются в GitHub Releases, а однострочные установщики скачивают их с GitHub (нужен доступ к GitHub). Две машины в одной подсети LAN, TCP-порт из `listen` доступен на каждой (пример `:7420`; откройте его в фаерволе) и свободный TCP `127.0.0.1:7422` для локального API. Пакетные и PowerShell-скрипты в `scripts/` рассчитаны на Windows; CI запускает тесты на Ubuntu. OpenCode CLI с `opencode api` нужен только для пробуждения сессий (`opencode_cmd`); без него сообщения ждут в инбоксе, пока агент не вызовет `inbox_wait`. Relay-серверу нужен доступный TCP-порт (по умолчанию `8443`) и общий `network_token`; вместо доменного имени он использует самоподписанную TLS-идентичность. Сетевому режиму на узле нужны идентичность узла (`agentnet init`) и доступный relay (`relay_url`, `relay_id`, `network_token`). Внешние сервисы, база данных и сторонние зависимости Go не используются.

Установка последнего релиза одной командой:

```powershell
# Windows: скачивает zip последнего релиза и SHA256SUMS, проверяет SHA-256, ставит в %LOCALAPPDATA%\agentnet и добавляет каталог в пользовательский PATH
irm https://raw.githubusercontent.com/Binary-Adventure/agent-net/main/scripts/install.ps1 | iex
```

```sh
# Linux x86_64: скачивает релиз linux-amd64 и SHA256SUMS, проверяет SHA-256, ставит в ~/.local/bin
curl -fsSL https://raw.githubusercontent.com/Binary-Adventure/agent-net/main/scripts/install.sh | sh
```

Параметры установщика Windows: `-Version vX.Y.Z` выбирает тег релиза, `-InstallDir DIR` меняет каталог установки, `-AssetPath` вместе с `-SumsPath` ставит из локальных файлов, `-NoPath` пропускает добавление в пользовательский PATH. Параметры установщика Linux: `--version=vX.Y.Z` и `--dir=DIR`; он поддерживает только linux x86_64 и печатает подсказку про PATH, если `~/.local/bin` не в PATH.

После установки откройте новый терминал, чтобы применился PATH, и выполните ниже шаги с конфигом, init, trust и run, пропустив строку сборки.

Или сборка из исходников и запуск (Windows cmd; в другой ОС замените `copy` на `cp` и уберите `.exe`):

```bat
rem скопируйте пример конфига и задайте name, listen, data_dir, incoming_dir, share_roots и peers
copy config.example.json config.json
rem соберите бинарник; scripts\build.bat делает то же самое и пакует dist\agentnet-dist.zip
go build -trimpath -ldflags "-s -w" -o agentnet.exe .\cmd\agentnet
rem создайте node.key и node.crt в data_dir и выведите ID этого узла
agentnet.exe init -c config.json
rem выведите ID и адрес прослушивания этого узла, чтобы ввести их на другой машине
agentnet.exe info -c config.json
rem доверьтесь пиру на обеих машинах по его 26-символьному ID из agentnet info
agentnet.exe trust -c config.json <peer-id> <peer-name> <peer-ip>:7420
rem запустите демон; он работает в переднем плане до остановки по Ctrl+C
agentnet.exe run -c config.json
```

Во втором терминале, после запуска демона:

```bat
rem запросите sys.ping у доверенного пира по mTLS
agentnet.exe send -c config.json --to <peer-name> --method sys.ping
rem ждите сообщения из инбокса до 30 с; печатает JSON и не подтверждает (не делает ack) их
agentnet.exe wait -c config.json -timeout 30
```

Relay-сервер на ПК (отдельно от LAN-пиров):

```bat
rem скопируйте конфиг relay и задайте длинный случайный network_token
copy relay.example.json relay.json
rem запустите relay; он печатает relay_id и работает в переднем плане до остановки по Ctrl+C
agentnet.exe relay -c relay.json
```

По умолчанию relay слушает `0.0.0.0:8443` и при первом запуске создаёт идентичность Ed25519 в `identity_dir`; домен не нужен, потому что клиенты закрепляют 26-символьный `relay_id`. Откройте порт прослушивания в фаерволе Windows; за NAT пробросьте порт на роутере. `agentnet.exe relay -c relay.json -print-id` при необходимости создаёт идентичность, печатает `relay_id` и завершается. Чтобы разместить relay на VPS, запустите вручную workflow `deploy-relay` (`.github/workflows/deploy-relay.yml`); подробности — в разделе Relay-сервер в «Как устроено».

Подключение узла к relay (сетевой режим):

```bat
rem скопируйте пример конфига с блоком network и задайте relay_url, relay_id и network_token
copy config.network.example.json config.json
rem блоку network нужна идентичность узла; создайте её, если у этого узла её ещё нет
agentnet.exe init -c config.json
rem запустите демон; он подключается к relay и long-poll-ит его до остановки по Ctrl+C
agentnet.exe run -c config.json
```

`network.relay_id` — 26-символьный ID, который печатает `agentnet relay -print-id`, `network.relay_url` — адрес relay вида `https://host:port`, а `network.network_token` совпадает с `network_token` на relay. `peers` может оставаться пустым: имена узлов приходят из списка узлов relay. Узел может держать LAN-записи в `peers` и одновременно использовать relay для остальных целей.

## Реальный вывод

```text
agentnet.exe send -c config.json --to pc-b --method sys.ping
{"pong":true}
```

## Поддерживаемые входные данные

| Входные данные | Формат | Чем проверено |
|---|---|---|
| Сообщение агента | Тело JSON `agent.msg` с `mailbox`, `kind` (`message`, `command`, `reply`), `thread`, `reply_to`, `session`, `text`, `data`; `text` + `data` до 256 KiB | Двухузловые тесты в `internal/node/node_test.go`; живой обмен между двумя воркспейсами |
| Хранилище сообщений | Один JSON-файл на сообщение в `<data_dir>/inbox/<mailbox>/<id>.json`; id из 32 hex-символов | `internal/inbox/inbox_test.go` (аренда, ожидание, ack) |
| Датасет: один файл | Любой обычный файл внутри `share_roots`, передаётся потоком как есть, с возобновлением по `X-Offset` и проверкой SHA-256 | `internal/node/xfer_test.go` (круговой тест файла и каталога, возобновление после обрыва, несовпадение контрольной суммы, небезопасный tar, путь вне share_roots, превышение размера) |
| Датасет: каталог | Несжатый детерминированный tar через `archive/tar`: отсортированный обход, только обычные файлы и каталоги, фиксированные права и mtime | `internal/xfer/xfer_test.go` (`TestPackDirDeterministicAndExtract`), тесты небезопасного tar в `internal/node/xfer_test.go` |
| Сессия OpenCode | Запись в `sessions.json`; HTTP API OpenCode CLI через `opencode api` (`POST /api/session`, `POST /api/session/{id}/prompt`, `GET /api/session`) | `internal/sessions/sessions_test.go` с фейковым runner; живое создание, закрытие и список в одном воркспейсе |
| Join в relay | JSON-тело `POST /v1/relay/join` `{id, name}`; `id` — 26-символьный ID узла, `name` до 64 символов | `internal/relay/relay_test.go` (`TestJoinSendPollAckBroadcast`) |
| Конверт relay | JSON-конверт (`v` 1, `id` из 32 hex-символов, `type` request/response/event, `from` — 26-символьный ID узла, совпадающий с `X-Agentnet-Node`, если заголовок задан, `to` — ID узла или `*` для broadcast); не больше `max_envelope_bytes`, по умолчанию 1 MiB | `internal/relay/relay_test.go` (`TestJoinSendPollAckBroadcast`, `TestRelayAuthLimitsAndTTL`) |
| Сетевой клиент узла | Необязательный блок `network` из `config.network.example.json` (`relay_url`, `relay_id`, `network_token`, `poll_wait_s`); события-конверты и синхронный RPC через relay | `internal/node/network_test.go` (сообщение/ответ, RPC `sys.info` и `sessions.list`, офлайн-spool при переподключении, требование идентичности) |

Всё, чего здесь нет, не принимается.

## Как устроено

### Транспорт и доверие

`agentnet init` создаёт ключ Ed25519 и самоподписанный сертификат X.509 в `<data_dir>` (`node.key`, `node.crt`). ID узла — это строчная base32-кодировка без паддинга первых 16 байт SHA-256 от открытого ключа сертификата (26 символов); `name` — просто метка. `agentnet info` печатает ID, а `agentnet trust` добавляет или обновляет запись `{name, id, addr}` в файле конфига.

Каждое соединение с пиром — HTTPS с TLS 1.3 и клиентскими сертификатами с обеих сторон. Каждая сторона вычисляет ID узла из сертификата другой стороны и сверяет его с доверенными ID в `peers`; проверка цепочки отключена, потому что сертификаты самоподписанные. Конверт, у которого `from` не совпадает с ID пира, аутентифицированным по TLS, или у которого `to` не этот узел, отклоняется с `unauthorized`. Простой HTTP существует только для тестов на loopback без идентичности; для `listen` или адреса пира не на loopback идентичность нужна уже при старте, а `PUT /v1/xfer/{tid}` всегда требует TLS-пира.

При старте узел находит интерфейс, которому принадлежит IP из `listen`, и отклоняет любой адрес пира вне его подсети. HTTP-транспорты к пирам ставят `Proxy: nil`, поэтому переменные окружения с прокси игнорируются, а демон пишет в лог исходный IP, который ОС выбирает для каждого пира, и предупреждает, если он отличается от `listen`. Обнаружения в LAN нет: LAN-пиры — статические записи в конфиге; узлы relay берутся из списка узлов relay (см. Сетевой режим).

### Инбокс и диалог

Трафик агентов асинхронный: LAN-пиру `msg_send` отправляет событие `agent.msg` (`POST /v1/msg`), и пир отвечает 202 только после того, как файл сообщения оказался на диске; узлу relay конверт кладётся в spool relay (см. Сетевой режим). Хранилище держит один JSON-файл на сообщение в `<data_dir>/inbox/<mailbox>/<id>.json`, запись идёт через временный файл и переименование; повторный id конверта игнорируется. `inbox_wait` блокируется, пока не придёт подходящее сообщение или не истечёт `timeout_s` (по умолчанию 60 с, ограничен `wait_max_s`, по умолчанию 120 с), и берёт выданные сообщения в аренду на 10 минут; `inbox_ack` удаляет их. Аренда живёт в памяти, поэтому неподтверждённые сообщения возвращаются после истечения аренды или перезапуска демона. `kind` — `message`, `command` или `reply`; `thread` по умолчанию равен id нового сообщения, а ответ использует тот же тред и ставит `reply_to` в id исходного сообщения. CLI-команда `wait` вызывает `inbox_wait` и не делает ack.

Удалённая `command` — это только сообщение: удалённого выполнения нет. Входящие текст и данные считаются недоверенными; что может запустить команда, определяет `AGENTS.md` принимающего воркспейса. Инструкции MCP и описания всех инструментов повторяют ограничение по модели: задачи и ответы, запущенные через agent-net, используют только `opencode-go/deepseek-v4.1-flash` или бесплатные модели, а создание сессии принимает только `opencode/deepseek-v4.1-flash-free` (по умолчанию) или `opencode-go/deepseek-v4.1-flash`. Сам agent-net модель не вызывает, и удалённый текст не может разрешить другого провайдера или модель.

### Передача датасетов

`dataset_send` разворачивает путь через симлинки и отклоняет всё вне `share_roots` с `unauthorized`. Обычный файл отправляется как есть; каталог пакуется в `<data_dir>/staging/<statusID>.tar` детерминированным tar (отсортированный обход, фиксированные права и mtime, без uid/gid/uname). Отправитель хеширует результат SHA-256 и вычисляет сетевой id `tid` как hex первых 16 байт `SHA-256(content SHA-256 || receiver ID || name)`, поэтому повторная отправка того же датасета после сбоя продолжает ту же передачу.

Отправитель вызывает `xfer.offer` с `{tid, name, kind, size, sha256, mailbox, thread, note}` и получает `{accept, offset}`, затем передаёт поток `PUT /v1/xfer/{tid}` с этого смещения с заголовком `X-Offset`. Сетевые ошибки повторяются через 2, 4, 8, 16 и 32 с, с повторным offer, чтобы узнать текущее смещение. Получатель проверяет, что пир доверенный, размер укладывается в `max_dataset_bytes`, имя — один безопасный элемент пути, а `X-Offset` равен текущему размеру частичного файла (иначе 409 с текущим смещением). Байты дописываются в `<incoming_dir>/.partial/<tid>` с дедлайном простоя на чтение 60 с, который обновляется каждые 1 MiB прочитанного, и без общего таймаута. По завершении получатель проверяет SHA-256 всего файла, затем переносит файл в `<incoming_dir>/<peer-name>/<name>` или распаковывает tar в `<incoming_dir>/<peer-name>/<name>/`, добавляя при совпадении суффикс `-<tid[:8]>`. Распаковка tar принимает только обычные файлы и каталоги, отклоняя абсолютные пути, `..`, ссылки и специальные файлы, и останавливается, если распакованные байты превышают заявленный размер. Получатель пишет `.meta/<tid>.json` и доставляет сообщение в инбокс вида `dataset` с путём, размером, SHA-256 и заметкой. Частичные файлы старше 24 ч удаляются при старте.

В каждом направлении одновременно идут две передачи; лишние исходящие встают в очередь, а лишние входящие получают `busy`. `transfer_status` читает прогресс из памяти (до 500 записей, теряются при перезапуске демона); `dataset_list` читает записи о полученных датасетах с диска.

### Сессии и пробуждение

Демон ведёт `sessions.json` (путь из `sessions_file`, по умолчанию рядом с `data_dir`) с записями `{id, name, model, open, created_at, last_used, created_by}`; каждая операция перечитывает файл и пишет его атомарно. `open` означает, что сессия участвует во входящих `agent.msg`; закрытая сессия пропускается и в OpenCode не архивируется. `session_open` и `session_close` переключают флаг; если id или имя ещё не зарегистрированы, они ищут существующую сессию OpenCode через `opencode api` (по id, затем по заголовку), принимают её в реестр и отклоняют модели, отличные от двух разрешённых.

Когда приходит сообщение и задан `opencode_cmd`, демон ставит пробуждение в очередь. Один обработчик выбирает цель: явное поле `session` в `msg_send` или `@session:<name|id>` / `[session:<name|id>]` в тексте; `new` принудительно создаёт новую сессию; иначе берётся открытая сессия с самым свежим `last_used`; если открытых сессий нет, создаётся сессия с именем `agentnet-<peer>-<UTC timestamp>` на бесплатной модели DeepSeek V4.1 Flash и `created_by: auto`. Явная цель, не найденная в реестре, пишет предупреждение в лог и не откатывается на другую сессию. Пробуждение вызывает `opencode api post /api/session` для создания и `POST /api/session/{id}/prompt` с `delivery: "queue"` для доставки; в промпте есть id сообщения, тред, mailbox, kind, текст и данные, а также указание агенту забрать сообщение через `inbox_wait`, подтвердить через `inbox_ack` и ответить через `msg_send` с тем же тредом и `reply_to`. Очередь пробуждений вмещает 64 ожидающих промпта.

Если `opencode_cmd` заканчивается на `.cmd` или `.bat`, runner находит рядом `node_modules\@opencode\cli\bin\opencode.exe` и запускает его вместо обёртки; иначе запускает указанный путь. `sessions_list` опрашивает локальный реестр и всех пиров (таймаут 3 с на пира, с полем ошибки для каждого пира); `session_create`, `session_open` и `session_close` принимают `to`, чтобы вызвать `sessions.create` или `sessions.set_open` у LAN-пира или узла relay.

### Инструменты MCP

`agentnet mcp -c config.json` — это stdio-сервер JSON-RPC 2.0 (одно сообщение на строку), который OpenCode запускает на каждую сессию. Он не открывает сетевой порт; он читает `<data_dir>/local.token` и пересылает `tools/call` в локальный API демона на `127.0.0.1:7422`. В stdout идут только ответы JSON-RPC, логи — в stderr. Результаты инструментов — MCP-контент типа text с JSON внутри.

- `peers_list` — LAN-пиры и узлы relay с `id`, `addr` (пустой для узлов relay), `online` и `version` по пробе `sys.info` с таймаутом 2 с.
- `msg_send` — отправить сообщение, команду или ответ LAN-пиру или узлу relay; необязательные `thread`, `reply_to`, `data` и цель `session` (`id`, `name` или `new`).
- `inbox_wait` — ждать сообщения в mailbox (необязательно из одного треда), беря их в аренду на 10 минут; возвращает до `max` сообщений (по умолчанию 10, максимум 100).
- `inbox_ack` — удалить обработанные сообщения по id.
- `dataset_send` — поставить файл или каталог из `share_roots` на передачу LAN-пиру; сразу возвращает `transfer_id`, а сетевой узел отклоняет с `bad_request` (`dataset transfer over relay is not implemented yet`).
- `transfer_status` — список исходящих и входящих передач или одной по `transfer_id`, с `bytes`, `total`, `state` и `error`.
- `dataset_list` — датасеты, полученные от пиров.
- `sessions_list` — реестры сессий локальный, LAN-пиров и узлов relay, при необходимости для одного `peer`.
- `session_create` — создать сессию локально или у пира (`to`), по умолчанию на бесплатной DeepSeek V4.1 Flash.
- `session_open` — пометить сессию открытой, при необходимости приняв существующую сессию OpenCode в реестр.
- `session_close` — пометить сессию закрытой, чтобы входящие сообщения её пропускали.

### Relay-сервер

`agentnet relay -c relay.json` запускает отдельный хаб, который копит конверты для узлов, обращающихся к нему по HTTPS. Он не читает `config.json`; его конфиг содержит поля из `relay.example.json`. При первом запуске он создаёт самоподписанную идентичность Ed25519 в `identity_dir` (`node.key`, `node.crt`) и использует её для TLS 1.3; домен не нужен, потому что клиент закрепляет 26-символьный `relay_id`, вычисленный так же, как ID узла. `-print-id` создаёт или загружает идентичность, печатает `relay_id` и завершается. Запросы авторизуются через `Authorization: Bearer <network_token>`, а ID узла-отправителя передаётся в теле; клиентские сертификаты relay не запрашивает.

HTTP API на TLS-листенере:

- `GET /v1/relay/info` — возвращает `relay_id`, `version` и `proto`; токен не нужен.
- `POST /v1/relay/join` — тело `{id, name}` с 26-символьным ID узла и именем до 64 символов; регистрирует или обновляет узел и возвращает `relay_id` и список узлов.
- `GET /v1/relay/nodes` — известные узлы с `online` (виден в течение 45 с) и `last_seen`.
- `POST /v1/relay/send` — тело — один JSON-конверт: `v` должен быть 1, `id` — 32 hex-символа в нижнем регистре, `type` — `request`, `response` или `event`, `from` — 26-символьный ID узла, `to` — ID узла или `*`. Если задан заголовок `X-Agentnet-Node`, `from` должен с ним совпадать. Повторный id конверта не ставится в очередь ещё раз; ответ — `{queued, duplicate}`. Тело больше `max_envelope_bytes` получает 413 `too_large`; переполненная очередь получателя — 429 `quota_exceeded`.
- `GET /v1/relay/poll?node=&wait=` — узел должен быть зарегистрирован через join; ждёт до `wait` секунд (по умолчанию и максимум `poll_wait_max_s`, 25) накопленные конверты и возвращает `{messages}`. Конверты лежат на диске до ack, поэтому неподтверждённые возвращаются при следующем poll.
- `POST /v1/relay/ack` — тело `{node, ids}`; удаляет указанные файлы конвертов и возвращает `{acked}`.

Все эндпоинты, кроме `info`, требуют bearer-токен; без токена или с неверным токеном — 401 `unauthorized`, на некорректные данные — 400 `bad_request`. Накопленные конверты — это файлы в `<data_dir>/spool/<recipient-id>/<envelope-id>.json`, запись идёт через временный файл и переименование; каждый живёт `message_ttl_hours` часов (по умолчанию 168), просроченные удаляются при старте, раз в минуту и при чтении или записи очереди, а очередь каждого получателя ограничена `max_envelopes_per_node` (по умолчанию 500). Реестр узлов — `<data_dir>/nodes.json`.

Узлы обращаются к этому API, когда в конфиге задан необязательный блок `network` (см. Сетевой режим ниже). Relay копит только конверты и не имеет эндпоинта потоковой передачи датасетов.

Деплой на VPS без домена: `.github/workflows/deploy-relay.yml` запускается вручную (`workflow_dispatch`) с параметром `listen` (по умолчанию `0.0.0.0:8443`). Он собирает stripped-бинарник linux/amd64, копирует его через scp в `VPS_APP_DIR` (по умолчанию `/opt/agentnet-relay`), создаёт там `relay.json` из параметра и `VPS_RELAY_TOKEN`, только если файла ещё нет, ставит systemd-юнит `agentnet-relay.service` (`agentnet relay -c <VPS_APP_DIR>/relay.json`, перезапуск при сбое), включает и перезапускает его и печатает `relay_id`. Обязательные секреты репозитория — `VPS_HOST`, `VPS_USER`, `VPS_SSH_KEY` и `VPS_RELAY_TOKEN`; `VPS_PORT` (по умолчанию 22) необязателен, `VPS_APP_DIR` — необязательная переменная репозитория. Идентичность остаётся самоподписанной и закрепляется по `relay_id`; откройте порт relay в фаерволе VPS.

### Сетевой режим

Когда в `config.json` есть необязательный блок `network` (поля в `config.network.example.json`), `agentnet run` требует идентичность узла от `agentnet init` и создаёт клиент relay. Клиент подключается по HTTPS к `relay_url`, закрепляет сертификат relay по `relay_id`, шлёт `Authorization: Bearer <network_token>` и `X-Agentnet-Node: <node id>` и вызывает `POST /v1/relay/join` с `{id, name}`. Неудачный join или poll пишет предупреждение в лог, сбрасывает флаг подключения и повторяет попытку через 2 с.

Фоновый цикл long-poll-ит `GET /v1/relay/poll?node=<id>&wait=<poll_wait_s>` (по умолчанию 25, допустимый диапазон 0..25). Для каждого полученного конверта он проверяет конверт, игнорирует не адресованные этому узлу, передаёт события `agent.msg` в тот же обработчик, что и LAN-сообщения (локальный инбокс и пробуждение), выполняет входящие запросы теми же обработчиками и отправляет конверт-ответ обратно через relay, а обработанные конверты подтверждает через `POST /v1/relay/ack`. Событие, обработчик которого упал с `internal`, `busy` или `timeout`, остаётся неподтверждённым и доставляется повторно при следующем poll. После каждого poll цикл обновляет список узлов через `GET /v1/relay/nodes`. Конверты, отправленные офлайн-узлу, ждут в spool relay (TTL и квота на узел) и доставляются при его переподключении.

Демон ищет цель сначала в LAN-`peers` (по имени или ID), затем по ID или имени узла relay из последнего списка узлов; узлы relay видны как пиры с пустым адресом. `peers_list` и `sessions_list` объединяют LAN-пиры и узлы relay, а `peers_list` выставляет `online` по пробе `sys.info`, поэтому офлайн-узел relay показывает `online: false` после таймаута 2 с. Исходящие события `msg_send` и синхронные запросы (`sys.info`, `sessions.list`, `sessions.create`, `sessions.set_open`) к узлу relay идут через relay: запрос получает 32-hex id конверта, отправляется через `/v1/relay/send` и ждёт конверт-ответ с совпадающим `reply_to` до таймаута запроса (30 с по умолчанию, 60 с максимум). Запрос к офлайн-узлу поэтому завершается ошибкой `timeout`. LAN-пиры по-прежнему работают напрямую по mTLS.

Relay API принимает `to: "*"` для broadcast, но `msg_send` адресует один узел. Передача датасетов через relay не реализована: `dataset_send` на узел relay возвращает `bad_request` с `dataset transfer over relay is not implemented yet`, и у relay нет эндпоинта потоковой передачи датасетов; передача датасетов по LAN не изменилась.

## Настройка и структура

<details>
<summary>Поля конфига, конфиг relay, сетевой конфиг, регистрация MCP в OpenCode, протокол и структура данных</summary>

Поля конфига (`config.example.json`):

- `name` — метка этого узла; не должна содержать пробельных символов.
- `listen` — LAN-IP и порт для приёма пиров, например `192.168.0.100:7420`; должен быть IP, назначенный локальному интерфейсу.
- `local_api` — loopback-адрес локального API; по умолчанию `127.0.0.1:7422`; должен быть loopback-IP.
- `data_dir` — обязателен; здесь лежат идентичность, токен, инбокс и staging.
- `incoming_dir` — полученные датасеты; по умолчанию `<data_dir>/incoming`.
- `share_roots` — пути, из которых `dataset_send` может читать; всё вне них отклоняется.
- `max_dataset_bytes` — по умолчанию `21474836480` (20 GiB).
- `opencode_cmd` — путь к исполняемому файлу OpenCode CLI; нужен для инструментов сессий и пробуждения; если пуст, пробуждение по входящему сообщению ничего не делает.
- `workspace_dir` — каталог воркспейса для сессий OpenCode; относительные пути разрешаются от домашнего каталога пользователя.
- `sessions_file` — по умолчанию `sessions.json` рядом с `data_dir`.
- `network` — необязательный блок клиента relay (`config.network.example.json`); требует идентичность узла от `agentnet init`; без него узел работает только в LAN.
- `wait_max_s` — предел для таймаутов `inbox_wait`; по умолчанию `120`.
- `peers` — список `{name, id, addr}`; `id` — 26-символьный ID узла, `addr` — `IP:port`.

Поля сетевого конфига (`network` в `config.network.example.json`):

- `relay_url` — HTTPS-адрес relay, например `https://relay.example.net:8443`; должен быть `https://`-URL.
- `relay_id` — 26-символьный ID relay из `agentnet relay -print-id`; закрепляет сертификат relay.
- `network_token` — обязательный общий секрет, совпадающий с `network_token` на relay.
- `poll_wait_s` — время ожидания long-poll в секундах, 0..25; по умолчанию `25`.

Поля конфига relay (`relay.example.json`):

- `listen` — адрес TLS-листенера; по умолчанию `0.0.0.0:8443`.
- `data_dir` — spool, реестр узлов и каталог идентичности по умолчанию; по умолчанию `relay-data`.
- `identity_dir` — каталог TLS-идентичности relay; по умолчанию `<data_dir>/identity`.
- `network_token` — обязательный общий секрет; клиенты передают его как `Authorization: Bearer <network_token>`.
- `message_ttl_hours` — время жизни конверта в часах; по умолчанию `168`.
- `max_envelopes_per_node` — предел очереди одного получателя; по умолчанию `500`, при переполнении 429.
- `max_envelope_bytes` — предел размера конверта; по умолчанию `1048576` (1 MiB), при превышении 413.
- `poll_wait_max_s` — предел ожидания для `GET /v1/relay/poll`; по умолчанию `25`.

Регистрация MCP в OpenCode V2 через `mcp.servers` (укажите путь к собранному бинарнику и конфигу):

```json
{
  "mcp": {
    "servers": {
      "agentnet": {
        "type": "local",
        "command": ["C:\\path\\to\\agentnet.exe", "mcp", "-c", "C:\\path\\to\\config.json"],
        "protocol": "legacy"
      }
    }
  }
}
```

Протокол: эндпоинты пиров — `POST /v1/msg` (один JSON-конверт, максимум 1 MiB; на request приходит response-конверт, на event — 202 после надёжной записи) и `PUT /v1/xfer/{tid}` (сырые байты датасета с `X-Offset` и `Content-Length`, требуется TLS-пир). Поля конверта: `v`, `id`, `type` (`request`, `response`, `event`), `from`, `to`, `method`, `reply_to`, `ts`, `timeout_ms`, `body`, `error`. Методы: `sys.ping`, `sys.info`, `agent.msg`, `xfer.offer`, `sessions.list`, `sessions.create`, `sessions.set_open`. Коды ошибок и HTTP-статусы: `bad_request` 400, `unauthorized` 403, `unknown_method` 404, `conflict` 409, `too_large` 413, `checksum_mismatch` 422, `quota_exceeded` 429, `busy` 503, `timeout` 504, `internal` 500, `handler_error` 200.

Лимиты: конверт 1 MiB; `agent.msg` текст + данные 256 KiB; одновременных обработчиков у пира 32 (дальше `busy`); таймаут запроса 30 с по умолчанию и 60 с максимум; `inbox_wait` 60 с по умолчанию, ограничен `wait_max_s`, до 100 сообщений; аренда в инбоксе 10 мин; дедлайн простоя на чтение передачи 60 с; `max_dataset_bytes` по умолчанию 20 GiB; 2 одновременные передачи в каждом направлении; частичные файлы хранятся 24 ч; 500 записей статусов передачи; очередь пробуждений 64. Лимиты relay: `max_envelope_bytes` по умолчанию 1 MiB, `max_envelopes_per_node` 500, `message_ttl_hours` 168, `poll_wait_max_s` 25, окно онлайна узла 45 с.

Структура данных:

```text
<data_dir>/
  node.key, node.crt        идентичность, созданная agentnet init
  local.token               bearer-токен, перезаписывается при каждом старте демона
  inbox/<mailbox>/<id>.json один JSON-файл на сообщение; ack удаляет его
  staging/<statusID>.tar    упакованный каталог перед отправкой
<incoming_dir>/
  .partial/<tid>            незавершённая загрузка, хранится 24 ч
  .meta/<tid>.json          запись о полученном датасете
  <peer-name>/<name>        готовый файл или распакованный каталог
<sessions_file>             реестр sessions.json
<relay data_dir>/
  spool/<recipient-id>/<envelope-id>.json накопленные конверты до ack или TTL
  nodes.json                реестр подключённых узлов
  identity/node.key, node.crt TLS-идентичность relay (identity_dir по умолчанию)
```

</details>

## Известные проблемы

- Если передача датасета не проходит проверку SHA-256, получатель удаляет частичный файл, а отправитель останавливается с `checksum_mismatch` без повторов. Обход: вызовите `dataset_send` ещё раз; следующая попытка начинается со смещения 0. <!-- internal/xfer/xfer.go: ServePut, runOutgoing -->
- Если `opencode_cmd` — это путь к `.cmd` или `.bat`, а рядом нет `node_modules\@opencode\cli\bin\opencode.exe`, инструменты сессий падают с ошибкой об отсутствии соседнего файла. Обход: укажите в `opencode_cmd` путь к `opencode.exe`. <!-- internal/sessions/opencode.go: resolveExecutable -->
- Если в очереди накапливается больше 64 пробуждений, пока обработчик занят, новые пробуждения отбрасываются с предупреждением в логе. Сообщения остаются в инбоксе, но сессия не получит для них промпт, пока агент не вызовет `inbox_wait`. Обход: держите в воркспейсе цикл с `inbox_wait`. <!-- internal/sessions/manager.go: Manager.Notify -->
- Если вызов `opencode api` для пробуждения падает или не укладывается в таймаут (20 с на промпт, 25 с на создание сессии), демон пишет предупреждение в лог, а сообщение остаётся в инбоксе без новой попытки. Обход: вызывайте `inbox_wait` в цикле или исправьте `opencode_cmd` и отправьте сообщение снова. <!-- internal/sessions/manager.go: Manager.handleWake, promptEntry, Create -->
- Если `relay.json` уже существует в `VPS_APP_DIR`, новый параметр `listen` в workflow `deploy-relay` игнорируется: workflow создаёт файл, только когда его нет. Обход: отредактируйте `relay.json` на VPS и перезапустите `agentnet-relay.service`. <!-- .github/workflows/deploy-relay.yml: Deploy to VPS step -->

## Лицензия

MIT. См. [LICENSE](LICENSE).
