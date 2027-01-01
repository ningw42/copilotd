# Usage fixture provenance

Only `*.recorded.*` files are Copilot captures. The [capture metadata](recorded-capture-metadata.json)
records request and response identities, transports and redactions. Usage values
and event boundaries are original. The item-ID Shim active during capture did
not affect retained fields. Keep prompts, output, headers and credentials out
of fixtures.

All `*.synthetic.*` files illustrate parser contracts, not provider behavior.
No Anthropic completion was available during capture. [ADR-0024](../../../../docs/adr/0024-account-by-protocol-report-by-model.md)
retains the use of the official [Messages Create contract](https://platform.claude.com/docs/en/api/messages/create)
and generated examples instead. They do not establish live Copilot compatibility.

Schema references at capture: [OpenAI Go SDK 3.56.0](https://github.com/openai/openai-go/blob/65785ca59ffea26f592920b5aae7bbe302cf30cc/responses/response.go#L23694-L23764)
and [Anthropic Go SDK 1.71.0](https://github.com/anthropics/anthropic-sdk-go/blob/de6914c544629b14a67c0695ce147edae6a291e0/message.go#L12149-L12196).
