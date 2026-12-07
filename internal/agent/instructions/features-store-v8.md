# Remote Store

- Dexus Engine > Remote Store: the store URL (default https://multidex.quardexus.com), "Load catalog", "Save URL" and "Reset". A card shows compatibility with this computer, platforms, runtime, source code and API (facts that are unknown or unchecked are left out) and offers Install, Update or "Add OS support".
- "Add OS support" pulls a release that includes its sources and opens an agent chat that builds it for this system.
- Installs verify the source's signed catalogue, the package digest and the publisher signature. An unknown source asks "Unknown software source" with the Package publisher: "Install once" or "Add source to allowed and install". The store version must be newer than the installed one; older versions are chosen through Dexus Engine > Versions.
- App updates are manual: Remote Store > Update on the app's card. There is no automatic app updater and no per-app update check.
- Another Multidex instance's catalogue loads the same way (features/sharing).
