# App-to-app permissions and approvals

- Settings > App-to-app API policy: Open (every call is allowed except tools that require a grant), Declared (default; the caller must be signed and declare the call in its package, and write calls need consent) and Grants (every call needs a saved grant).
- Dexus Engine > Permissions shows pending requests (Allow or Deny), action approvals, saved access and declared permissions. It also opens by itself after an install that requests new access or when a call is blocked.
- A capability marked confirm:true waits for an Action approval that shows the caller, the effect and the arguments. The approval works once, only for those arguments, and expires after 10 minutes; the caller then retries with its plan_id. No agent can approve its own request.
- Apps can use platform capabilities: providers (the AI providers configured in Multidex), cron (an app's own schedules) and mdx (the interface languages).
