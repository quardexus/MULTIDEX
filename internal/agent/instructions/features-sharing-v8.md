# Sharing apps between Multidex instances

- Dexus Engine > Sharing: "Allow app sharing" (off by default), the Local catalog URL, the Archive path and Shared apps (a checkbox per app and "Export installed vX (.qbox)").
- Another Multidex enters this instance's address in Remote Store > Load catalog and installs with the same checks as the store. Other computers can connect only when Only localhost is off (features/remote).
- The instance's node key identifies it to paired computers. After Multidex moves to another computer or OS user a new node key is created and paired computers confirm it again (features/security).
- Pairing peers and managing trusted sources or authors have API routes but no screen.
