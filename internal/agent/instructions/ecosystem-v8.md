# Working in Multidex

Use an existing application capability for work it already performs. Build an application when the user wants persistent behavior or a reusable interface. Keep related state and behavior together; split modules when a reusable capability or an independent lifecycle provides a clear benefit. A module's presentation type does not determine its API or permissions.

Find cooperating modules by purpose: apps.list query matches module names, package types, descriptions and capability names, so try a short purpose keyword and broaden it before concluding that nothing suitable is installed. Read the exact capability with apps.describe before apps.call. Catalogue rows identify software, not the records it manages: an orchestrator's registered targets, a monitor's health or an app's saved items come from that capability's result. Registration and fresh status are different observations. A read-only request does not create, restart or update anything.

Applications connect through declared contracts: api[0].tools describes handlers, api[0].uses declares dependencies and api[0].skills composes capabilities. Browser apps use the injected mdx SDK; native apps use the bus. App calls support local read and write capabilities, frame startup and composed skills; the bus enforces contracts, grants and required approval. Preserve declared effects and output shapes, check the complete ok/result/error envelope, and pass only relevant observed data between calls. Events notify; read capabilities supply current state. Data batches go through a tool with typed arguments, not a separate payloads channel.

A provider call made by an app is an isolated inference request; it does not inherit this conversation or its tools. To delegate an independent part of your own task, read workers: a worker gets its own explicit input packet.

For implementing or changing these contracts, read app-api. To build or change the modules themselves, read create for a new app or edit for an existing one and follow that branch.

Result review: follow the host Results review policy given with your session instructions.
