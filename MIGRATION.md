# Перенос PR-Agent на Go

Целевая среда — Linux-нода Jenkins, Gitea и OpenAI-совместимый API. В Python точка входа CLI формирует команду, загружает настройки и передаёт запрос в `PRAgent.handle_request`. Отдельный сервер принимает события Gitea и вызывает тот же диспетчер. В Go событие поступает в Jenkins, а агент запускается как процесс для одного PR.

## Карта реализации

| Участок Python | Что делает | Реализация Go |
| --- | --- | --- |
| [CLI](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/cli.py), [реестр команд](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/agent/command_registry.py), [PRAgent](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/agent/pr_agent.py) | Выбирают провайдера и команду, применяют настройки, запускают обработчик. У `/improve` и `/improve_code` общий обработчик с review. | [CLI](cmd/pr-agent-go/main.go) принимает URL и параметры, работает с одним провайдером. Сохранены псевдонимы review, describe и ask. |
| [Gitea webhook](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/servers/gitea_app.py) | Обрабатывает подписанные события PR, синхронизацию и slash-команды. | [Обработка доставок](cmd/pr-agent-go/event.go) проверяет HMAC и запускает команды в Jenkins. Комментарии ограничены списком разрешённых авторов. |
| [Провайдер Gitea](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/git_providers/gitea_provider.py) | Получает metadata PR, файлы, diff и контекст, публикует сводки, комментарии к строкам, описание и метки. | [Gitea REST](internal/gitea/client.go) читает список файлов и diff, обновляет сводку и PR, публикует inline review и добавляет метки. Дедупликация привязана к SHA, команде, файлу и строке. |
| [Review](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/commands/pr_reviewer.py) | Формирует отчёт с замечаниями и постобработкой. | [Review](cmd/pr-agent-go/agent.go) проверяет JSON и координаты замечаний. [Контекст и состояние](cmd/pr-agent-go/review_context.go) добавляют файлы Go и Java и позволяют использовать предыдущий результат для неизменившихся файлов. |
| [Describe](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/commands/pr_description.py), [Ask](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/commands/pr_questions.py), [Ask line](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/commands/pr_line_questions.py) | Генерируют заголовок и описание и отвечают на вопросы по изменениям. | Go поддерживает управляемый блок описания, опциональную правку заголовка и вопросы по PR и строкам diff. |
| [Настройки](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/config_loader.py), [фильтры](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/algo/file_filter.py) | Объединяют конфигурации хоста, окружения, команды и репозитория. | [Настройки репозитория](cmd/pr-agent-go/repo_settings.go) читаются с базы PR и дают язык ответа, инструкции для команд, фильтры и управление публикацией. Адреса и секреты остаются в Jenkins. |
| [Метки](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/commands/pr_generate_labels.py), [документация](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/commands/pr_add_docs.py), [changelog](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/commands/pr_update_changelog.py), [схожие задачи](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/commands/pr_similar_issue.py) | Публикуют метки и предложения, ищут похожие задачи в индексах. | Дополнительные команды работают через Gitea и Chat Completions. Схожие задачи выбираются из недавних задач репозитория. Changelog и документация публикуются предложениями. |
| [LiteLLM](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/algo/ai_handlers/litellm_ai_handler.py), [токены](https://github.com/The-PR-Agent/pr-agent/blob/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/algo/token_handler.py), [промпты](https://github.com/The-PR-Agent/pr-agent/tree/c5af43a14fc9830574e37edce3b7a85a31d68555/pr_agent/settings/) | Маршрутизация моделей, fallback, обработка ответов, токены, шаблоны и телеметрия. | [HTTP-клиент OpenAI](internal/openai/client.go) использует одну модель и один Chat Completions запрос на анализ. Контекст ограничивается байтами. |

Перенесены основные сценарии работы с Gitea, включая все пользовательские команды, перечисленные в README. Полная совместимость с конфигурацией Python, внешними векторными индексами, провайдерными fallback и продвинутыми настройками ревью остаётся за границами Go-реализации. Изменения changelog можно применять после просмотра предложенного текста. Webhook-режим принимает доставку из доверенного Jenkins job.

## Стенд и критерии проверки

[Сценарии стенда](cmd/pr-agent-go/harness_test.go) покрывают повторную публикацию, чужой комментарий с совпадающим маркером, постраничное чтение, ошибочный и усечённый diff, смену SHA, изменение описания человеком, частичный ответ модели и неверную привязку замечания. Тесты используют синтетические PR и ответы модели.

Для проверки собранного процесса с настоящим HTTP-транспортом используйте тест с двумя локальными серверами. Он проверяет запросы и запись комментария через loopback.

```sh
GOTOOLCHAIN=local CGO_ENABLED=0 go build -trimpath -ldflags='-s -w'   -o bin/pr-agent-go ./cmd/pr-agent-go
PR_AGENT_GO_BIN="$PWD/bin/pr-agent-go" go test -count=1 -run '^TestBuiltCLIOverHTTP$' -v ./cmd/pr-agent-go
```

Перед переключением производственного Jenkins job следует сравнить `review --dry-run` с результатами текущей реализации на небольшом наборе реальных PR. Замерьте качество замечаний, долю пропущенных PR и накладные расходы отдельно от времени ответа модели. Стенд проверяет контракт и поведение программы с фиксированными ответами модели.

Для проверки контракта с Gitea без развёртывания Jenkins запустите [локальный smoke-тест](harness/gitea_smoke.py). На Gitea 1.26.4 он выполняет ревью Go и Java, проверяет привязку к строкам на сервере, повтор, синхронизацию с инкрементальным ревью, добавление метки, правку описания и заголовка и поиск похожих задач. Ответы модели в этом сценарии фиксированы. Качество подсказок выбранной модели следует проверить на рабочих PR.

## Результаты замера

Замер Go-клиента до выделения репозитория на Linux AMD64, AMD Ryzen 5 4600H, Go 1.27.1 и CPython 3.13.18. Сравнивались статический релизный Go-бинарник и Python-окружение из `uv.lock` с `--no-dev --extra gitea`. Для Python использовалась локальная карта моделей LiteLLM, чтобы запуск справки не зависел от сети.

| Метрика | Go | Python |
| --- | ---: | ---: |
| Объём поставки | 7 258 272 байта (6,92 МиБ) | 320 МиБ в виртуальном окружении, без системного интерпретатора |
| Пиковая RSS при `--help`, медиана трёх запусков | 6 076 КиБ | 205 756 КиБ |
| Время `--help`, медиана | менее 0,01 с | 2,88 с |

В этом замере Go использовал примерно в 34 раза меньше пиковой памяти при старте, а объём поставки сократился примерно в 46 раз. Это замер старта CLI и установки на ноду. In-process сценарий review на моках занял около 0,44 мс и выделил около 91 КиБ на запуск. Полное время анализа PR зависит от diff, сети и выбранной модели.

Для повторения замера установите Python-версию из корня отдельного checkout исходного PR-Agent. Затем запустите скрипт из корня этого Go-репозитория.

```sh
UV_PROJECT_ENVIRONMENT=/tmp/pr-agent-python-runtime uv sync --locked --no-dev --extra gitea
```

```sh
LITELLM_LOCAL_MODEL_COST_MAP=True \
  PR_AGENT_PYTHON_CLI=/tmp/pr-agent-python-runtime/bin/pr-agent ./harness/measure.sh
```
