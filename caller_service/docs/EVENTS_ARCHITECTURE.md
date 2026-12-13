# Контракт бота и голосового сервиса

HTTP POST /parse и подключение к WebSocket /ws требуют `Authorization: Bearer <CALLER_AUTH_TOKEN>`. Сервер принимает подключения без браузерного Origin. Прямого HTTP-запуска звонка нет.

## Предпросмотр

POST /parse принимает JSON с полем `text`. Ответ содержит строки `phone_number`, `organization`, `context`, `display_name`, `address` и флаг `is_hotline`. Явный номер в тексте имеет приоритет. Если его нет, используется поиск организации. Перед подтверждением покажите пользователю найденный номер, филиал и цель. Адрес может отсутствовать и служит подсказкой. Ответ 429 означает исчерпание лимита или недоступность учёта запросов. Повторный разбор может снова списать квоту.

## Одна заявка на WebSocket

После `ws.connected` у клиента есть 10 секунд на запуск. Один идентификатор заявки обозначает одно подтверждение и сохраняется при повторной передаче. Формат `[a-zA-Z0-9_-]{8,80}`, например ULID. Ниже приведён пример формата для внутренней линии.

```json
{"action":"start_call","request_id":"example-confirmation-01","phone_number":"70000000000","text":"Представься голосовым помощником.","interactive":true}
```

Каждое событие содержит `type`, `timestamp` в UTC, после запуска — `call_id`, а при наличии данных — объект `payload`. Событие `call.started` подтверждает резерв заявки. Организация могла ещё не ответить. Преждевременное закрытие WS отменяет вызов. При потере соединения не повторяйте запуск с новым идентификатором автоматически.

| Событие | Данные или смысл |
|---|---|
| ws.connected | Готовность принять одну заявку |
| call.started | phone_number |
| call.connecting, yandex.connecting, yandex.connected, yandex.session_ready | Подготовка голосовой модели |
| asterisk.originate_sent | Отправка запроса на набор |
| asterisk.audiosocket_ready | Абонент ответил и установлено аудиосоединение |
| yandex.speech_started, yandex.speech_stopped | Границы речи абонента |
| yandex.input_transcript | text, распознанная реплика абонента |
| yandex.text_delta, yandex.response_done | Поле text и конец ответа агента. В текущей версии фрагменты собираются внутри сервиса до response.done и передаются боту одной репликой перед yandex.response_done. Озвучивание идёт потоком без ожидания полного текста |
| clarification.request | clarification_id и question, ожидание клиента до 30 секунд |
| clarification.resolved, clarification.timeout | clarification_id, исход уточнения |
| asterisk.hangup | Закрытие телефонного сеанса |
| call.ended | reason из farewell, abonent_hangup, no_answer, audiosocket_timeout, timeout, cancelled |
| call.error | message и source. При отказе до принятия заявки нет call_id |

Ответ на вопрос передают **по этому же соединению**. Запоздалый ответ с прежним идентификатором не применяется к другому вопросу. Для отмены передают `cancel_call`.

```json
{"action":"clarification.response","call_id":"<call_id>","clarification_id":"<clarification_id>","response":"Завтра"}
```

```json
{"action":"cancel_call","call_id":"<call_id>"}
```

Поток завершается одним из событий `call.ended` и `call.error`. Обрыв без события означает неопределённый результат. Для брони бизнес-результат определяет бот по транскрипту. Событие прощания не доказывает согласие абонента.
