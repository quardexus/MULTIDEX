# Platform bus through the managed debug port

The debug listener exposes the same stateless handlers as the shell:

- `GET /api/v1/debug/bus/registry` → the current local capability registry.
- `POST /api/v1/debug/bus/call` → an ordinary `appbus.CallRequest` and platform receipt.

For example, a diagnostic client can invoke a read-only capability on a running module:

```json
{"to":"sample-module","tool":"status","args":{}}
```

The normal bus still resolves arguments, authorization, declared side effects, confirmation requirements, execution and output validation. These are aliases, not an agent tool implementation or a separate dispatcher. The existing managed debug identity wrapper rejects a request addressed to another installation. Existing app credentials retain their usual validation; calls without an app credential have the same operator `ui:shell` principal as the existing shell endpoint.

This access supports the orchestrator's existing `/debug/...` proxy when the regular app API/MCP listens only on loopback. It needs no new network binding or MCP-session forwarding. Read-only verification through this path is independent of agent decision-making while using the same real platform bus. An unavailable module or failed receipt is not an empty successful result. Inspect `ok`, `error`, and `result`, and retain operation IDs for mutations; an uncertain response must not be blindly replayed.

UI observations remain [window-scoped debug actions](debug-ui.md). Conversation/step state is available through `/api/v1/debug/agent/sessions`; complete stored step diagnostics use the existing turn text endpoint with `field=step:<id>:reply`, `step:<id>:result`, or `step:<id>:intent`, and Unicode `offset`/`limit` windows. The normal chat does not render these raw diagnostic bodies.
