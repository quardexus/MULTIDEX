# Sequential app skills

api[0].skills entries need name, description, input/output, side_effects and 1..16 sequential steps: {"id":"read","app":"exact-alias","capability":"get","args":{}}. Cross-module steps need exact api[0].uses. Step args and optional result can use {"$from":"$input.field"} or {"$from":"$steps.read.result.field"}; no expressions/branches. Effects must cover components; mutating components must be idempotent.

Read app-integration for exact dependency declarations, and app-tools to check component input/output schemas and effects. Compose only capabilities verified with apps.describe; do not invent names or assume mutating components are idempotent. Test both the successful result and a component failure.
