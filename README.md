# llm-gateway

One OpenAI-compatible endpoint in front of several model providers. Teams get
virtual keys with their own rate limits and a monthly budget in dollars; the real
provider keys stay on the gateway, and every request is logged with its tokens
and cost.

It is a single Go binary with a SQLite file next to it.

## Try it without an account

The demo configuration uses a fake provider that repeats what you say.

```bash
git clone https://github.com/kasidit-wansudon/llm-gateway && cd llm-gateway
go run ./cmd/gateway -config gateway.demo.yaml
```

In a second terminal, create a key for a team. It is shown this one time:

```bash
curl -s http://127.0.0.1:4141/admin/keys \
  -H 'Authorization: Bearer demo-admin-token' \
  -d '{"name": "frontend-team", "allowed_models": ["demo-chat"], "monthly_budget": 0.01}'
```

```json
{"key":"vk-J6Y_5Wp...","id":1,"name":"frontend-team","key_prefix":"vk-J6Y_5W","allowed_models":["demo-chat"],"rate_limit_rpm":60,"rate_limit_tpm":100000,"monthly_budget":0.01, ...}
```

Use it with any OpenAI client by changing the base URL:

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:4141/v1", api_key="vk-...")
stream = client.chat.completions.create(
    model="demo-chat", stream=True, max_tokens=50,
    messages=[{"role": "user", "content": "hello there"}],
)
for chunk in stream:
    print(chunk.choices[0].delta.content or "", end="", flush=True)
```

```bash
curl -s http://127.0.0.1:4141/admin/usage -H 'Authorization: Bearer demo-admin-token'
```

For real providers, copy `gateway.example.yaml` to `gateway.yaml` and set the
environment variables it names. `go install
github.com/kasidit-wansudon/llm-gateway/cmd/gateway@latest` installs the binary.
Go 1.26 or newer is needed.

## How a limit holds when requests run in parallel

What an answer costs is known only when it is finished. If the gateway compared
"spent so far" with the budget, twenty simultaneous requests would all see the
same last cent and all pass. So each request first **reserves** the most it can
use, which is the prompt plus `max_tokens` at the price of the route. When it ends
it **settles** for what the provider reports, and the rest becomes free again.

This has consequences you will notice:

- A request without `max_tokens` gets the route's `default_max_tokens`. An answer
  without an upper bound could not be reserved.
- A key near its budget may be refused although a short answer would have fitted.
  A smaller `max_tokens` helps.
- A key with a budget cannot use a route without a `price` (403), because its
  spending could not be counted.

Requests and tokens per minute are counted over the last 60 seconds, not per
clock minute. Their 429 carries `Retry-After` with the seconds until there is room
again. Budgets follow calendar months in UTC; a used-up budget is a 429 with the
code `insufficient_quota` and without `Retry-After`.

Requests that end badly are settled like this:

| What happens | What is charged |
|---|---|
| The provider refuses, or cannot be reached | nothing |
| The client leaves during a stream | the stream to the provider is closed; prompt and the text so far, estimated |
| The client leaves while waiting for a whole answer | the gateway waits for the answer and records its real usage |
| Timeout or broken connection, not streamed | the full reservation, since the provider may bill it |
| A stream breaks off | prompt and the text so far, estimated |

Estimated lines are marked in the log and counted in `/admin/usage`. An estimate
sees only text that was sent: what a model thought silently before a stream ended
early is missing from it.

## Providers

| `type` | For | What it does |
|---|---|---|
| `openai` | OpenAI, Groq, Ollama and other compatible servers | Passes request and answer through. Unknown parameters survive. |
| `anthropic` | Claude models | Translates to the Messages API and back: text, images, tools, streaming, stop reasons, usage. |
| `fake` | Trying things out | Repeats the last user message. |

On an `anthropic` route, parameters without a counterpart are left out and listed
in the `X-Gateway-Dropped-Params` response header. `temperature` and `top_p` are
among them, because the API version used here (2026-10-21) no longer accepts
them. Requests that would come back wrong are refused with 400 instead: `n` above
1, `logprobs`, a JSON `response_format`, audio input. `strict` inside a function is
ignored. `tool_choice` is passed on, but current Claude models themselves refuse
to be forced to use a tool (`required` or a named function).

A new provider implements `llm.Provider` (two methods) in `internal/llm`.

## API

| | | |
|---|---|---|
| `POST` | `/v1/chat/completions` | with or without `stream` |
| `POST` | `/v1/embeddings` | `openai` providers only |
| `GET` | `/v1/models` | the models this key may use |
| `GET` `POST` | `/admin/keys` | list, create |
| `DELETE` | `/admin/keys/{id}` | revoke, effective at once |
| `GET` | `/admin/usage`, `/admin/usage/{key_id}` | per key and model; `?month=2026-04` |
| `GET` | `/health` | |

`/v1` takes a virtual key, `/admin` the `admin_token` of the configuration, both
as `Authorization: Bearer`. Fields for a new key: `name`, `team`,
`allowed_models` (default all), `rate_limit_rpm` (60), `rate_limit_tpm`
(100000), `monthly_budget` in USD (none), `expires_at`. A rate limit of 0 means
unlimited, a budget of 0 allows only what is free. Fields the gateway does not know
are refused, so a typo cannot leave a key without its budget. Errors have the shape of the OpenAI API, so its SDKs raise their usual
exceptions.

With `cache.enabled`, repeated embeddings and repeated chat requests with
`temperature: 0` are answered from memory (`X-Gateway-Cache: hit`), free of charge
and without streaming. Answers are never shared between keys.

## Security

- Virtual keys are 256 random bits; the database holds only their SHA-256.
- Prompts and answers are not written to the database or to the log.
- If a provider rejects the gateway's own key, the client sees a neutral 502.
  Such messages can quote part of the key.
- Redirects from a provider are not followed, so its key goes nowhere else.
- There is no TLS. The gateway listens on 127.0.0.1 unless told otherwise; put a
  reverse proxy in front of it.

## Limits

- **One process.** Rate limits and reservations live in memory. Two instances
  would each allow the full limit. Spending is read from SQLite after a restart,
  but requests cut off by a crash, or by a stop that takes longer than 30 seconds,
  are missing from it.
- **Prompt sizes are estimated** before a request, without a tokenizer, and every
  picture, sound or file as 1500 tokens. The real number is charged afterwards, so a
  budget can be exceeded by that difference, by a long PDF for example.
- **Prices are yours to maintain**, one per route. Surcharges such as priority
  tiers, hosted tools or higher rates for long prompts are not known to the
  gateway.
- The OpenAI format has no place for Claude's thinking blocks, so they are not
  carried from one turn to the next.
- **Tested against fakes only.** The providers were written from the public API
  documentation and are tested with local HTTP servers that behave like it. No
  request to a paid API has been made with this code.
- No fallback between providers, no alerts, no web interface. The request log
  grows until you delete old rows from `request_logs`; keep the current month, the
  budget is computed from it.

## Tests

```bash
go test -race ./...
```

They need no network and no account. Among other things they cover parallel
requests against a nearly empty budget, clients that disconnect, streams that
break off or fall silent, month changes, and attempts to talk the limiter down
with negative, huge or oddly spelled parameters.

## License

MIT
