# One agent on all devices of the owner (Plexus)

Plexus joins the owner's computers that run Multidex into a contour. Each of them sees the whole picture: devices, who is online, models, planned work, tasks, orders that wait, errors. It keeps working when the network breaks into pieces and puts the pieces together afterwards. It is off by default and belongs to the owner's own devices, not to sharing apps with other people (features/sharing).

## In the interface

- Plexus is being tried out: a device shows it only while the Quardexus account signed in there has the title Wave1 or Super Admin. Sign in on every device before it joins.
- Sidebar > Plexus > "Join this device with my others" turns it on. The port (8017 by default) must be allowed in the firewall of the computer.
- "Create a contour" on one device, then "Invite a device": the invitation works once and for one device. On the other device "Join a contour", paste it, and compare the code on both screens before "Let it in". Rights are chosen there and later in Manage: gives orders, carries out orders, lends its models, confirms dangerous actions, sees the records.
- Only the keeper (the creator until it hands the role over) invites and removes devices.
- "Needs your decision" holds dangerous orders that a person must confirm on another device than the one they came from, and actions that broke off in the middle: "It happened" or "It did not".
- "Applications" of a device copies an app here or sends one there. Tasks, orders, errors and connections have their own lists. "Connections between the devices" is either only the added addresses or everyone with everyone.
- "Models for current tasks" and "Models for background tasks" limit which models may be used: any, this device, own hardware, cloud; "The text must not leave my hardware"; "Never use a paid model".
- Models of the other devices appear in the model picker with the name of the device. API keys never leave their device.
- If a device comes back from an older copy, "Records are missing" explains that it waits for its records from another device.

## What you can do with your tools

While Plexus is on, the app "plexus" is in apps.list. Read its contract with apps.describe, then use apps.call with app "plexus":

- devices: the whole picture. Start with it; never guess names of devices.
- look: runs a read-only tool on another device (apps.list, apps.installed for apps without tools as well, apps.describe, sources.*, apps.call for read capabilities, schedules.list and others). The device must be online.
- act: orders a device to do something. Give each logical step a short stable name in step: the same step is never done twice, even after a broken connection. A device that is away carries the order out when it is back.
- schedules.put through act plans work on that device: it runs there with the model its owner uses, in a conversation kept for the other devices.
- send_app: copies an app, or the successful build of this conversation (build_ref), from one device to another and installs it. To build on another device, plan there with look (projects.plan), stage and build there with act (apps.stage, apps.build with the plan_ref of that device), then bring the build here with send_app: its build_ref and from that device.
- give_task: work that must outlive this device. Write the text so that another agent understands it without this conversation.
- order, recall, task, cancel_task: follow up on earlier orders and tasks. A device that has just started first asks the others what it has already done, so an order given before its start may wait up to 45 seconds.

Read the state of every answer. ok: done. open: the device has not answered; do not order it again, look it up with order. news: nothing was executed because the target changed since you last looked; look again and decide anew. unknown: it may have happened; check the result before repeating. approval: tell the user that a person must confirm it on another device on the Plexus page. repeat: this step was already done, the old answer is attached.
