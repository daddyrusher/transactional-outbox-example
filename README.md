# Transactional Outbox на Go

Сервис меняет данные в Postgres и должен сообщить об этом через Kafka. Записать в обе системы атомарно нельзя: при сбое между двумя записями событие потеряется или расскажет о том, чего не было. Этот пример показывает, как паттерн transactional outbox решает задачу, и проверяет каждую заявленную гарантию тестом на сбой.

```mermaid
flowchart LR
    client([Клиент]) -->|HTTP| api
    subgraph order-service
        api[API] --> tx[(orders + outbox<br/>одна транзакция)]
        tx --> relay[Relay]
    end
    relay -->|ключ = order_id| kafka{{Kafka: orders}}
    kafka --> consumer
    subgraph order-processor
        consumer[Consumer] --> db[(inbox + проекция<br/>одна транзакция)]
    end
    consumer -.->|нечитаемое| dlq{{orders.dlq}}
```

## Запуск

Нужен Docker; для тестов ещё Go 1.27.

```bash
make up

curl -X POST localhost:8080/orders -d '{"customer_id":"alice","total_cents":1500}'
curl -X POST localhost:8080/orders/<id>/cancel

docker compose exec postgres psql -U demo -d processor -c 'SELECT * FROM order_view'
```

| Адрес | Что там |
|---|---|
| http://localhost:3000 | Grafana без входа: дашборд «Transactional outbox», трейсы в Explore → Tempo |
| http://localhost:9090/alerts | алерты Prometheus |
| http://localhost:8080, http://localhost:8081 | order-service и order-processor: `/healthz`, `/ready`, `/metrics` |

## Гарантии

| Гарантия | За счёт чего | Тест |
|---|---|---|
| Заказ и событие появляются вместе или не появляются | одна транзакция | `TestOrderIsNotCreatedWhenItsEventCannotBeRecorded` |
| Событие не теряется | отметка о публикации только после подтверждения Kafka | `TestRelayLosesNothingWhileBrokerIsDown`, `TestLosingDatabaseMidPublicationRepeatsTheBatch`, `TestOrdersAcceptedDuringKafkaOutageAreDelivered` |
| События заказа идут по порядку | блокировка строки заказа, один активный relay, ключ `order_id` | `TestOnlyOneOfConcurrentCancellationsSucceeds`, `TestOnlyOneReplicaPublishesAtATime`, `TestTopicKeepsTheOrderOfEachOrdersEvents` |
| Необработанное событие не пропускается | offset фиксируется только после записи в БД | `TestOffsetIsCommittedOnlyAfterTheEventIsApplied` |
| Повторная доставка ничего не меняет | inbox в одной транзакции с эффектом; записи хранятся дольше, чем сообщения в топике | `TestRepeatedEventHasNoFurtherEffect`, `TestRedeliveredTopicChangesNothing`, `TestInboxForgetsOnlyExpiredEvents` |
| Запоздалое событие не откатывает заказ | сравнение `version` | `TestLateEventDoesNotRevertOrder` |

**Чего пример не обещает:** однократной доставки. Событие может прийти повторно, поэтому inbox обязателен для каждого получателя. Порядок между разными заказами не определён. А если relay прервался посреди публикации, старое событие заказа может прийти после нового, поэтому получатель сравнивает `version` ([ADR 0002](docs/adr/0002-single-active-relay.md)).

## Что происходит при сбоях

| Сбой | Поведение |
|---|---|
| Kafka недоступна или зависла | заказы принимаются, события копятся в outbox и уходят после восстановления; `/ready` остаётся 200 |
| Реплика order-service упала, зависла или потеряла БД | публикацию продолжает другая, если зависла, примерно через 15 с; часть последнего батча может уйти повторно |
| order-processor упал | после перезапуска продолжает с последнего зафиксированного offset; если он не успел выйти из группы, Kafka ждёт до 45 с |
| БД order-processor недоступна | событие обрабатывается заново с растущей паузой, offset не двигается; срабатывает алерт `ProcessorStalled` |
| Сообщение невозможно прочитать | уходит в `orders.dlq`, обработка продолжается; слишком большое заменяется ссылкой на исходный offset |
| Событие невозможно опубликовать | публикация останавливается, через 2 минуты срабатывает алерт `OutboxStalled` |

Попробуйте сами: `docker compose stop kafka`, создайте несколько заказов, посмотрите на дашборд и выполните `docker compose start kafka`.

## Устройство

```
cmd/                  две программы
internal/order        заказы и HTTP API
internal/outbox       запись события (Append) и публикация (Relay)
internal/orderevent   контракт события
internal/processor    consumer и проекция
internal/platform     конфигурация, трейсинг, подключения
internal/e2e          сквозные тесты
internal/testkit      Postgres и Kafka для тестов
migrations/           схемы двух независимых баз
deploy/               Postgres, Prometheus, Tempo, Grafana
```

Термины описаны в [GLOSSARY.md](GLOSSARY.md), решения и отвергнутые варианты в [docs/adr](docs/adr).

`make test` поднимает настоящие Postgres и Kafka через testcontainers, `make lint` запускает golangci-lint.

## Прежде чем нести в production

В пример намеренно не вошли аутентификация и TLS, `Idempotency-Key` для `POST /orders` (повтор запроса клиентом создаст второй заказ), разбор `orders.dlq`, schema registry и метрика отставания консьюмера. Миграции применяются при старте программы, а в production их обычно запускают отдельным шагом.

Что настроить под свою нагрузку:

- **Kafka:** `replication-factor=3` и `min.insync.replicas=2`. С одной репликой, как здесь, `acks=all` не защищает от потери брокера.
- **Пул соединений Postgres:** его делят API, relay и метрики. При размере по умолчанию всплеск запросов может задержать публикацию.
- **Autovacuum для `outbox`:** каждая строка вставляется, обновляется и удаляется, поэтому таблица быстро накапливает мёртвые версии.
