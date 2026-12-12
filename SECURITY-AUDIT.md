# SAST и изоляция Docker

Проверено 11 декабря 2026 года. Область проверки включает исходники Go, релизный `pr-agent-go`, хостовый `pr-agent-egress` и конфигурацию их контейнерного запуска. Старый Python-сервис и серверы Gitea и LLM работают за пределами этой сборки.

## Результаты

| Проверка | Результат |
| --- | --- |
| SAST, gosec 2.30.0 | 0 нерешённых срабатываний, 0 ошибок загрузки исходников. |
| OSS/SCA, govulncheck 1.8.0, Go 1.27.1 | 14 срабатываний в вызываемых путях стандартной библиотеки по результатам анализа. |
| OSS/SCA, govulncheck 1.8.0, Go 1.27.5 | Известных уязвимостей не найдено при проверке исходников и обоих собранных бинарников по использованному снимку базы. |
| Зависимости Go | Список модулей содержит только сам `pr-agent-go`. Образ из `scratch` содержит статический бинарник. |

Для релизной сборки использован проверенный по SHA-256 Go 1.27.5. Системный Go 1.27.1 сохранён, а сборка образа не принимает версию ниже 1.27.5. Снимок Go Vulnerability Database обновлён `2026-12-10T21:46:02Z`. SHA-256 архива снимка `59ce8431a5d74b38ffc30eccd0d23777ccfd3b09abe5d3041dd453099e584cf3`. [История патчей Go](https://go.dev/doc/devel/release) · [Go Vulnerability Database](https://go.dev/doc/security/vuln/database)

Gosec сохраняет сведения о двух локальных подавлениях G302. Ретранслятор даёт вложенному каталогу сокетов права `0755`, сокетам — `0666`, чтобы к ним мог подключиться непривилегированный UID контейнера. Весь каталог находится внутри временного каталога хоста с режимом `0700`. В контейнер монтируется только вложенный каталог, исключительно для чтения.

## Сетевой режим

[Запуск Docker](run-container.sh) задаёт `--network=none`, `--pull=never` и локальный журнал. Контейнер работает с непривилегированным UID/GID, read-only rootfs, сброшенными capabilities и `no-new-privileges`. Unix-сокет Docker Engine в контейнер не монтируется.

Контейнер открывает два Unix-сокета. Каждый передаёт байты через хостовый ретранслятор к одному заданному хосту и порту. Go-клиент проверяет origin, HTTP Host и префикс пути каждого API, использует явные базовые URL и отклоняет перенаправления. Прокси из окружения и подстановка публичного OpenAI API отключены. При HTTPS сертификат проверяется в контейнере по исходному имени URL. Доверенные CA доступны через read-only mount. Адреса `GITEA_WEB_URL` и URL из Jenkins служат для разбора цели и не выбирают сетевое назначение. [Docker none network](https://docs.docker.com/engine/network/drivers/none/)

Ретранслятор на хосте по умолчанию разрешает только два настроенных имени через системный DNS. Для работы без DNS задайте IP обоих сервисов через `PR_AGENT_GITEA_IP` и `PR_AGENT_LLM_IP`. Маршрутизация и действия самих серверов Gitea и LLM на их стороне не контролируются контейнером.

## Повторение проверок

Используйте локальные бинарники gosec и govulncheck и распакованный снимок Go Vulnerability Database. Следующие команды выполняются из `pr-agent-go`.

```sh
unset GOROOT GOTOOLDIR
export PATH="/opt/go1.27.5/bin:$PATH"
export GOENV=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off GOTELEMETRY=off

CGO_ENABLED=0 gosec -track-suppressions -fmt=json -out /tmp/pr-agent-gosec.json ./...
CGO_ENABLED=0 govulncheck -db file:///path/to/vulndb ./...
govulncheck -db file:///path/to/vulndb -mode=binary bin/pr-agent-go
govulncheck -db file:///path/to/vulndb -mode=binary bin/pr-agent-egress

go test -race -count=1 ./...
go vet ./...
python3 harness/container_egress_smoke.py
python3 harness/gitea_smoke.py --gitea /path/to/gitea --agent ./run-container.sh
```

Первый smoke-тест проверяет TLS по имени базового URL при подключении по закреплённому IP, отклонение неподходящего сертификата и отсутствие запросов к тестовому прокси и цели редиректа. Второй проверяет Go и Java, публикацию inline review и инкрементальный webhook на локальном Gitea 1.26.4 с имитацией LLM. Инструменты анализа и снимок базы нужны только на отдельном этапе проверки и в эксплуатационный образ не входят. [gosec](https://github.com/securego/gosec) · [govulncheck](https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck)
