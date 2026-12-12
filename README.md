# PR-Agent Go для Gitea и Jenkins

CLI читает pull request из Gitea, вызывает OpenAI-совместимый Chat Completions API и публикует результат в Gitea. Jenkins запускает бинарник на один PR или на одну доставку webhook. Бинарник собран на стандартной библиотеке Go. На ноде нужен сетевой доступ к двум API. Репозиторий на ноде клонировать не требуется.

## Сборка и запуск в Docker

Dockerfile компилирует агент из исходников на Go 1.27.5. Для изолированной сборки заранее загрузите `golang:1.27.5` в локальный Docker Engine. Команда выполняется из каталога `pr-agent-go`. [Многостадийная сборка Docker](https://docs.docker.com/build/building/multi-stage/)

```sh
docker build --network=none --pull=false -t pr-agent-go:local .
```

Для запуска через `--network=none` установите на хосте `bin/pr-agent-egress`, собранный на Go 1.27.5 или новее.

```sh
GOTOOLCHAIN=local GOENV=off GOPROXY=off GOSUMDB=off GOTELEMETRY=off CGO_ENABLED=0 \
  go build -trimpath -ldflags='-s -w' -o bin/pr-agent-egress ./cmd/pr-agent-egress
./run-container.sh review --pr-url https://gitea.example.com/team/repo/pulls/17 --dry-run
```

Финальная стадия `scratch` содержит только статический бинарник. Скрипт запускает контейнер в `--network=none`. Два Unix-сокета передают трафик только к хостам и портам из `GITEA_URL` и `OPENAI_BASE_URL`. Хостовый ретранслятор использует системный DNS для этих двух имён. Если запуск должен обходиться и без DNS, задайте IP соответствующих сервисов через `PR_AGENT_GITEA_IP` и `PR_AGENT_LLM_IP`. Имя HTTP и проверка TLS остаются привязаны к базовым URL. Внутри контейнера проверяются origin и подпуть каждого запроса, а также TLS-сертификаты. Корпоративный CA можно задать файлом через `PR_AGENT_CA_FILE`. По умолчанию используется системный PEM bundle Linux-ноды. [Сетевой режим Docker none](https://docs.docker.com/engine/network/drivers/none/) · [Релизы Go](https://go.dev/doc/devel/release)

Для установки на Jenkins-ноду нужны локальный образ, `run-container.sh` и `bin/pr-agent-egress` в том же каталоге, что и скрипт. Компилятор нужен только на машине сборки. `PR_AGENT_IMAGE` переопределяет локальный тег, `PR_AGENT_DOCKER_SOCKET` — путь к Unix-сокету локального Docker Engine.

```sh
docker --host unix:///var/run/docker.sock save -o pr-agent-go-image.tar pr-agent-go:local
docker --host unix:///var/run/docker.sock load -i pr-agent-go-image.tar
```

## Настройка

| Переменная | Назначение |
| --- | --- |
| `GITEA_URL` | Базовый адрес Gitea без `/api/v1`, включая подпуть установки. |
| `GITEA_WEB_URL` | Дополнительный браузерный адрес, если он отличается от адреса API. |
| `GITEA_TOKEN` | Токен служебного пользователя с доступом к целевым репозиториям. Для штатной публикации используйте `write:repository`, `write:issue`, `read:user`. Для изменения описания и заголовка также нужны права редактирования PR. |
| `OPENAI_BASE_URL` | Явный базовый адрес API с версией, например `https://llm.example.com/v1`. |
| `OPENAI_API_KEY` | Секрет для Bearer-аутентификации. |
| `OPENAI_MODEL` | Идентификатор модели на сервере. |
| `CHANGE_URL` | URL PR от Jenkins Multibranch. Флаг `--pr-url` имеет приоритет. |

Модель получает заголовок, описание и diff PR. При включённом контексте она также получает исходники на SHA головы и выборку коммитов. Для приватных репозиториев используйте подходящий для этого API. Запрос идёт на `POST /chat/completions` без стриминга. [Gitea API и токены](https://docs.gitea.com/1.26/development/api-usage/) · [OpenAI Chat Completions](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create)

## Команды

```sh
./run-container.sh review --pr-url https://gitea.example.com/team/repo/pulls/17 --dry-run
./run-container.sh review --incremental
./run-container.sh review --test-context-bytes=32768
./run-container.sh describe --update-description --update-title
./run-container.sh ask --question 'Как изменились повторы вызовов?'
./run-container.sh ask_line --location 'src/main/java/Service.java:20-22' --question 'Почему здесь нужен lock?'
./run-container.sh generate_labels
./run-container.sh add_docs
./run-container.sh update_changelog --changelog CHANGELOG.md
./run-container.sh similar_issue --issue-url https://gitea.example.com/team/repo/issues/42
./run-container.sh config
```

| Команда | Поведение |
| --- | --- |
| `review`, `improve` | Обновляют сводку и публикуют нативные inline-комментарии к добавленным строкам в Gitea. Замечания привязаны к SHA. `--inline=false` оставляет только сводку. |
| `describe` | Предлагает описание комментарием. `--update-description` обновляет блок бота, сохраняя текст автора. `--update-title` также заменяет заголовок. |
| `ask`, `ask_line` | Отвечают по PR или по строкам одного diff hunk. У `ask_line` флаг `--side old` выбирает старую сторону. |
| `generate_labels` | Выбирает существующие метки репозитория и добавляет недостающие. Ручные метки сохраняются. |
| `add_docs` | Предлагает Go doc comments и Javadoc в inline-комментариях. |
| `update_changelog` | Готовит предлагаемый Markdown в комментарии с учётом changelog из базы. |
| `similar_issue` | Ищет похожие задачи среди максимум 50 недавно обновлённых задач того же репозитория. |
| `config`, `settings`, `help` | Показывают действующие параметры без секретов или справку. |

Ревью Go проверяет передачу ошибок, отмену контекста, жизненный цикл goroutine и владение ресурсами. Ревью Java учитывает исключения, прерывание потоков, конкурентный доступ и контракты равенства. Модель получает полные текстовые файлы Go и Java с PR head в пределах `--context-bytes`. По умолчанию бюджет составляет 64 КиБ, до 12 запросов и до 16 КиБ на файл. Значение 0 оставляет только diff. Дополнительный флаг `--commit-context` включает до 12 сообщений коммитов.

Перед анализом агент сверяет список изменённых файлов и количества добавленных и удалённых строк с diff. Перед записью он повторно сверяет состояние PR и ревизии. `--expected-head` связывает запуск с SHA события. `--max-diff-bytes` по умолчанию 128 КиБ, максимум 4 МиБ. У модели собственный лимит контекста. `--dry-run` вызывает модель и печатает результат без записи в Gitea.

Инкрементальный режим сравнивает хеши diff отдельных файлов с предыдущей сводкой бота. Замечания по неизменившимся файлам сохраняются, а модель получает только изменившиеся файлы. При смене базы, модели, контекста или правил выполняется полное ревью. Сводка содержит служебные данные для следующего запуска. Для проверки связей между изменившимися и неизменившимися файлами запустите обычный `review`. [Gitea API создания ревью](https://docs.gitea.com/api/operations/repo-create-pull-review/)

### Настройки в репозитории

Агент читает `.pr_agent.toml` с SHA базовой ветки. `--repo-settings=false` отключает этот шаг.

```toml
[config]
response_language = "ru-RU"
publish_output = true

[ignore]
glob = ["**/generated/**", "**/*.gen.go"]
regex = ['(^|/)vendor/']

[pr_reviewer]
extra_instructions = "Проверяй освобождение ресурсов и обработку ошибок."
```

Поддерживаются `response_language`, `publish_output`, `ignore.glob` с `*`, `**` и `?`, `ignore.regex` и `extra_instructions` в секциях `pr_reviewer`, `pr_description`, `pr_questions`, `pr_add_docs`, `pr_update_changelog` и `pr_generate_labels`. Адреса API, ключи, модель и автоматические команды задаёт администратор Jenkins.

## Jenkins и события Gitea

Для второго гейта после локального `gate.sh` используйте `event --opened-only --fail-on-findings`. Этот режим принимает только открытие PR и добавляет до 32 КиБ соседних тестов, прочитанных с SHA головы. Замечания возвращают код 3 после вывода или публикации отчёта. [Механизм и харнес для форка Telegraf](harness/telegraf-fork/README.md)

[Jenkinsfile.example](Jenkinsfile.example) вызывает `/opt/pr-agent-go/run-container.sh` из доверенного Pipeline. Создайте два секрета **Secret text** с указанными ID и укажите настройки ноды и API. Задание принимает `PR_URL` и `EXPECTED_HEAD` или использует `CHANGE_URL`. Инкрементальный режим включён в примере и отключается параметром задания.

Webhook-шлюз может передавать в доверенное задание исходное JSON-тело доставки и заголовки Gitea. Сохраните тело без преобразований в файл или передайте его через stdin. Заголовок `X-Gitea-Signature` передаётся в `GITEA_WEBHOOK_SIGNATURE`, соответствующий секрет задаётся через Jenkins Credentials в `GITEA_WEBHOOK_SECRET`. Имя события из `X-Gitea-Event` передаётся в `GITEA_WEBHOOK_EVENT` или `--event`.

```sh
./run-container.sh event --payload - --review-on-sync < "$GITEA_PAYLOAD_FILE"
```

Следующие сценарии относятся к запуску без `--opened-only`.

- Открытие и повторное открытие PR запускают `GITEA_PR_COMMANDS`. Синхронизация с `--review-on-sync` запускает `GITEA_PUSH_COMMANDS`. Обе переменные принимают команды через запятую и по умолчанию запускают `review`. На синхронизации этот review инкрементальный.
- Команды в новых комментариях работают для явно разрешённых логинов из `GITEA_COMMAND_USERS`. Например, `/review`, `/ask Почему здесь нужен lock?` и `/ask_line src/main/java/Service.java:20 Почему здесь нужен lock?`. `GITEA_REPO=team/repo` ограничивает job одним репозиторием.
- Один job должен публиковать по одному PR последовательно. Пример отключает параллельные сборки в одном задании. Два независимых job могут одновременно создать первые комментарии. Образ, хостовый ретранслятор и Jenkinsfile устанавливаются из доверенного источника.
- Webhook-режим запускается внутри Jenkins. HTTP-приёмник находится на стороне шлюза или плагина Jenkins. [Заголовки и подпись вебхуков Gitea](https://docs.gitea.com/usage/repository/webhooks/) · [Jenkins Credentials и Multibranch](https://www.jenkins.io/doc/book/security/securing-org-folders-and-multibranch-pipelines/)

## Проверка

```sh
GOTOOLCHAIN=local go test -race -count=1 ./...
GOTOOLCHAIN=local go vet ./...
./harness/measure.sh
python3 harness/gitea_smoke.py --gitea /path/to/gitea --agent ./run-container.sh
```

Обычный стенд подменяет HTTP-транспорт. Последняя команда поднимает временный локальный Gitea, создаёт тестовый репозиторий, проверяет ревью Go и Java через настоящий API и удаляет данные при выходе. Python требуется только для этого стенда. Тестовый OpenAI endpoint возвращает заранее подготовленные ответы.

[Карта переноса, границы и замеры](MIGRATION.md) · [Отчёт SAST/OSS и проверка Docker](SECURITY-AUDIT.md)

## Внутренний форк Gitea

[Стенд адаптации к форку](harness/gitea-fork/README.md) воспроизводит HTTP-контракт из обезличенных фикстур. Он подходит для передачи агенту с доступом к внутреннему API и проверяет ревью и публикацию без подключения к форку.
