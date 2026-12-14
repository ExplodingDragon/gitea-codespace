# Workspace events

`gitea-codespace-event` sends diagnostics from the primary Dev Container to the
Codespace log in Gitea. Use it from container lifecycle commands such as
`onCreateCommand` and `postStartCommand`, editor providers, or a terminal.
The image entrypoint and `initializeCommand` run before the command is installed.

## Send an event

```sh
gitea-codespace-event workspace.notice "Development service is ready"
gitea-codespace-event webide.error "Editor process exited with code 1"
```

The command takes exactly two arguments. Quote the message to preserve spaces
and line breaks. Types contain 1 to 48 ASCII letters, digits, dots, underscores,
or hyphens; messages contain 1 to 16384 bytes of UTF-8 text. Each message line
appears with an `[EVENT] [type]` prefix. One command counts as one event even
when its message spans several lines.

## Delivery and limits

All callers and event types in a Codespace share a limit of five accepted
messages in any one-second interval by default. Administrators can adjust the
[Helm event setting](../charts/gitea-codespace/README.md#configure-event-limits).
The command waits up to five seconds. Invalid input, rate limits, a full log
queue, or an unavailable service result in a nonzero exit status.

Success means the event was queued for delivery. If you need a durable record,
store it separately: pending events can be lost when a service restarts or the
workspace stops. Events neither change the workspace state nor count as user
activity.

Keep credentials out of messages. The platform redacts known instance
credentials, but it may not recognize secrets supplied by applications.
