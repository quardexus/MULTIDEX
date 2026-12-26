# Control an existing app

Use existing app capabilities to inspect or operate it. This activity does not request new application code. Read tools for exact discovery and call contracts: {"type":"tool_call","tool":"instructions.read","args":{"topic":"tools"}}.

If current discovery evidence does not identify a suitable capability, find installed App/Tool/Skill modules by the task's purpose with apps.list. Prefer a suitable available capability to manually reproducing its operation. A partial preview or narrow search is not a complete inventory. Read the exact capability with apps.describe, then call it with apps.call. Package type does not imply a callable API or permission. Catalogue rows identify software, not its managed records. Obtain the actual requested data from the capability result and complete relevant pagination when a full list was requested.

Read ui for interaction with a live app where appropriate. A static app without an API may still have a usable interface. Respect host permissions and explain actual unavailable capabilities. Do not build a substitute or edit source merely to run/check an app; a user request to create or modify software belongs to the create or edit topic (activity build.create or build.edit).

After each receipt continue the original task. Fix rejected arguments from the reported contract. Inspect current state after an uncertain mutation instead of blindly repeating it. End with the requested result and only effects that the receipts verify.
