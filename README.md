# TeleBOYANkeeper

[![CI](https://github.com/k0stett/teleboyankeeper/actions/workflows/ci.yml/badge.svg)](https://github.com/k0stett/teleboyankeeper/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/k0stett/teleboyankeeper)](https://github.com/k0stett/teleboyankeeper/releases/latest)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

**Боянометр для Telegram-канала** — TeleBOYANkeeper хранит нормализованные копии картинок из одного канала и проверяет вложенные изображения либо ссылки на фотографии в других публичных Telegram-каналах. Запросы принимаются из «Сообщений каналу» и, опционально, из разрешённого личного чата владельца с ботом. Если картинка уже встречалась, бот отвечает ссылкой на самый старый найденный пост; иначе отвечает:

> Проверка боянометром пройдена успешно.

Проект написан на Go, собирается в один статический бинарник и запускается тремя постоянными контейнерами: `collector`, `analyzer` и Redis. Одноразовые команды `importer` и `auth` используют тот же образ. В runtime-образе нет shell, Python и пакетного менеджера.

## Установка из релиза

Для версии 1.1 используйте самодостаточный архив `teleboyankeeper-1.1.0.tar.gz` из [GitHub Releases](https://github.com/k0stett/teleboyankeeper/releases/latest). Он содержит исходники, vendored-зависимости и все файлы Compose, необходимые для локальной сборки без исчезающих Go-пакетов. SHA-256 публикуется в тексте Release.

```bash
tar -xzf teleboyankeeper-1.1.0.tar.gz
cd teleboyankeeper-1.1.0
cp .env.example .env
chmod 600 .env
```

После заполнения `.env` продолжите с раздела «Быстрый запуск» ниже.

```mermaid
flowchart LR
    TG[Telegram] -->|Bot API updates| C[collector]
    U[MTProto user session] -->|полная история| C
    E[Telegram Desktop JSON export] -->|одноразовый import| I[importer]
    C -->|128x128 PNG| F[(content volume)]
    C -->|ID → filename, hashes, FIFO| R[(Redis AOF)]
    I -->|128x128 PNG| F
    I -->|ID → filename, hashes, readiness| R
    R -->|image request job| A[analyzer]
    F -->|проверка кандидатов| A
    W[Public Telegram Post Widget] -->|фото по ссылке t.me| A
    A -->|sendMessage reply| TG
```

## Важное ограничение Telegram

Одного bot token недостаточно для первичного сбора старой истории. В HTTP Bot API нет метода чтения истории, ожидающие updates хранятся не более 24 часов, а MTProto-метод `messages.getHistory` разрешён только пользовательским аккаунтам. Поэтому:

- новые посты, Channel Direct Messages и разрешённый личный чат владельца обрабатываются ботом через постоянный `getUpdates` long polling;
- рекомендуемый первичный backfill выполняется офлайн из JSON-экспорта отдельного канала, созданного Telegram Desktop;
- MTProto user-session остаётся альтернативой для автоматического первичного backfill и последующих периодических сверок истории;
- если `REQUIRE_HISTORY=false`, проект работает без user-session, но начинает архив только с новых постов.

Bot API также не предоставляет содержимое произвольного чужого поста по вставленной ссылке. Для запросов вида `https://t.me/public_channel/123` analyzer использует публичный Telegram Post Widget, извлекает только статичную фотографию точного поста и скачивает её через тот же proxy, если он настроен. Это best-effort интеграция с публичной web-разметкой Telegram: приватные, удалённые и защищённые посты, видео, анимации, документы без доступной фотографии и любой другой контент молча игнорируются.

Это ограничение Telegram, а не выбранной библиотеки: [Bot API — Getting updates](https://core.telegram.org/bots/api#getting-updates), [messages.getHistory — Only users](https://core.telegram.org/method/messages.getHistory). Возможность экспорта данных описана в [анонсе Telegram Desktop](https://telegram.org/blog/export-and-more) и [инструкции Telegram](https://bugs.telegram.org/c/60/1000).

## Быстрый запуск

Требуются Docker Engine с Compose plugin и Telegram-бот от BotFather. Именно бот, которому принадлежит указанный `TELEGRAM_BOT_TOKEN`, должен быть добавлен администратором канала из `TARGET_CHANNEL_ID`.

Из администраторских прав обязательно только **«Управление личными сообщениями»** (`can_manage_direct_messages`). Статус администратора даёт боту live-обновления публикаций канала, а это право — доступ к «Сообщениям каналу» и возможность отвечать в соответствующей DM-теме. Права публиковать, редактировать или удалять сообщения, управлять подписчиками, видеочатами либо историями не требуются: TeleBOYANkeeper ничего не публикует непосредственно в канал. Collector и analyzer проверяют статус и `can_manage_direct_messages` через Bot API; без них healthcheck станет unhealthy.

1. Создайте локальную конфигурацию:

   ```bash
   cp .env.example .env
   chmod 600 .env
   ```

2. Заполните как минимум:

   ```dotenv
   TELEGRAM_BOT_TOKEN=...
   TARGET_CHANNEL_ID=-1001234567890
   TARGET_CHANNEL_USERNAME=public_channel_name
   ```

   Если известен положительный MTProto ID `1234567890`, Bot API ID равен `-1001234567890`. Для публичного канала ссылки будут иметь вид `https://t.me/public_channel_name/<message_id>`.

3. Для полного backfill откройте именно целевой канал в Telegram Desktop и выберите `⋮` → **Export chat history**. Если Telegram сначала назначил защитное ожидание, дождитесь его, пока обычные сервисы продолжают работать. Когда экспорт уже разрешён, остановите изменяющие каталог процессы и создайте свежий export после остановки:

   ```bash
   docker compose stop collector analyzer
   ```

   В диалоге экспорта:

   - выберите формат **Machine-readable JSON**, не HTML;
   - включите **Photos** и **Files**;
   - **GIFs** и **Stickers** включать не требуется;
   - задайте весь доступный период истории;
   - задайте лимит размера, достаточный для статичных картинок, которые требуется индексировать.

   GIF-анимации и стикеры намеренно не входят в каталог ни при JSON import, ни при live Bot API-сборе, ни при MTProto-сверке. Это сохраняет одинаковую семантику всех способов наполнения каталога. Уже созданный экспорт, в котором Telegram не вложил GIF из-за ограничения размера, можно использовать повторно: importer пропустит такие записи и не сочтёт архив неполным. Требование выставлять 50 МБ только ради GIF отсутствует.

   После недавнего входа Telegram может попросить подтвердить экспорт с другого устройства или подождать до 24 часов — это штатная защита Telegram Desktop. Не держите collector выключенным в течение этого ожидания: остановите его непосредственно перед повторным, уже разрешённым экспортом.

   В `EXPORT_DATA_PATH` укажите либо каталог полученного экспорта, либо ZIP-архив с ним. В обоих случаях внутри должен находиться созданный Telegram Desktop `result.json` и указанные в нём медиафайлы. Например:

   ```dotenv
   REQUIRE_HISTORY=true
   EXPORT_DATA_PATH=./export
   ARCHIVE_ALL_DATES_CONFIRMED=true
   # или: EXPORT_DATA_PATH=./my-channel-export.zip
   ```

   Импорт выполняется офлайн и не требует `TELEGRAM_API_ID`, `TELEGRAM_API_HASH`, телефона или user-session.
   Для статичных картинок из экспорта действует отдельный лимит `MAX_IMPORT_IMAGE_BYTES` (по умолчанию `64MiB`) и общий лимит `MAX_IMAGE_PIXELS`. `MAX_DOWNLOAD_BYTES` относится к сетевым загрузкам при live/MTProto-сборе. Если экспорт содержит более крупную статичную картинку, importer завершится ошибкой с ID сообщения, а `MAX_IMPORT_IMAGE_BYTES` можно осознанно увеличить в `.env`.

   Важно: `result.json` не сообщает importer, какой диапазон дат был выбран. Он проверяет ID канала и полноту всех перечисленных в JSON медиа, но не может обнаружить сообщения, целиком исключённые фильтром дат. Поэтому команда fail-closed требует явного `ARCHIVE_ALL_DATES_CONFIRMED=true`; выставляйте его только после выбора всего периода.

4. Подготовьте bind-mount каталоги. UID/GID должны совпадать с `PUID`/`PGID` из `.env`:

   ```bash
   install -d -m 0750 data/content data/redis
   install -d -m 0700 data/session
   chown -R 1000:1000 data/content data/session
   ```

   Redis-контейнер самостоятельно подготавливает свой каталог. При нестандартных правах на хосте может потребоваться отдельно дать ему доступ к `data/redis`.

5. Если выбран JSON backfill, оставьте остановленные на шаге 3 app-процессы выключенными, поднимите только Redis, выполните importer и только затем снова запустите приложение:

   ```bash
   docker compose stop collector analyzer
   docker compose build
   docker compose up -d --force-recreate redis
   docker compose run --rm importer
   # Только после успешного importer (exit code 0):
   docker compose up -d collector analyzer
   ```

   `importer` получает только ID канала, Redis/content paths и лимиты обработки. Compose намеренно не передаёт ему `TELEGRAM_BOT_TOKEN` и MTProto credentials. Успешный полный импорт атомарно публикует новое поколение каталога в Redis и тем самым удовлетворяет gate `REQUIRE_HISTORY=true` без `api_id`/`api_hash`. Завершите export/import/start желательно заметно быстрее 24 часов, чтобы collector успел забрать накопившиеся Bot API updates.

6. Вместо шагов 3 и 5 можно включить автоматический MTProto backfill и сверку. Получите `api_id` и `api_hash` на [my.telegram.org/apps](https://my.telegram.org/apps), заполните `TELEGRAM_API_ID`, `TELEGRAM_API_HASH`, `TELEGRAM_PHONE` и один раз выполните:

   ```bash
   docker compose run --rm auth
   ```

   Команда интерактивно запросит код Telegram и, если включён, пароль 2FA. Сессия сохраняется в `SESSION_DATA_PATH`; это чувствительный файл уровня активной авторизации аккаунта. При настроенном MTProto collector автоматически выполняет первичный backfill и затем сверяет историю с периодом `HISTORY_SYNC_INTERVAL`.

7. Запустите сервисы, если они ещё не запущены после импорта:

   ```bash
   docker compose up -d --build
   docker compose ps
   docker compose logs -f collector analyzer
   ```

При `REQUIRE_HISTORY=true` analyzer ожидает либо успешного полного импорта JSON-архива, либо завершения первичного MTProto backfill и не отвечает по заведомо неполному каталогу. При `REQUIRE_HISTORY=false` он стартует сразу после обычных healthchecks collector.

Collector эксклюзивно владеет очередью `getUpdates` и при старте отключает webhook, не удаляя ожидающие updates. Нельзя одновременно запускать с тем же токеном другой webhook или poller.

## Конфигурация

Главные параметры находятся в `.env`:

| Переменная | Назначение |
|---|---|
| `TELEGRAM_BOT_TOKEN` | Токен от BotFather для бота-администратора целевого канала; обязательно право `can_manage_direct_messages` |
| `TARGET_CHANNEL_ID` | Bot API ID канала в формате `-100...` |
| `TARGET_CHANNEL_USERNAME` | Username публичного канала без `@` |
| `TARGET_CHANNEL_LINK_BASE` | Необязательный явный префикс ссылок |
| `PRIVATE_CHAT_USER_ID` | Единственный numeric user ID, которому разрешено проверять картинки в личном чате с ботом; `0` отключает возможность |
| `REQUIRE_HISTORY` | Не запускать analyzer до полного JSON import или MTProto backfill (`true` по умолчанию) |
| `EXPORT_DATA_PATH` | Host-каталог Telegram Desktop JSON export либо ZIP-архив с ним |
| `ARCHIVE_ALL_DATES_CONFIRMED` | Явное подтверждение выбора всего периода; обязательно `true` для importer |
| `MAX_EXPORT_JSON_BYTES` | Максимальный допустимый размер распакованного `result.json`, по умолчанию `8GiB` |
| `TELEGRAM_API_ID`, `TELEGRAM_API_HASH` | Необязательные credentials приложения для автоматического MTProto backfill/сверки |
| `TELEGRAM_PHONE` | Телефон user-session, нужен только альтернативной команде `auth` |
| `TELEGRAM_PROXY_URL` | `http://`, `https://`, `socks5://` или `socks5h://`, включая optional basic auth; используется также для публичных `t.me`/CDN-загрузок |
| `TELEGRAM_BOT_API_URL` | Bot API endpoint; по умолчанию официальный cloud API |
| `CONTENT_DATA_PATH` | Host-каталог 128×128 PNG |
| `REDIS_DATA_PATH` | Host-каталог Redis AOF |
| `SESSION_DATA_PATH` | Host-каталог секретного файла MTProto user-session; не нужен JSON importer |
| `HISTORY_SYNC_INTERVAL` | Период поддерживающей MTProto-сверки, по умолчанию `15m` |
| `MAX_DOWNLOAD_BYTES` | Лимит сетевой загрузки статичной картинки при live/MTProto-сборе и проверке публичной ссылки, по умолчанию `20MiB` |
| `MAX_IMPORT_IMAGE_BYTES` | Отдельный лимит статичной картинки для офлайн-импорта, по умолчанию `64MiB` |
| `MAX_IMAGE_PIXELS` | Защита от decompression bomb; по умолчанию 8 Мп |
| `DEBUG` | Диагностировать результат сравнения каждого успешно обработанного DM (`false` по умолчанию) |
| `PHASH_THRESHOLD`, `DHASH_THRESHOLD` | Радиусы отбора кандидатов |
| `SIMILARITY_THRESHOLD` | Финальный порог структурного сходства, по умолчанию `0.92` |
| `CANDIDATE_LIMIT` | Максимум PNG для точной проверки одного запроса |

Облачный Bot API позволяет боту скачать файл размером не более 20 МБ. Для больших image documents нужен отдельный [Local Bot API Server](https://core.telegram.org/bots/api#using-a-local-bot-api-server) и соответствующий `TELEGRAM_BOT_API_URL`.

Если канал приватный и `TARGET_CHANNEL_LINK_BASE` не указан, ссылка выводится как `https://t.me/c/<internal-channel-id>/<message-id>`. Пользователь, написавший каналу, не обязательно имеет доступ к приватному каналу; гарантированно открываемые ответы возможны только для публичного канала.

## Хранение и обработка

Для каждой картинки collector:

1. проверяет encoded size и заявленное число пикселей;
2. учитывает JPEG EXIF orientation;
3. накладывает прозрачность на белый фон;
4. сохраняет пропорции и вписывает изображение в белый canvas 128×128;
5. пишет lossless PNG атомарным rename;
6. сохраняет в Redis пару `message_id → filename`, SHA-256 нормализованных RGB-пикселей, 64-bit pHash и 64-bit dHash.

Имена имеют вид `<message_id>-<hash-prefix>.png`. Пропуски в ID сообщений нормальны: история читается страницами, а не перебором чисел. MTProto backfill имеет возобновляемые offset/snapshot/cursor. JSON import при повторном запуске идемпотентно перечитывает архив с начала.

Analyzer загружает компактный hash-каталог в память. Сначала он ищет точный SHA-256, затем дешёво отбирает кандидатов через XOR+POPCNT pHash/dHash, после чего загружает не более `CANDIDATE_LIMIT` миниатюр и подтверждает совпадение блочным RGB-SSIM. На Intel N100 это дешевле и предсказуемее GPU/OpenVINO; аппаратное ускорение не требуется.

`PHASH_THRESHOLD` и `DHASH_THRESHOLD` — не проценты сходства, а максимально допустимое число различающихся битов в соответствующих 64-битных хешах. Расстояние `0` означает одинаковый хеш, `64` — различаются все биты. Кандидат проходит дальше только при одновременном выполнении обоих условий: `pDistance <= PHASH_THRESHOLD` и `dDistance <= DHASH_THRESHOLD`. pHash описывает преимущественно общую низкочастотную композицию, а dHash — горизонтальные перепады яркости и контуры. Эти расстояния служат только предварительным фильтром; окончательное решение принимает RGB-SSIM. Точное совпадение SHA-256 нормализованных пикселей обходит все пороги.

При `DEBUG=true` analyzer после успешно отправленного ответа пишет одну JSON-запись `DM image analyzed`. В ней есть итог `exact_match`, `perceptual_match` или `no_match`, причина, размеры hash-кандидатных выборок, лучший проверенный кандидат и его pHash/dHash/SSIM-метрики даже при результате ниже `SIMILARITY_THRESHOLD`. Если оба hash-фильтра не пропустили ни одной записи, выводится ближайшая к их границам запись. Также журналируется достижение `CANDIDATE_LIMIT`. `file_id`, chat/topic ID, содержимое сообщения и изображения в диагностический лог не попадают.

Channel Direct Messages распознаются только по `chat.is_direct_messages`, затем `getChat` обязан подтвердить `parent_chat.id == TARGET_CHANNEL_ID`. Ответ передаёт одновременно `chat_id`, `direct_messages_topic_id` и `reply_parameters.message_id`, как требует актуальный [Bot API](https://core.telegram.org/bots/api#sendmessage).

Если `PRIVATE_CHAT_USER_ID` положителен, фотографии и статичные image-документы из обычного личного чата этого пользователя с ботом проходят ту же проверку. Collector требует одновременного совпадения `chat.type=private`, `chat.id` и `from.id` с настроенным ID; сообщения от имени чата и от любых других пользователей молча игнорируются. Analyzer повторно проверяет источник и тип чата до скачивания файла и отправляет ответ без `direct_messages_topic_id`. Авторизация привязана к неизменяемому numeric ID, а не к username. Текстовые команды, включая `/start`, текущая реализация не обрабатывает.

В обоих разрешённых типах чата можно вместо файла прислать одну видимую в тексте HTTPS-ссылку на публичный пост вида `https://t.me/channel_name/123`. Поддерживаются также домен `telegram.me`, web-preview путь `/s/` и обычные query/fragment: перед запросом они отбрасываются, а analyzer сам строит безопасный canonical URL с `single=1`. Скрытые ссылки, привязанные к произвольному тексту, и адреса без `https://` не обрабатываются. Вложенная картинка имеет приоритет над ссылкой. Если сообщение содержит две разные поддерживаемые ссылки, запрос считается неоднозначным и игнорируется. При наличии статичной фотографии она проходит тот же полный pipeline сравнения и получает обычный ответ; если точный пост недоступен или содержит только иной вид контента, ответ не отправляется.

Альбом Telegram приходит как несколько сообщений с общим `media_group_id`; текущая реализация проверяет и отвечает на каждую его картинку отдельно. Очередь Redis сохраняет порядок отдельных сообщений.

## Надёжность

- Redis работает с AOF `appendfsync everysec` и политикой `noeviction` — данные не вытесняются молча.
- Bot update offset продвигается только после сохранения поста или постановки DM в очередь.
- DM-очередь использует `ready/pending/dead-letter`; незавершённый job возвращается первым после рестарта. Для публичной ссылки в job хранится только нормализованная пара username/message ID, поэтому каждая retry-попытка получает свежий временный CDN URL.
- Обработка идёт одним analyzer worker строго последовательно.
- Между внешним `sendMessage` и Redis ACK нет общей транзакции. При падении в этом узком окне возможен повторный ответ; потеря запроса считается хуже дубликата.
- Редактирование постов обрабатывается через `edited_channel_post`; если картинку убрали, запись и live-каталог удаляются. Telegram не сообщает боту удалённую целиком публикацию после длительного простоя, поэтому ссылка на удалённый пост может остаться в архиве.
- В live-сборе и MTProto-сверке повреждённая или неподдерживаемая статичная картинка журналируется как ошибка одного объекта. JSON importer действует строже: отсутствующий, повреждённый или превышающий лимит файл выбранной статичной картинки прерывает импорт и не выставляет признак готового каталога. Намеренно исключённые GIF и стикеры под это правило не подпадают.
- JSON importer пишет Redis-индексы в отдельное поколение и только после чистого EOF атомарно заменяет canonical-каталог. Параллельные live/MTProto изменения на это время отклоняются и повторяются позже; analyzer сам приостанавливает ответы, пока каталог не готов. После прерывания безопасно запустить ту же команду снова.
- При повторном snapshot-import старые Redis-записи заменяются, но уже неиспользуемые PNG могут остаться в `CONTENT_DATA_PATH` как безопасные orphan-файлы; лимита диска проект не предполагает.

Префикс Redis-ключей: `teleboyankeeper:v1:{channel:<id>}`. Внутри находятся hashes `images:messages`, `images:features`, high-water marks, sync cursors и durable DM queue.

## Healthchecks

Оба app-сервиса имеют `/livez` и aggregate `/healthz`; порт доступен только внутри контейнера. Docker healthcheck вызывает сам статический бинарник, поэтому `curl` в runtime-образе не нужен.

Collector проверяет:

- heartbeat long-poll worker;
- Redis `PING`;
- Bot API через настроенный proxy или напрямую, включая доступ к целевому каналу и право `can_manage_direct_messages`;
- доступность TCP endpoint proxy, если он указан;
- запись в content volume;
- готовность полного каталога из JSON либо MTProto, если `REQUIRE_HISTORY=true`;
- авторизацию и свежесть MTProto до завершения первичного backfill; после уже готового JSON-каталога ошибки необязательной MTProto-сверки остаются видны в логах collector.

Analyzer дополнительно проверяет загрузку каталога и чтение content volume. Redis как инфраструктурный сервис проверяет собственный `redis-cli PING`; Telegram/proxy к нему неприменимы.

```bash
docker compose ps
docker inspect --format '{{json .State.Health}}' teleboyankeeper-collector-1
docker compose exec collector /app/teleboyankeeper healthcheck http://127.0.0.1:8080/healthz
```

## Ресурсы

Compose ограничивает суммарную квоту тремя сервисами примерно половиной одного CPU:

- collector: 224 MiB, 0.20 CPU;
- analyzer: 224 MiB, 0.25 CPU;
- Redis: 384 MiB container / 256 MiB data maxmemory, 0.05 CPU.

Итого лимиты постоянно работающих сервисов ниже 1 ГБ. В рекомендуемом workflow одноразовый importer запускается при остановленных collector/analyzer и ограничен 320 MiB, 0.45 CPU; вместе с Redis это не более 704 MiB и 0.50 CPU по container limits. Каталог PNG хранится в `CONTENT_DATA_PATH`: убедитесь, что этот каталог размещён на достаточно быстром накопителе для объёма архива и требуемой задержки сравнения; конкретный тип диска проект не требует. В RAM находятся хеш-индекс, ограниченное число кандидатов analyzer и текущая обрабатываемая картинка. Для сотен тысяч или миллионов картинок накладные расходы Redis и in-memory каталога analyzer могут превысить заданные лимиты; тогда увеличьте `maxmemory`/`mem_limit` либо мигрируйте repository layer на SQLite. При `noeviction` следующая попытка записи проявится явной ошибкой и unhealthy состоянием, а не молчаливой потерей индекса.

## Обновление, резервная копия и проверка

В репозитории фиксируются `go.mod`, `go.sum` и `vendor/`; Docker build использует `-mod=vendor`, поэтому исчезновение старого пакета из внешнего репозитория не ломает сборку. Builder, Redis и минимальный Debian 12 distroless runtime закреплены также по immutable image digest.

```bash
make test
make vet
make build
docker compose --env-file .env.example config --quiet
```

Для консистентной offline-копии остановите сервисы и скопируйте каталоги из `CONTENT_DATA_PATH`, `REDIS_DATA_PATH` и, если используется MTProto, `SESSION_DATA_PATH`. Исходный Telegram Desktop export из `EXPORT_DATA_PATH` можно хранить отдельно для повторного импорта. Не публикуйте `.env`, session file или URL proxy с паролем. После случайного раскрытия bot token немедленно перевыпустите его через BotFather.

## Безопасность и лицензия

Не публикуйте `.env`, Telegram export, Redis/content volumes или MTProto session. Уязвимости следует сообщать приватно по инструкции в [SECURITY.md](SECURITY.md).

Проект распространяется по permissive-лицензии [MIT](LICENSE).
