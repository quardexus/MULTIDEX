# Multidex features

Use this topic to answer questions about Multidex itself: what it can do, where a feature is and how to use it. It is the map; each area has a short nested topic with exact screens, labels, limits, actions and APIs. Read only the areas the question needs, for example {"type":"tool_call","tool":"instructions.read","args":{"topic":"features/mcp"}}.

## Answering rules

- Answer from this guide and current evidence, not from memory of other products. If neither shows a feature, say that Multidex does not appear to offer it. Never invent screens, settings, launch flags or APIs.
- Installed modules add their own features, and the installed set differs per computer. When a question may concern an app, discover it with apps.list and read its contract with apps.describe.
- Name the screen and the control to use; UI paths use ">". Labels are the English interface; Multidex has 20 interface languages, so the user may see translated labels.
- Separate what the user does in the interface from what you can do with your tools. Only advertised tools are available. The built-in agent has no tools for Multidex settings, updates, sign-in or other conversations; an MCP client may have host controls when the operator enables them. Over MCP a native action is called through development__call or its alias with "__" (apps.list becomes apps__list).
- To act for the user read control (installed apps) or create (a new module when no feature fits).

## Areas

- features/shell: the sidebar (Dashboard, Library, Dexus Engine, Settings), app tabs and split panes, themes, languages, tray and the phone layout.
- features/profile: the optional Quardexus account: sign in, create an account, email and password, sessions.
- features/apps: install, configure, start, stop and remove apps; Library and Dexus Engine; archived versions.
- features/store: the Remote Store: catalogues, installing and updating apps, Add OS support.
- features/sharing: sharing installed apps with other Multidex instances.
- features/devices: Plexus: one agent on all devices of the owner, orders, tasks, moving apps and models of other devices.
- features/permissions: the app-to-app API policy, permission requests and one-time action approvals.
- features/security: where secrets are kept, the What to restore window, secret transfer files and the publisher identity.
- features/building: creating and editing apps with the agent, Development environments and the stack choice card.
- features/agent: the AI panel: chats, history, composer, queue, questions and what the agent's tools can do.
- features/models: AI providers and models, the built-in model and CLI agents.
- features/automation: schedules, subtasks, Smart Memory and context.
- features/mcp: the MCP server for external agents (Settings > MCP port): eight permission groups, tools, resources and prompts.
- features/updates: how Multidex updates itself.
- features/remote: local-network access and the admin token, launch options and diagnostics.

## Not available today

A manual update check, automatic app updates, a beta/nightly channel choice, screens for peer pairing or trusted sources, deleting Smart Memory notes, importing CLI sessions from the AI panel, a --port launch flag, a separate native window per app, MCP access from other computers, and in production builds any feature that depends on the signed-in account.
