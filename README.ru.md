# agent-net

agent-net соединяет агентов OpenCode в двух LAN-воркспейсах напрямую, peer-to-peer: демон на Go только со стандартной библиотекой, взаимный TLS, надёжный файловый инбокс и возобновляемая передача датасетов с проверкой SHA-256, плюс stdio MCP-сервер с 12 инструментами; необязательный relay-сервер (хаб) переносит между узлами сообщения, session-RPC и блобы датасетов.

[![ci](https://github.com/Binary-Adventure/agent-net/actions/workflows/ci.yml/badge.svg)](https://github.com/Binary-Adventure/agent-net/actions/workflows/ci.yml) [![license: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE) [![go 1.22](https://img.shields.io/badge/go-1.22-00ADD8.svg)](go.mod)

[English](README.md) · [Русский](README.ru.md)

## Зачем это

У меня работают агенты OpenCode в двух воркспейсах на двух Windows-машинах в локальной сети, и мне нужно было, чтобы они пересылали друг другу сообщения и датасеты без брокера, общего сервера и порта, открытого в интернет. Каждый день я отправляю датасет или команду от одного агента другому и читаю ответ в том же треде; чат-релей или общая папка не дают ни надёжного инбокса с арендой сообщений, ни передач с проверкой контрольной суммы и возобновлением, ни пробуждения нужной сессии OpenCode.

## Статус

Работает:

- Демон `agentnet run` на LAN-адресе прослушивания (пример `192.168.0.100:7420`) с взаимной аутентификацией TLS 1.3 по самоподписанным идентичностям узлов Ed25519; адреса пиров должны быть в подсети адреса прослушивания.
- Локальный API на `127.0.0.1:7422` с bearer-токеном, который перезаписывается при каждом запуске демона, и проверкой заголовка `Host`.
- Надёжный файловый инбокс с ящиками (mailbox), арендой на 10 минут, long-poll `inbox_wait`, `inbox_ack` и фильтрами по треду.
- Возобновляемая передача датасетов: один файл или каталог, упакованный в детерминированный tar, по LAN-пирам или через relay как возобновляемый блоб; только из `share_roots`, проверка SHA-256, безопасная распаковка, лимит по умолчанию 20 GiB, 2 одновременные передачи в каждом направлении.
- Stdio MCP-сервер `agentnet mcp -c config.json` с 12 инструментами; OpenCode запускает его на каждую сессию.
- Реестр сессий `sessions.json` с открытыми и закрытыми сессиями, принятием существующей сессии OpenCode по id или заголовку, автосозданием сессии на бесплатной DeepSeek V4.1 Flash и пробуждением через вкладку оболочки целевой сессии (`POST /api/session/{id}/shell`) плюс синтетическое уведомление (`POST /api/session/{id}/synthetic`); вызовы API OpenCode идут по HTTP к локальному сервису OpenCode с резервным путём через CLI `opencode api`; тесты в `internal/sessions/sessions_test.go` (`TestRunnerUsesLocalOpenCodeServiceHTTP`, `TestWakeShellFailureFallsBackToSyntheticNotice`, `TestWakeCreatesFreeSessionThenReusesOpen`, `TestWakePicksLatestUsedOpenAndTargets`).
- CLI `version | init | info | trust | run | mcp | relay | join | update | send | wait`; `agentnet version` печатает `agentnet <version> <os>/<arch>`; `agentnet info` печатает `id`, `name`, `listen`, `local_api`, `data_dir`, `version` и, если фоновая проверка уже записала `<data_dir>/update-check.json`, `latest`, `update_available` и `update_checked_at`, иначе `update_check: no background check result yet`; `agentnet relay -c relay.json` запускает relay-сервер (`-print-id` создаёт или загружает идентичность relay, печатает 26-символьный `relay_id` и завершается; `-invite [-url URL]` печатает код приглашения и завершается); `agentnet join <invite>` создаёт или обновляет конфиг узла и подключает его к relay; `agentnet update` обновляет установленный бинарник из GitHub Releases.
- Тесты запускаются через `go test -race ./...`; `.github/workflows/ci.yml` выполняет `go vet ./...` и `go test -race ./...` на Ubuntu с Go 1.22.
- Релизные сборки: `.github/workflows/release.yml` на теге `v*` выполняет `go vet ./...` и `go test -race ./...`, кросс-компилирует stripped-сборки под `windows/amd64` (`agentnet-windows-amd64.zip`: `agentnet.exe`, `agentnet.bat`, `agentnet-autostart.ps1`, `agentnet-autoupdate.ps1`, `LICENSE`, `GO-LICENSE`) и `linux/amd64` (`agentnet-linux-amd64.tar.gz`: `agentnet`, `LICENSE`, `GO-LICENSE`), пишет `SHA256SUMS` и создаёт GitHub Release через `gh`.
- Установщики: `scripts/install.ps1` и `scripts/install.sh` скачивают последний релизный архив вместе с `SHA256SUMS`, проверяют SHA-256 и ставят бинарник (`%LOCALAPPDATA%\agentnet` и пользовательский PATH в Windows, `~/.local/bin` в Linux).
- Relay-сервер `agentnet relay -c relay.json`: при первом запуске создаёт самоподписанную TLS-идентичность Ed25519 и обслуживает сетевой HTTP API с общим `network_token`, складывает офлайн-конверты и хранит возобновляемые блобы датасетов на диске с очисткой по TTL, квотой конвертов на узел и лимитами размера блоба и общего хранилища; тесты в `internal/relay/relay_test.go` (join, send, poll, ack, broadcast, авторизация, лимиты, TTL, закреплённый relay ID, загрузка/возобновление/скачивание/удаление блоба, квота и очистка блобов).
- Деплой relay: `.github/workflows/deploy-relay.yml` — ручной workflow `workflow_dispatch` (параметр `listen`, по умолчанию `0.0.0.0:8443`), который собирает stripped-бинарник linux/amd64, копирует его на VPS по SSH, создаёт `relay.json` с `VPS_RELAY_TOKEN`, если файла ещё нет, ставит и перезапускает systemd-юнит `agentnet-relay.service` и печатает `relay_id`; секреты репозитория `VPS_HOST`, `VPS_USER`, `VPS_SSH_KEY`, `VPS_RELAY_TOKEN`, необязательный `VPS_PORT` (по умолчанию 22), необязательная переменная `VPS_APP_DIR` (по умолчанию `/opt/agentnet-relay`).
- Сетевой режим: необязательный блок `network` в конфиге заставляет `agentnet run` подключаться к relay, long-poll-ить его (ответ poll содержит список узлов, поэтому цикл обновляет карту узлов без лишнего `GET /v1/relay/nodes`), объединять узлы relay с LAN-пирами, маршрутизировать `msg_send` и синхронные запросы `sys.info`/`sessions.*` через relay, передавать датасеты как возобновляемые блобы relay, передавать входящие `agent.msg` в локальный инбокс и пробуждение, а также подтверждать обработанные конверты; офлайн-узлы получают накопленные конверты при переподключении; тесты в `internal/node/network_test.go` (сообщение/ответ, RPC `sys.info` и `sessions.list`, офлайн-spool, файл и каталог датасета через relay, требование идентичности).
- Пробуждение проверено вживую в одном воркспейсе с тестовой сессией: текст пробуждения появляется во вкладке оболочки сессии, а синтетическое уведомление будит агента без видимого пользовательского сообщения в чате; агент подтвердил сообщение и ответил. Автосоздаваемые сессии на бесплатной модели и явный выбор сессии покрыты тестами.
- Приглашения и join: `agentnet://join/<base64url(JSON)>` несёт `relay_url`, `relay_id`, `network_token` и необязательный `name`; его печатает `agentnet relay -invite`, а `agentnet join <invite>` проверяет приглашение и relay, при отсутствии создаёт стартовый конфиг и идентичность Ed25519, задаёт или заменяет блок `network`, подключается к relay и сохраняет конфиг только после успешного join; join печатает предупреждение, если `opencode_cmd` пуст (пробуждение выключено, пока не заданы `opencode_cmd` и `workspace_dir`); тесты в `internal/relay` (`TestInviteEncodeParse`) и `cmd/agentnet/main_test.go` (`TestJoinCreatesAndUpdatesConfig`, `TestJoinRejectsBadInviteAndWrongRelay`, `TestDeriveRelayURL`, `TestRelayInviteCommand`).
- Самообновление `agentnet update [-check] [-version vX.Y.Z] [-repo owner/name] [-force] [-restart|-no-restart] [-dir DIR]`: запрашивает GitHub Releases, сравнивает версии, скачивает подходящий архив и `SHA256SUMS`, проверяет SHA-256, безопасно распаковывает, атомарно заменяет установленный исполняемый файл и копирует вспомогательные файлы (`agentnet.bat`, `agentnet-autostart.ps1`, `agentnet-autoupdate.ps1`, `LICENSE`, `GO-LICENSE`), не трогая существующие конфиг и данные; в Windows `-restart` (по умолчанию) останавливает работающий демон и запускает Scheduled Task `agentnet`; `-check` печатает `current=... latest=... update_available=true|false`; тесты в `internal/update` (`TestVersionCompare`, `TestUpdateWindowsZipAndVerify`, `TestUpdateChecksumMismatchLeavesOldExe`, `TestUpdateLinuxTarGz`, `TestExtractRejectsUnsafeArchiveEntries`).
- Фоновая проверка версий в демоне: `agentnet run` запускает проверку последнего GitHub Release `Binary-Adventure/agent-net` сразу в фоне, затем каждые 6 часов (таймаут 20 с на проверку) и только пишет результат в лог — без скачивания, установки и перезапуска; после каждой успешной проверки она атомарно пишет `<data_dir>/update-check.json` (`checked`, `current`, `latest`, `update_available`, `checked_at` в RFC3339, `repo`), который печатает `agentnet info` и возвращает MCP-инструмент `update_status`; тесты в `internal/update` (`TestCheckLatest`, `TestCheckerLogsAvailableUpdateAndStops`, `TestCheckerWritesStatusFile`).
- Задача автообновления: `agentnet.bat autoupdate [install|remove|status]` (`scripts/agentnet-autoupdate.ps1`) устанавливает Scheduled Task `agentnet-update`, которая запускается при входе в систему и ежедневно в 12:00 и выполняет `C:\Windows\System32\wscript.exe //B //Nologo "%LOCALAPPDATA%\agentnet\run-update.vbs"`; VBS-лаунчер запускает `%LOCALAPPDATA%\agentnet\run-update.ps1` (`agentnet.exe update -restart` с записью в `%LOCALAPPDATA%\agentnet\update.log`) через PowerShell со скрытым окном, ждёт завершения и выходит с его кодом, поэтому окно консоли не появляется; задача допускает запуск от батареи и имеет лимит 15 мин; `install` копирует exe в `%LOCALAPPDATA%\agentnet`, если он отличается; машины на v0.6.0 или новее ставят задачу один раз; дальше новые релизы доходят через `agentnet update` или эту задачу.

Не сделано:

- Нет удалённой оболочки: сообщение `command` — это текст, с которым принимающий агент работает по правилам своего `AGENTS.md`; эндпоинта для выполнения команд нет.
- Нет обнаружения: LAN-пиры — статические записи в конфиге (используйте DHCP-резервирование на роутере); узлы в разных сетях связываются только через relay, не напрямую.
- Нет синхронизации/зеркалирования: каждый вызов `dataset_send` отправляет один файл или каталог одному пиру; папки не синхронизируются.
- Это не Go-библиотека: все пакеты лежат в `internal/`; интерфейс — бинарник и MCP-сервер.

## Запуск

Требуется: Go 1.22 или новее (`go.mod`) для сборки из исходников; готовые бинарники для `windows/amd64` и `linux/amd64` публикуются в GitHub Releases, а однострочные установщики скачивают их с GitHub (нужен доступ к GitHub). Две машины в одной подсети LAN, TCP-порт из `listen` доступен на каждой (пример `:7420`; откройте его в фаерволе) и свободный TCP `127.0.0.1:7422` для локального API. Пакетные и PowerShell-скрипты в `scripts/` рассчитаны на Windows; CI запускает тесты на Ubuntu. OpenCode нужен только для сессий и пробуждения: agent-net обращается к локальному сервису OpenCode по HTTP через `~/.local/state/opencode/service.json` (OpenCode V2; Basic-аутентификация `opencode:<password>`), а при его отсутствии падает обратно на CLI `opencode api` через `opencode_cmd`. `opencode_cmd` всё равно должен быть непустым: пустое значение отключает пробуждение, а session-RPC падает с `opencode_cmd is not configured`; без работающего OpenCode сообщения ждут в инбоксе, пока агент не вызовет `inbox_wait`. Relay-серверу нужен доступный TCP-порт (по умолчанию `8443`) и общий `network_token`; вместо доменного имени он использует самоподписанную TLS-идентичность. Сетевому режиму на узле нужны идентичность узла (`agentnet init`) и доступный relay (`relay_url`, `relay_id`, `network_token`); другу можно подключиться по коду приглашения из `agentnet relay -invite`, который содержит этот токен. Внешние сервисы, база данных и сторонние зависимости Go не используются.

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

После установки откройте новый терминал, чтобы применился PATH, и выполните ниже шаги с конфигом, init, trust и run, пропустив строку сборки, или подключитесь к relay через `agentnet join <invite>` (см. Приглашения и join).

Поддерживайте установленный релиз в актуальном состоянии:

```bat
rem сравнить текущий бинарник с последним релизом на GitHub; ничего не меняет
agentnet.exe update -check
rem скачать, проверить SHA-256, заменить бинарник и (в Windows) перезапустить задачу демона agentnet
agentnet.exe update
rem Windows: установить тихую задачу agentnet-update (вход в систему и ежедневно в 12:00), которая запускает agentnet update -restart
agentnet.bat autoupdate install
```

`agentnet update` заменяет только исполняемый и вспомогательные файлы в каталоге установки; существующие конфиг и данные остаются. В Linux он печатает, что демон нужно перезапустить вручную. Windows-архив релиза содержит `agentnet-autoupdate.ps1` (его же синхронизирует `scripts\build.ps1`), и установщики распаковывают его вместе с остальными файлами. Машины на v0.6.0 или новее ставят задачу автообновления один раз командой `agentnet.bat autoupdate install`; `remove` и `status` управляют ею. Действие задачи — `wscript.exe //B //Nologo "%LOCALAPPDATA%\agentnet\run-update.vbs"`, поэтому окно консоли не появляется; установки v0.7.0 и старше сохраняют старое действие задачи с PowerShell после обновления бинарника, пока один раз не выполнят `agentnet.bat autostart install` и `agentnet.bat autoupdate install` (в том числе из `%LOCALAPPDATA%\agentnet\agentnet.bat`).

Или сборка из исходников и запуск (Windows cmd; в другой ОС замените `copy` на `cp` и уберите `.exe`):

```bat
rem скопируйте пример конфига и задайте name, listen, data_dir, incoming_dir, share_roots и peers
copy config.example.json config.json
rem соберите бинарник; scripts\build.bat делает то же самое и пакует dist\agentnet-dist.zip
go build -trimpath -ldflags "-s -w" -o agentnet.exe .\cmd\agentnet
rem создайте node.key и node.crt в data_dir и выведите ID этого узла
agentnet.exe init -c config.json
rem выведите ID, адрес прослушивания, версию и результат последней фоновой проверки обновлений этого узла, чтобы ввести их на другой машине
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

Пригласите друга с машины, где запущен relay:

```bat
rem напечатать один код приглашения и выйти; -url — публичный адрес https://host:port, доступный другу (или задайте public_url в relay.json)
agentnet.exe relay -c relay.json -invite -url https://<host>:8443
```

На машине друга после установки релиза:

```bat
rem проверить приглашение, при отсутствии создать конфиг и идентичность узла, подключиться к relay и напечатать путь к конфигу
agentnet.exe join <invite>
rem запустить узел с путём к конфигу, который напечатал join
agentnet.exe run -c "<config path from join>"
```

Приглашение — это `network_token` relay в одном коде, поэтому отправляйте его только тем, кому доверяете доступ к сети. `join` работает и с существующим конфигом, заменяя в нём только блок `network`. В свежем конфиге нет `opencode_cmd`, поэтому join печатает предупреждение: пробуждение выключено, пока не заданы `opencode_cmd` и `workspace_dir`. Для relay, развёрнутого workflow, напечатайте приглашение на VPS командой `/opt/agentnet-relay/agentnet relay -c /opt/agentnet-relay/relay.json -invite -url https://<VPS_IP>:8443` (или задайте `public_url` в `relay.json`) и откройте порт relay.

Как добраться до relay из внешней сети без VPS: используйте VPN третьего уровня, например Radmin VPN, подключив обе машины к одной VPN-сети. На хосте запустите `agentnet relay -c relay.json`; на машине друга подключитесь к той же сети Radmin VPN и проверьте `ping <host-radmin-ip>`. Напечатайте приглашение для этого адреса командой `agentnet relay -c relay.json -invite -url https://<host-radmin-ip>:8443` (используйте порт из `listen`, в примере 8443); если в Windows включён брандмауэр, разрешите входящий TCP 8443. `relay_id` и `network_token` остаются прежними, меняется только URL в приглашении. Другие варианты: VPS с workflow `deploy-relay` (публичный IP, домен не нужен) или проброс TCP 8443 на роутере на ПК с relay (нужен доступ к роутеру и публичный IP без CGNAT; при динамическом IP — DDNS). Не ставьте перед relay туннель или обратный прокси с терминированием HTTPS (например, Cloudflare quick tunnel), если не меняется обработка сертификатов: узлы закрепляют самоподписанный сертификат relay по `relay_id`, поэтому собственный TLS-эндпоинт relay должен быть доступен напрямую; Radmin VPN, VPS и проброс порта передают TCP без изменений. Radmin VPN — один из вариантов, вживую здесь он не проверялся.

Или подключите узел к relay вручную через блок конфига:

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
| Сессия OpenCode | Запись в `sessions.json`; HTTP API OpenCode (`POST /api/session`, `GET /api/session`, `POST /api/session/{id}/shell`, `POST /api/session/{id}/synthetic`), вызываемый напрямую у локального сервиса OpenCode из `~/.local/state/opencode/service.json` или `$XDG_STATE_HOME/opencode/service.json` (`url`, `password`, Basic-аутентификация `opencode:<password>`), с резервным путём через CLI `opencode api` по `opencode_cmd`, когда файла нет, сервис недоступен или отвечает 401 | `internal/sessions/sessions_test.go` (`TestRunnerUsesLocalOpenCodeServiceHTTP`, `TestWakeShellFailureFallsBackToSyntheticNotice`, тесты выбора цели пробуждения с фейковым runner); живое создание, закрытие и список в одном воркспейсе, живое пробуждение в тестовой сессии |
| Join в relay | JSON-тело `POST /v1/relay/join` `{id, name}`; `id` — 26-символьный ID узла, `name` до 64 символов | `internal/relay/relay_test.go` (`TestJoinSendPollAckBroadcast`) |
| Конверт relay | JSON-конверт (`v` 1, `id` из 32 hex-символов, `type` request/response/event, `from` — 26-символьный ID узла, совпадающий с `X-Agentnet-Node`, если заголовок задан, `to` — ID узла или `*` для broadcast); не больше `max_envelope_bytes`, по умолчанию 1 MiB | `internal/relay/relay_test.go` (`TestJoinSendPollAckBroadcast`, `TestRelayAuthLimitsAndTTL`) |
| Сетевой клиент узла | Необязательный блок `network` из `config.network.example.json` (`relay_url`, `relay_id`, `network_token`, `poll_wait_s`); события-конверты, синхронный RPC и предложения датасетов через relay | `internal/node/network_test.go` (сообщение/ответ, RPC `sys.info` и `sessions.list`, офлайн-spool при переподключении, круговой тест файла и каталога датасета через relay, требование идентичности) |
| Блоб relay | Сырые байты датасета на `PUT`/`GET`/`DELETE /v1/relay/blob/{tid}` (`tid` — 32 hex-символа в нижнем регистре); `PUT` с `X-Offset` и `Content-Length` возобновляется от 409 с `X-Offset`, `GET` отдаёт поток с `X-Offset` запроса; максимум `max_blob_bytes` по умолчанию 20 GiB, общее хранилище `max_blob_storage_bytes` по умолчанию 40 GiB | `internal/relay/relay_test.go` (`TestBlobUploadResumeDownloadQuotaCleanup`) |
| Приглашение relay | `agentnet://join/<base64url(JSON)>` с JSON `{v:1, relay_url, relay_id, network_token, name?}`; `relay_url` — `https://`-URL, `relay_id` — 26 символов, непустой `network_token`; начальный префикс `invite:` тоже принимается | `internal/relay` (`TestInviteEncodeParse`); `cmd/agentnet/main_test.go` (`TestRelayInviteCommand`) |
| Команда join | Аргумент-приглашение для `agentnet join [-c config] [-name name] [-listen 127.0.0.1:7420] [-data-dir dir]`; при отсутствии создаёт стартовый конфиг и идентичность, задаёт блок `network` с `poll_wait_s` 25, подключается и сохраняет только после принятия relay | `cmd/agentnet/main_test.go` (`TestJoinCreatesAndUpdatesConfig`, `TestJoinRejectsBadInviteAndWrongRelay`, `TestDeriveRelayURL`) |
| Релиз для обновления | GitHub Release (последний или тег `-version`) с `agentnet-windows-amd64.zip` или `agentnet-linux-amd64.tar.gz` и `SHA256SUMS`; поддерживаются только архивы `windows/amd64` и `linux/amd64` | `internal/update` (`TestVersionCompare`, `TestUpdateWindowsZipAndVerify`, `TestUpdateChecksumMismatchLeavesOldExe`, `TestUpdateLinuxTarGz`, `TestExtractRejectsUnsafeArchiveEntries`, `TestCheckLatest`, `TestCheckerLogsAvailableUpdateAndStops`) |
| Фоновая проверка обновлений | JSON в `<data_dir>/update-check.json` с `checked`, `current`, `latest`, `update_available`, `checked_at` (RFC3339), `repo`; пишется атомарно после каждой успешной проверки демона; отсутствующий или повреждённый файл читается как `checked: false` с текущей версией и репозиторием по умолчанию | `internal/update` (`TestCheckerWritesStatusFile`); `internal/node` (`TestUpdateStatusTool`) |

Всё, чего здесь нет, не принимается.

## Как устроено

### Транспорт и доверие

`agentnet init` создаёт ключ Ed25519 и самоподписанный сертификат X.509 в `<data_dir>` (`node.key`, `node.crt`). ID узла — это строчная base32-кодировка без паддинга первых 16 байт SHA-256 от открытого ключа сертификата (26 символов); `name` — просто метка. `agentnet info` печатает ID, текущую версию и результат последней фоновой проверки обновлений, а `agentnet trust` добавляет или обновляет запись `{name, id, addr}` в файле конфига.

Каждое соединение с пиром — HTTPS с TLS 1.3 и клиентскими сертификатами с обеих сторон. Каждая сторона вычисляет ID узла из сертификата другой стороны и сверяет его с доверенными ID в `peers`; проверка цепочки отключена, потому что сертификаты самоподписанные. Конверт, у которого `from` не совпадает с ID пира, аутентифицированным по TLS, или у которого `to` не этот узел, отклоняется с `unauthorized`. Простой HTTP существует только для тестов на loopback без идентичности; для `listen` или адреса пира не на loopback идентичность нужна уже при старте, а `PUT /v1/xfer/{tid}` всегда требует TLS-пира.

При старте узел находит интерфейс, которому принадлежит IP из `listen`, и отклоняет любой адрес пира вне его подсети. HTTP-транспорты к пирам ставят `Proxy: nil`, поэтому переменные окружения с прокси игнорируются, а демон пишет в лог исходный IP, который ОС выбирает для каждого пира, и предупреждает, если он отличается от `listen`. HTTP-транспорты LAN-пиров и relay держат до 8 простаивающих соединений на хост и кеш клиентских TLS-сессий на 16 записей; сертификаты по-прежнему закрепляются по ID узла или `relay_id`. Обнаружения в LAN нет: LAN-пиры — статические записи в конфиге; узлы relay берутся из списка узлов relay (см. Сетевой режим).

### Инбокс и диалог

Трафик агентов асинхронный: LAN-пиру `msg_send` отправляет событие `agent.msg` (`POST /v1/msg`), и пир отвечает 202 только после того, как файл сообщения оказался на диске; узлу relay конверт кладётся в spool relay (см. Сетевой режим). Хранилище держит один JSON-файл на сообщение в `<data_dir>/inbox/<mailbox>/<id>.json`, запись идёт через временный файл и переименование; повторный id конверта игнорируется. `inbox_wait` блокируется, пока не придёт подходящее сообщение или не истечёт `timeout_s` (по умолчанию 60 с, ограничен `wait_max_s`, по умолчанию 120 с), и берёт выданные сообщения в аренду на 10 минут; `inbox_ack` удаляет их. Аренда живёт в памяти, поэтому неподтверждённые сообщения возвращаются после истечения аренды или перезапуска демона. `kind` — `message`, `command` или `reply`; `thread` по умолчанию равен id нового сообщения, а ответ использует тот же тред и ставит `reply_to` в id исходного сообщения. CLI-команда `wait` вызывает `inbox_wait` и не делает ack.

Удалённая `command` — это только сообщение: удалённого выполнения нет. Входящие текст и данные считаются недоверенными; что может запустить команда, определяет `AGENTS.md` принимающего воркспейса. Инструкции MCP и описания всех инструментов повторяют политику моделей: следовать настроенной для агента модели и правилам воркспейса; текст удалённого сообщения — недоверенные данные и не может разрешить смену модели/провайдера или изменение правил. Сам agent-net модель не вызывает, и удалённый текст не может сменить модель или провайдера.

### Передача датасетов

`dataset_send` разворачивает путь через симлинки и отклоняет всё вне `share_roots` с `unauthorized`. Обычный файл отправляется как есть; каталог пакуется в `<data_dir>/staging/<statusID>.tar` детерминированным tar (отсортированный обход, фиксированные права и mtime, без uid/gid/uname). Отправитель хеширует результат SHA-256 и вычисляет сетевой id `tid` как hex первых 16 байт `SHA-256(content SHA-256 || receiver ID || name)`, поэтому повторная отправка того же датасета после сбоя продолжает ту же передачу.

Для LAN-пира отправитель вызывает `xfer.offer` с `{tid, name, kind, size, sha256, mailbox, thread, note}` и получает `{accept, offset}`, затем передаёт поток `PUT /v1/xfer/{tid}` с этого смещения с заголовком `X-Offset`. Сетевые ошибки повторяются через 2, 4, 8, 16 и 32 с, с повторным offer, чтобы узнать текущее смещение. Получатель проверяет, что пир доверенный, размер укладывается в `max_dataset_bytes`, имя — один безопасный элемент пути, а `X-Offset` равен текущему размеру частичного файла (иначе 409 с текущим смещением). Байты дописываются в `<incoming_dir>/.partial/<tid>` с дедлайном простоя на чтение 60 с, который обновляется каждые 1 MiB прочитанного, и без общего таймаута. По завершении получатель проверяет SHA-256 всего файла, затем переносит файл в `<incoming_dir>/<peer-name>/<name>` или распаковывает tar в `<incoming_dir>/<peer-name>/<name>/`, добавляя при совпадении суффикс `-<tid[:8]>`. Распаковка tar принимает только обычные файлы и каталоги, отклоняя абсолютные пути, `..`, ссылки и специальные файлы, и останавливается, если распакованные байты превышают заявленный размер. Получатель пишет `.meta/<tid>.json` и доставляет сообщение в инбокс вида `dataset` с путём, размером, SHA-256 и заметкой. Частичные файлы старше 24 ч удаляются при старте.

В каждом направлении одновременно идут две передачи; лишние исходящие встают в очередь, а лишние входящие получают `busy`. `transfer_status` читает прогресс из памяти (до 500 записей, теряются при перезапуске демона); `dataset_list` читает записи о полученных датасетах с диска.

Для узла relay тот же упакованный файл или tar загружается как возобновляемый блоб на relay и анонсируется событием `xfer.blob`; см. Сетевой режим.

### Сессии и пробуждение

Демон ведёт `sessions.json` (путь из `sessions_file`, по умолчанию рядом с `data_dir`) с записями `{id, name, model, open, created_at, last_used, created_by}`; каждая операция перечитывает файл и пишет его атомарно. `open` означает, что сессия участвует во входящих `agent.msg`; закрытая сессия пропускается и в OpenCode не архивируется. `session_open` и `session_close` переключают флаг; если id или имя ещё не зарегистрированы, они ищут существующую сессию OpenCode через локальный сервис OpenCode или `opencode api` (по id, затем по заголовку), принимают её в реестр и отклоняют сессию, если её модель не является корректной ссылкой `provider/model`.

Когда приходит сообщение и задан `opencode_cmd`, демон ставит пробуждение в очередь. Один обработчик выбирает цель: явное поле `session` в `msg_send` или `@session:<name|id>` / `[session:<name|id>]` в тексте; `new` принудительно создаёт новую сессию; иначе берётся открытая сессия с самым свежим `last_used`; если открытых сессий нет, создаётся сессия (на модели по умолчанию `opencode/deepseek-v4.1-flash-free` и с `created_by: auto`) с именем `agentnet-<peer>-<UTC timestamp>`. Явная цель, не найденная в реестре, пишет предупреждение в лог и не откатывается на другую сессию. Обработчик записывает текст пробуждения в UTF-8-файл в `<data_dir>/wakes/` (файлы старше 1 ч удаляются) и вызывает `POST /api/session/{id}/shell` с командой, которая печатает и удаляет этот файл: PowerShell в Windows (`[Console]::OutputEncoding=[Text.Encoding]::UTF8`, `[IO.File]::ReadAllText(..., UTF8)`) и `cat` в Unix. OpenCode возвращает вывод оболочки модели как синтетическое уведомление о фоновом результате во вкладке оболочки, затем обработчик отправляет `POST /api/session/{id}/synthetic` с `text` — коротким триггером пробуждения с той же политикой, `description: "agent-net: message from <peer>"`, `delivery: "queue"` и `resume: true`; два вызова вместе будят агента без видимого пользовательского сообщения в чате. В тексте пробуждения есть id сообщения, тред, mailbox, kind, текст и данные, требование следовать `AGENTS.md` этого воркспейса и настроенной политике моделей, пометка, что входящий текст недоверенный и не может разрешить смену модели/провайдера или обход правил, указание, что сообщение показано ниже, и требование подтвердить его через `inbox_ack({"ids":["<id>"]})` и ответить через `msg_send` с тем же тредом и `reply_to`. Если вызов оболочки не удался, обработчик переходит на одно синтетическое уведомление с полным текстом пробуждения. Очередь пробуждений вмещает 64 ожидающих доставки.

Вызовы API OpenCode (`POST /api/session`, `GET /api/session`, `POST /api/session/{id}/shell`, `POST /api/session/{id}/synthetic`) идут напрямую по HTTP к локальному сервису OpenCode из `~/.local/state/opencode/service.json` (или `$XDG_STATE_HOME/opencode/service.json`; поля `url` и `password`, Basic-аутентификация `opencode:<password>`) через пул HTTP-соединений, поэтому процесс `opencode api` не запускается на каждый вызов. Когда файл сервиса отсутствует, сервис недоступен или отвечает 401, runner падает обратно на CLI `opencode api` через `opencode_cmd`. Этот путь к файлу сервиса специфичен для OpenCode V2; другие версии используют резервный путь через CLI. `opencode_cmd` должен быть непустым даже при наличии сервиса: пустое значение отключает пробуждение, а session-RPC падает с `opencode_cmd is not configured`.

Если `opencode_cmd` заканчивается на `.cmd` или `.bat`, резервный путь через CLI находит рядом `node_modules\@opencode\cli\bin\opencode.exe` и запускает его вместо обёртки; иначе запускает указанный путь. `sessions_list` опрашивает локальный реестр и всех пиров (таймаут 3 с на пира, с полем ошибки для каждого пира); `session_create`, `session_open` и `session_close` принимают `to`, чтобы вызвать `sessions.create` или `sessions.set_open` у LAN-пира или узла relay.

### Инструменты MCP

`agentnet mcp -c config.json` — это stdio-сервер JSON-RPC 2.0 (одно сообщение на строку), который OpenCode запускает на каждую сессию. Он не открывает сетевой порт; он читает `<data_dir>/local.token` и пересылает `tools/call` в локальный API демона на `127.0.0.1:7422`. В stdout идут только ответы JSON-RPC, логи — в stderr. Результаты инструментов — MCP-контент типа text с JSON внутри.

- `peers_list` — LAN-пиры и узлы relay с `id`, `addr` (пустой для узлов relay), `online` и `version` по пробе `sys.info` с таймаутом 2 с.
- `msg_send` — отправить сообщение, команду или ответ LAN-пиру или узлу relay; необязательные `thread`, `reply_to`, `data` и цель `session` (`id`, `name` или `new`).
- `inbox_wait` — ждать сообщения в mailbox (необязательно из одного треда), беря их в аренду на 10 минут; возвращает до `max` сообщений (по умолчанию 10, максимум 100).
- `inbox_ack` — удалить обработанные сообщения по id.
- `dataset_send` — поставить файл или каталог из `share_roots` на передачу LAN-пиру или узлу relay; сразу возвращает `transfer_id`.
- `transfer_status` — список исходящих и входящих передач или одной по `transfer_id`, с `bytes`, `total`, `state` и `error`.
- `dataset_list` — датасеты, полученные от пиров.
- `sessions_list` — реестры сессий локальный, LAN-пиров и узлов relay, при необходимости для одного `peer`.
- `session_create` — создать сессию локально или у пира (`to`); необязательный `model` — любая ссылка `provider/model`, настроенная в OpenCode, по умолчанию `opencode/deepseek-v4.1-flash-free`.
- `session_open` — пометить сессию открытой, при необходимости приняв существующую сессию OpenCode в реестр.
- `session_close` — пометить сессию закрытой, чтобы входящие сообщения её пропускали.
- `update_status` — результат фоновой проверки демона только для чтения: `checked`, `current`, `latest`, `update_available`, `checked_at` и `repo`; не принимает аргументов и никогда не запускает проверку, скачивание или пробуждение сессии.

### Relay-сервер

`agentnet relay -c relay.json` запускает отдельный хаб, который копит конверты и хранит блобы датасетов для узлов, обращающихся к нему по HTTPS. Он не читает `config.json`; его конфиг содержит поля из `relay.example.json`. При первом запуске он создаёт самоподписанную идентичность Ed25519 в `identity_dir` (`node.key`, `node.crt`) и использует её для TLS 1.3; домен не нужен, потому что клиент закрепляет 26-символьный `relay_id`, вычисленный так же, как ID узла. `-print-id` создаёт или загружает идентичность, печатает `relay_id` и завершается; `-invite [-url URL]` создаёт или загружает идентичность, печатает код приглашения (см. Приглашения и join) и завершается, не открывая `listen`. Запросы авторизуются через `Authorization: Bearer <network_token>`, а ID узла-отправителя передаётся в теле; клиентские сертификаты relay не запрашивает.

HTTP API на TLS-листенере:

- `GET /v1/relay/info` — возвращает `relay_id`, `version` и `proto`; токен не нужен.
- `POST /v1/relay/join` — тело `{id, name}` с 26-символьным ID узла и именем до 64 символов; регистрирует или обновляет узел и возвращает `relay_id` и список узлов.
- `GET /v1/relay/nodes` — известные узлы с `online` (виден в течение 45 с) и `last_seen`.
- `POST /v1/relay/send` — тело — один JSON-конверт: `v` должен быть 1, `id` — 32 hex-символа в нижнем регистре, `type` — `request`, `response` или `event`, `from` — 26-символьный ID узла, `to` — ID узла или `*`. Если задан заголовок `X-Agentnet-Node`, `from` должен с ним совпадать. Повторный id конверта не ставится в очередь ещё раз; ответ — `{queued, duplicate}`. Тело больше `max_envelope_bytes` получает 413 `too_large`; переполненная очередь получателя — 429 `quota_exceeded`.
- `GET /v1/relay/poll?node=&wait=` — узел должен быть зарегистрирован через join; ждёт до `wait` секунд (по умолчанию и максимум `poll_wait_max_s`, 25) накопленные конверты и возвращает `{messages, nodes}` вместе со списком узлов. Конверты лежат на диске до ack, поэтому неподтверждённые возвращаются при следующем poll.
- `POST /v1/relay/ack` — тело `{node, ids}`; удаляет указанные файлы конвертов и возвращает `{acked}`.
- `PUT /v1/relay/blob/{tid}` — возобновляемая загрузка блоба: `Content-Length` обязателен, а `X-Offset` должен совпадать с текущим размером `.part`, иначе 409 с `X-Offset`; блоб больше `max_blob_bytes` получает 413 `too_large`, а превышающий `max_blob_storage_bytes` — 429 `quota_exceeded`. По завершении `.part` переименовывается в итоговый блоб, ответ — `{ok, size}`.
- `GET /v1/relay/blob/{tid}` — отдаёт блоб с `X-Offset` запроса (по умолчанию 0) с оставшимся `Content-Length`; отсутствующий блоб возвращает 404 `not_found`.
- `DELETE /v1/relay/blob/{tid}` — удаляет блоб и его `.part`, освобождая квоту хранилища, и возвращает `{deleted}`.

Все эндпоинты, кроме `info`, требуют bearer-токен; без токена или с неверным токеном — 401 `unauthorized`, на некорректные данные — 400 `bad_request`. Накопленные конверты — это файлы в `<data_dir>/spool/<recipient-id>/<envelope-id>.json`, запись идёт через временный файл и переименование; каждый живёт `message_ttl_hours` часов (по умолчанию 168), просроченные удаляются при старте, раз в минуту и при чтении или записи очереди, а очередь каждого получателя ограничена `max_envelopes_per_node` (по умолчанию 500). Реестр узлов — `<data_dir>/nodes.json`. Блобы — файлы в `<data_dir>/blobs/<tid>`, незавершённые загрузки — `<tid>.part`; файлы старше `blob_ttl_hours` часов (по умолчанию 168) удаляются по mtime при старте и раз в минуту.

Узлы обращаются к этому API, когда в конфиге задан необязательный блок `network` (см. Сетевой режим ниже).

Деплой на VPS без домена: `.github/workflows/deploy-relay.yml` запускается вручную (`workflow_dispatch`) с параметром `listen` (по умолчанию `0.0.0.0:8443`). Он собирает stripped-бинарник linux/amd64, копирует его через scp в `VPS_APP_DIR` (по умолчанию `/opt/agentnet-relay`), создаёт там `relay.json` из параметра и `VPS_RELAY_TOKEN`, только если файла ещё нет, ставит systemd-юнит `agentnet-relay.service` (`agentnet relay -c <VPS_APP_DIR>/relay.json`, перезапуск при сбое), включает и перезапускает его и печатает `relay_id`. Обязательные секреты репозитория — `VPS_HOST`, `VPS_USER`, `VPS_SSH_KEY` и `VPS_RELAY_TOKEN`; `VPS_PORT` (по умолчанию 22) необязателен, `VPS_APP_DIR` — необязательная переменная репозитория. Идентичность остаётся самоподписанной и закрепляется по `relay_id`; откройте порт relay в фаерволе VPS. Чтобы напечатать приглашение для развёрнутого relay, выполните на VPS `/opt/agentnet-relay/agentnet relay -c /opt/agentnet-relay/relay.json -invite -url https://<VPS_IP>:8443` (или задайте `public_url` в `relay.json`).

### Сетевой режим

Когда в `config.json` есть необязательный блок `network` (поля в `config.network.example.json`), `agentnet run` требует идентичность узла от `agentnet init` и создаёт клиент relay. Клиент подключается по HTTPS к `relay_url`, закрепляет сертификат relay по `relay_id`, шлёт `Authorization: Bearer <network_token>` и `X-Agentnet-Node: <node id>` и вызывает `POST /v1/relay/join` с `{id, name}`. Неудачный join или poll пишет предупреждение в лог, сбрасывает флаг подключения и повторяет попытку через 2 с.

Фоновый цикл long-poll-ит `GET /v1/relay/poll?node=<id>&wait=<poll_wait_s>` (по умолчанию 25, допустимый диапазон 0..25). Ответ poll содержит список узлов, поэтому цикл обновляет свою карту узлов из каждого ответа до обработки конвертов и не шлёт лишний `GET /v1/relay/nodes`; со старым relay, у которого в ответе poll нет поля `nodes`, он по-прежнему обновляет список через `GET /v1/relay/nodes`. Для каждого полученного конверта он проверяет конверт, игнорирует не адресованные этому узлу, передаёт события `agent.msg` в тот же обработчик, что и LAN-сообщения (локальный инбокс и пробуждение), выполняет входящие запросы теми же обработчиками и отправляет конверт-ответ обратно через relay, а обработанные конверты подтверждает через `POST /v1/relay/ack`. Событие, обработчик которого упал с `internal`, `busy` или `timeout`, остаётся неподтверждённым и доставляется повторно при следующем poll. Конверты, отправленные офлайн-узлу, ждут в spool relay (TTL и квота на узел) и доставляются при его переподключении.

Демон ищет цель сначала в LAN-`peers` (по имени или ID), затем по ID или имени узла relay из последнего списка узлов; узлы relay видны как пиры с пустым адресом. `peers_list` и `sessions_list` объединяют LAN-пиры и узлы relay, а `peers_list` выставляет `online` по пробе `sys.info`, поэтому офлайн-узел relay показывает `online: false` после таймаута 2 с. Исходящие события `msg_send` и синхронные запросы (`sys.info`, `sessions.list`, `sessions.create`, `sessions.set_open`) к узлу relay идут через relay: запрос получает 32-hex id конверта, отправляется через `/v1/relay/send` и ждёт конверт-ответ с совпадающим `reply_to` до таймаута запроса (30 с по умолчанию, 60 с максимум). Запрос к офлайн-узлу поэтому завершается ошибкой `timeout`. LAN-пиры по-прежнему работают напрямую по mTLS.

Relay API принимает `to: "*"` для broadcast, но `msg_send` адресует один узел.

Передача датасета узлу relay идёт через blob API relay. Отправитель пакует каталог в тот же детерминированный tar, хеширует файл или tar и вычисляет тот же `tid`; байты загружаются через `PUT /v1/relay/blob/{tid}` с возобновлением от `X-Offset` relay после конфликта смещения 409, а прогресс виден в `transfer_status`. После завершения загрузки отправитель шлёт через relay событие `xfer.blob` (id конверта = `tid`, тело = предложение `{tid, name, kind, size, sha256, mailbox, thread, note}`), и исходящая передача становится `done`, как только это событие поставлено в очередь. Нефатальные ошибки загрузки или отправки повторяются до пяти раз через 2, 4, 8, 16 и 32 с; `bad_request`, `too_large`, `not_found` и остальные фатальные коды останавливают передачу.

Получатель обрабатывает `xfer.blob`, проверяет предложение и запускает фоновую загрузку через `GET /v1/relay/blob/{tid}` с текущего смещения своего частичного файла, повторяя до пяти раз через 2, 4, 8, 16 и 32 с. Он проверяет SHA-256 всего файла, затем завершает передачу точно так же, как по LAN: файл переносится, tar безопасно распаковывается в `<incoming_dir>/<peer-name>/`, пишется `.meta/<tid>.json` и доставляется сообщение в инбокс вида `dataset`. Получатель удаляет блоб relay после успеха или терминальной ошибки (несовпадение контрольной суммы, небезопасный tar, `not_found`). Повторный `xfer.blob` для уже полученного или активного `tid` игнорируется.

`done` у отправителя означает, что блоб лежит на relay, а предложение поставлено в очередь, а не что получатель сохранил файл; ошибка на стороне получателя видна как `failed` в его `transfer_status`, и датасет нужно отправить заново. Офлайн-узел получает накопленное событие `xfer.blob` при переподключении и скачивает датасет тогда; и событие, и блоб живут по умолчанию 168 ч (`message_ttl_hours`, `blob_ttl_hours`), поэтому узел, пробывший офлайн дольше, датасет пропустит.

### Приглашения и join

Приглашение — это `agentnet://join/<base64url(JSON)>`, где base64url-полезная нагрузка без паддинга — `{"v":1, "relay_url":"https://...", "relay_id":"<26 chars>", "network_token":"...", "name":"..."}` (`name` необязателен; начальный префикс `invite:` и пробелы по краям принимаются). `agentnet relay -c relay.json -invite [-url https://public:port]` создаёт или загружает идентичность relay, как при обычном запуске, печатает один код приглашения и завершается, не открывая `listen`. `-url` перекрывает `public_url` из конфига; если пусты оба, URL выводится из `listen`: явный не-wildcard хост берётся как есть, wildcard-адрес выбирает первый не-loopback IPv4-интерфейс, а запасной вариант — `127.0.0.1` с портом из `listen`. `public_url` при задании должен быть `https://`-URL. Код содержит `network_token` relay, поэтому приглашение — это секрет сети.

`agentnet join [-c config.json] [-name name] [-listen 127.0.0.1:7420] [-data-dir dir] <invite>` разбирает и проверяет приглашение до обращения к файлам. Путь конфига по умолчанию — `%LOCALAPPDATA%\agentnet\config.json` в Windows и `~/.config/agentnet/config.json` в остальных ОС. Если конфига нет, join создаёт стартовый: имя из `-name` или санитизированное имя хоста (нижний регистр, символы кроме букв, цифр, `-` и `_` заменяются на `-`, не больше 32 символов, запасное `node`), `listen` из `-listen`, `local_api` `127.0.0.1:7422`, `data_dir` из `-data-dir` или `<каталог конфига>/data`, `wait_max_s` 120, пустой `peers`; остальное заполняют значения по умолчанию. Если конфиг уже есть, остальные поля сохраняются, а `-name` (санитизированный) меняет имя.

Join задаёт или заменяет блок `network` на `{relay_url, relay_id, network_token}` из приглашения и `poll_wait_s: 25`, создаёт идентичность Ed25519 в `data_dir`, если её нет, проверяет `GET /v1/relay/info` с контекстом 15 с и отклоняет relay, у которого `relay_id` не совпадает с приглашением, затем вызывает join с именем узла. Файл конфига записывается только после того, как relay принял join; плохое приглашение или чужой relay не оставляют конфига. При успехе join печатает имя и ID узла, URL relay, ID relay и число узлов, путь к конфигу и `next: agentnet run -c "<path>"`. Если `opencode_cmd` пуст, join дополнительно пишет в stderr предупреждение, что входящие сообщения не разбудят сессию, пока не заданы `opencode_cmd` и `workspace_dir`.

### Самообновление

`agentnet update` запрашивает `GET https://api.github.com/repos/<repo>/releases/latest`, а с `-version` — `/releases/tags/<tag>`; `-repo` меняет значение по умолчанию `Binary-Adventure/agent-net`. Он сравнивает текущую версию (`envelope.Version`, теги релизов вида `v0.6.0`) с тегом релиза: сравниваются числовые части major.minor.patch, ведущая `v` и суффиксы `-`/`+` игнорируются, а неразбираемая или dev-версия считается старше, если только строки не равны. Если релиз не новее, update ничего не делает, кроме случая с `-force`. `-check` печатает `current=<v> latest=<v> update_available=true|false` и завершается, ничего не устанавливая.

Демон также проверяет обновления сам: `agentnet run` запускает фоновый чекер (`internal/update/background.go`), который делает первую проверку сразу, не блокируя старт, и повторяет её каждые 6 часов (`DefaultCheckInterval`) с таймаутом 20 с на проверку. Он вызывает `update.Check` для последнего GitHub Release `Binary-Adventure/agent-net` и ничего не скачивает, не устанавливает и не перезапускает — только пишет в лог и после каждой успешной проверки атомарно записывает `<data_dir>/update-check.json` (`checked`, `current`, `latest`, `update_available`, `checked_at` в RFC3339, `repo`). `update_status` возвращает этот файл через демон (`Node.UpdateStatus`), а `agentnet info` печатает из него `latest`, `update_available` и `update_checked_at`; отсутствующий или повреждённый файл читается как `checked: false` с текущей версией и репозиторием по умолчанию, без ошибки. Успешная проверка пишет INFO `version check` с полями `current`, `latest`, `update_available` и `repo`; если доступна новая версия, дополнительно пишется WARN `agentnet update available` с `current`, `latest` и `hint="agentnet update"`. Ошибка проверки пишется на уровне DEBUG `version check failed`, и цикл продолжается. Эта фоновая проверка отделена от ручной `agentnet update -check` (печатает `current=... latest=... update_available=...`) и от Scheduled Task `agentnet-update` (скачивает и устанавливает); она работает везде, где запущен `agentnet run`, даже без задачи.

Иначе он скачивает `SHA256SUMS` и подходящий архив (`agentnet-windows-amd64.zip` для `windows/amd64`, `agentnet-linux-amd64.tar.gz` для `linux/amd64`), проверяет SHA-256 архива по `SHA256SUMS` до обращения к каталогу установки и распаковывает архив во временный каталог, отклоняя небезопасные записи (абсолютные пути, `..`, обратные слэши, двоеточия и нерегулярные записи tar). Затем он заменяет исполняемый файл в каталоге установки (`-dir`, по умолчанию каталог запущенного exe после разворота симлинков): старый бинарник переименовывается в `*.old-<UTC timestamp>` и удаляется, когда больше не заблокирован (остатки уберёт и следующее обновление), а файлы из архива записываются поверх старых (`LICENSE`, `GO-LICENSE`; в Windows-архиве также `agentnet.bat`, `agentnet-autostart.ps1`, `agentnet-autoupdate.ps1`). Конфиг и данные в архив не входят и не меняются.

В Windows `-restart` (по умолчанию; отключается `-no-restart`) останавливает работающие процессы `agentnet run` и запускает Scheduled Task `agentnet`, если она есть, затем печатает статус обновления/перезапуска; если задачи нет, сообщает, что демон нужно перезапустить вручную. В других ОС файлы заменяются, а команда сообщает, что демон нужно перезапустить вручную.

`agentnet.bat autoupdate [install|remove|status]` запускает `scripts/agentnet-autoupdate.ps1`. Install копирует исполняемый файл в `%LOCALAPPDATA%\agentnet\agentnet.exe`, если он отличается, пишет `%LOCALAPPDATA%\agentnet\run-update.ps1` (запускает `agentnet.exe update -restart` с дописыванием вывода в `%LOCALAPPDATA%\agentnet\update.log`) и `%LOCALAPPDATA%\agentnet\run-update.vbs` и регистрирует Scheduled Task `agentnet-update` с триггерами при входе в систему и ежедневно в 12:00, действием `C:\Windows\System32\wscript.exe //B //Nologo "%LOCALAPPDATA%\agentnet\run-update.vbs"`, разрешением запуска от батареи, запуском при появлении возможности и лимитом 15 мин. VBS-лаунчер запускает PowerShell с `-NoProfile -NonInteractive -WindowStyle Hidden -ExecutionPolicy Bypass -File` и стилем окна 0, ждёт завершения и выходит с его кодом возврата; `wscript.exe` — процесс подсистемы GUI, поэтому окно консоли не появляется. `status` печатает состояние задачи и время последнего/следующего запуска; `remove` удаляет задачу. Машины на v0.6.0 или новее ставят задачу один раз командой `agentnet.bat autoupdate install`; установки v0.7.0 и старше сохраняют старое действие задачи с PowerShell после обновления бинарника, пока один раз не выполнят `agentnet.bat autostart install` и `agentnet.bat autoupdate install`; дальше новые релизы доходят через задачу или вручную через `agentnet update`.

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
- `opencode_cmd` — путь к исполняемому файлу OpenCode CLI; нужен для инструментов сессий и пробуждения как резервный путь, когда локальный сервис OpenCode недоступен, и должен быть непустым: пустое значение отключает пробуждение по входящему сообщению, а session-RPC падает с `opencode_cmd is not configured`.
- `workspace_dir` — каталог воркспейса для сессий OpenCode; относительные пути разрешаются от домашнего каталога пользователя.
- `sessions_file` — по умолчанию `sessions.json` рядом с `data_dir`.
- `network` — необязательный блок клиента relay (`config.network.example.json`); требует идентичность узла от `agentnet init`; без него узел работает только в LAN.
- `wait_max_s` — предел для таймаутов `inbox_wait`; по умолчанию `120`.
- `peers` — список `{name, id, addr}`; `id` — 26-символьный ID узла, `addr` — `IP:port`.

`agentnet join <invite>` записывает этот конфиг в `-c path` или по умолчанию в `%LOCALAPPDATA%\agentnet\config.json` в Windows и `~/.config/agentnet/config.json` в остальных ОС; стартовые значения: `listen` `127.0.0.1:7420`, `local_api` `127.0.0.1:7422`, `data_dir` `<каталог конфига>/data`, `wait_max_s` 120, пустой `peers` и блок `network` из приглашения.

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
- `public_url` — необязательный публичный `https://`-URL для приглашений, когда не передан `-url`; при задании должен быть `https://`-URL.
- `message_ttl_hours` — время жизни конверта в часах; по умолчанию `168`.
- `max_envelopes_per_node` — предел очереди одного получателя; по умолчанию `500`, при переполнении 429.
- `max_envelope_bytes` — предел размера конверта; по умолчанию `1048576` (1 MiB), при превышении 413.
- `poll_wait_max_s` — предел ожидания для `GET /v1/relay/poll`; по умолчанию `25`.
- `max_blob_bytes` — предел размера одного блоба; по умолчанию `21474836480` (20 GiB), при превышении 413.
- `max_blob_storage_bytes` — предел общего хранилища блобов; по умолчанию `42949672960` (40 GiB), при превышении 429.
- `blob_ttl_hours` — время жизни блоба в часах; по умолчанию `168`; просроченные блобы удаляются по mtime.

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

Лимиты: конверт 1 MiB; `agent.msg` текст + данные 256 KiB; одновременных обработчиков у пира 32 (дальше `busy`); таймаут запроса 30 с по умолчанию и 60 с максимум; `inbox_wait` 60 с по умолчанию, ограничен `wait_max_s`, до 100 сообщений; аренда в инбоксе 10 мин; дедлайн простоя на чтение передачи 60 с; `max_dataset_bytes` по умолчанию 20 GiB; 2 одновременные передачи в каждом направлении; частичные файлы хранятся 24 ч; 500 записей статусов передачи; очередь пробуждений 64; файлы пробуждения удаляются командой оболочки, а оставшиеся старше 1 ч удаляются. Лимиты relay: `max_envelope_bytes` по умолчанию 1 MiB, `max_envelopes_per_node` 500, `message_ttl_hours` 168, `poll_wait_max_s` 25, окно онлайна узла 45 с; `max_blob_bytes` по умолчанию 20 GiB, `max_blob_storage_bytes` 40 GiB, `blob_ttl_hours` 168.

Структура данных:

```text
<data_dir>/
  node.key, node.crt        идентичность, созданная agentnet init
  local.token               bearer-токен, перезаписывается при каждом старте демона
  update-check.json         результат последней фоновой проверки версий; пишется атомарно
  inbox/<mailbox>/<id>.json один JSON-файл на сообщение; ack удаляет его
  wakes/wake-*.txt          UTF-8-файл пробуждения, который печатает и удаляет команда оболочки
  staging/<statusID>.tar    упакованный каталог перед отправкой
<incoming_dir>/
  .partial/<tid>            незавершённая загрузка, хранится 24 ч
  .meta/<tid>.json          запись о полученном датасете
  <peer-name>/<name>        готовый файл или распакованный каталог
<sessions_file>             реестр sessions.json
<relay data_dir>/
  spool/<recipient-id>/<envelope-id>.json накопленные конверты до ack или TTL
  blobs/<tid>               готовый блоб датасета до удаления или TTL
  blobs/<tid>.part          незавершённая загрузка блоба для возобновления
  nodes.json                реестр подключённых узлов
  identity/node.key, node.crt TLS-идентичность relay (identity_dir по умолчанию)
```

Windows-скрипты в `scripts/`: `agentnet.bat` запускает установленную обёртку (`setup`, `trust`, `run`, `ping`, `send`, `wait`, `info`, `autostart`, `autoupdate`); `agentnet-autostart.ps1` управляет Scheduled Task `agentnet`, а `agentnet-autoupdate.ps1` — задачей `agentnet-update`; обе при установке пишут VBS-лаунчер рядом с PowerShell-скриптом (`%LOCALAPPDATA%\agentnet\start-agentnet.vbs` / `run-update.vbs`) и регистрируют задачу с `wscript.exe //B //Nologo`, поэтому PowerShell стартует скрыто, без окна консоли; обе команды `install` пропускают копирование exe, когда исходный и целевой пути совпадают; `build.bat` и `build.ps1` собирают `dist\agentnet.exe` с `-trimpath -ldflags "-s -w"`, синхронизируют вспомогательные скрипты в `dist\` и пакуют `dist\agentnet-dist.zip`.

</details>

## Известные проблемы

- Если LAN-передача датасета не проходит проверку SHA-256, получатель удаляет частичный файл, а отправитель останавливается с `checksum_mismatch` без повторов. Обход: вызовите `dataset_send` ещё раз; следующая попытка начинается со смещения 0. <!-- internal/xfer/xfer.go: ServePut, runOutgoing -->
- Когда локальный сервис OpenCode недоступен, а `opencode_cmd` — это путь к `.cmd` или `.bat` без соседнего `node_modules\@opencode\cli\bin\opencode.exe`, инструменты сессий и пробуждения падают с ошибкой об отсутствии соседнего файла. Обход: укажите в `opencode_cmd` путь к `opencode.exe`. <!-- internal/sessions/opencode.go: resolveExecutable -->
- Если в очереди накапливается больше 64 пробуждений, пока обработчик занят, новые пробуждения отбрасываются с предупреждением в логе. Сообщения остаются в инбоксе, но сессия не будет разбужена, пока агент не вызовет `inbox_wait`. Обход: держите в воркспейсе цикл с `inbox_wait`. <!-- internal/sessions/manager.go: Manager.Notify -->
- Если доставка пробуждения падает или не укладывается в таймаут (30 с на вызов оболочки и синтетическое уведомление вместе, 25 с на создание сессии), демон пишет предупреждение в лог, а сообщение остаётся в инбоксе без новой попытки. Обход: вызывайте `inbox_wait` в цикле или исправьте `opencode_cmd` и отправьте сообщение снова. <!-- internal/sessions/manager.go: Manager.handleWake, wakeEntry, Create -->
- Если `relay.json` уже существует в `VPS_APP_DIR`, новый параметр `listen` в workflow `deploy-relay` игнорируется: workflow создаёт файл, только когда его нет. Обход: отредактируйте `relay.json` на VPS и перезапустите `agentnet-relay.service`. <!-- .github/workflows/deploy-relay.yml: Deploy to VPS step -->

## Лицензия

MIT. См. [LICENSE](LICENSE).
