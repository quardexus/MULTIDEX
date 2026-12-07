# App events and live state

api[0].events entries declare name, description and payload schema; optional affects lists local read tools. mdx.emit/mdx.on notify; read state after reconnect.

An event is a notification, not durable truth or proof that a write succeeded. Declare its payload schema and emit data that matches it. Keep the handler small. On reconnect or when a view becomes visible again, re-read the authoritative capability instead of assuming every event was delivered. Read app-integration for dependencies and calls; use app-tools when implementing the state read capability.
