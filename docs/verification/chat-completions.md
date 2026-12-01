# Pi Chat Completions check

In Pi’s `models.json`, point a custom provider at copilotd, not directly at
Copilot. For example:

```json
{
  "providers": {
    "copilotd": {
      "api": "openai-completions",
      "baseUrl": "http://127.0.0.1:8080/openai/v1",
      "apiKey": "$COPILOTD_APIKEY",
      "models": [{ "id": "gemini-fixture", "name": "Gemini fixture" }]
    }
  }
}
```

Set `COPILOTD_APIKEY` in Pi’s environment to the inbound API key. Replace
`gemini-fixture` with an explicit Copilot model ID that supports
`/chat/completions`; the example ID exists only in the fixture. The raw
`GET /models` response lists Copilot’s `supported_endpoints`. The OpenAI
Catalog still selects models that support Responses.

## Ad hoc verification

Pi 1.7.0 used its built-in `read` tool against the copilotd serve lifecycle
with a **local exchange and Copilot fixture**, not a live subscription:

1. Pi sent a streaming Chat request with model `gemini-fixture`. The fixture
   returned a tool call named `read` with ID `call_read` and arguments split
   across two chunks, followed by `finish_reason: "tool_calls"` and `[DONE]`.
2. Pi read `fixture.txt`. Its next Chat request included the assembled tool call
   and a `role: "tool"` message with the matching ID and file value `orchid-307`.
3. Pi received the final text **Verified orchid-307.** and reported `stop`.

In a separate run the fixture closed after a partial text chunk without
`[DONE]`. Pi reported `error`, not `stop`, with the message
`copilotd: upstream stream ended before a terminal event`. The Go tests cover the HTTP route and its stream and Endpoint contracts;
they need neither Pi nor subscription credentials.
