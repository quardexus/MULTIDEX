# Updates of Multidex

- Multidex checks https://update.quardexus.com after start and every 6 hours. "Update Available" shows the release notes with Later and Update; progress follows, then Multidex restarts with the same arguments and port. After Later the same version is offered again after the next start. There is no manual check button. macOS and Debian installs update through a signed DMG or .deb.
- A new version moves the saved secrets to the current sealed format once it has proved itself (the update was accepted or its first window opened); the old files stay as a fallback (features/security).
- Over MCP, host__call update.status, update.start and update.cancel need the Maintenance and updates permission.
- Apps update separately and only when the user asks (features/store).
