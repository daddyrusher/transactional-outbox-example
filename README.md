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

Нужны Docker и `jq`; для тестов ещё Go 1.27.

```bash
make up

# тестовый провайдер выдаёт токен любому; client_id становится ID клиента
TOKEN=$(curl -s localhost:8082/default/token -u alice:any \
  -d grant_type=client_credentials -d scope=orders | jq -r .access_token)

curl -X POST localhost:8080/orders -H "Authorization: Bearer $TOKEN" \
  -H "Idempotency-Key: $(uuidgen)" -d '{"total_cents":1500}'
curl localhost:8080/orders/<id> -H "Authorization: Bearer $TOKEN"
curl -X POST localhost:8080/orders/<id>/cancel -H "Authorization: Bearer $TOKEN"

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
| Повтор запроса не создаёт второй заказ | уникальный `Idempotency-Key` клиента в строке заказа | `TestConcurrentRepeatsCreateOneOrder` |
| Клиент видит и отменяет только свои заказы | ID клиента берётся из проверенного JWT | `TestCustomersReachOnlyTheirOwnOrders`, `TestOnlyValidTokensAreAccepted` |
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
internal/auth         проверка JWT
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

## Производительность

Один relay публикует около 30 000 событий в секунду (Apple Silicon, один брокер в Docker, батч 100), поэтому шардирования здесь нет. С репликацией Kafka и сетью между машинами будет меньше. Замерить у себя: `go test -run '^$' -bench Relay -benchtime 50000x ./internal/e2e`.

## Настройка

| Переменная | Значение |
|---|---|
| `DATABASE_URL` | подключение к Postgres. TLS: `sslmode=verify-full&sslrootcert=…`, размер пула: `pool_max_conns=…` |
| `KAFKA_BROKERS` | адреса брокеров через запятую |
| `KAFKA_TLS`, `KAFKA_CA_FILE` | `true` включает TLS; файл CA нужен, если сертификат выдан не публичным центром |
| `KAFKA_USERNAME`, `KAFKA_PASSWORD` | вход по SCRAM-SHA-512, только вместе с TLS |
| `OIDC_ISSUER`, `OIDC_AUDIENCE`, `OIDC_JWKS_URL` | чьи токены принимает order-service |
| `HTTP_ADDR` | адрес HTTP, по умолчанию `:8080` и `:8081` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | куда отправлять трейсы; без неё они не отправляются |

Схему БД обновляет отдельная команда: `order-service migrate`, `order-processor migrate`. Программа не запустится, пока схема старше, чем ей нужно.

## Прежде чем нести в production

- **Kafka:** `replication-factor=3` и `min.insync.replicas=2`. С одной репликой, как в этом стенде, `acks=all` не защищает от потери брокера.
- **Топик `orders`:** сообщения должны жить меньше 14 дней (`InboxRetention`), см. [ADR 0003](docs/adr/0003-inbox-instead-of-kafka-transactions.md).
- **Частоту запросов** по клиентам должен ограничивать gateway. Сервис ограничивает только число одновременных запросов.
- **`orders.dlq`** нужно разбирать вручную, алерт `DeadLetters` сообщает о новых записях.
- **Соединения Postgres:** каждая реплика order-service открывает до `pool_max_conns` + 3 соединений.
