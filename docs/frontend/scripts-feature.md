# Scripts: library, provisioning, and scheduled jobs

## Deployment

Run `go run ./cmd/console migrate:run` before starting the updated API and queue
workers. This feature adds migrations `0076` (provisioning snapshots), `0077`
(cron script sources), and `0078` (larger MySQL execution output). The last
migration preserves existing logs and supports the worker's 10 MiB output limit.

Restart both the API and queue workers after deploying the code. Script
execution depends on the worker; opening a browser monitor does not start it.

Scripts are reusable Bash programs. A personal script is visible to its owner;
a team script is visible to members of that team in the active team context.
Only the owner may edit or delete the library entry. Server permissions still
apply when running or scheduling it.

## User workflows

- **Scripts** is the searchable library. Create or edit with the shared shell
  editor, run on one or more ready servers, and inspect execution history.
- **Server → Scripts** runs a library script on that server, creates a library
  script to run, or opens a cron job with the selected script. Scripts created
  here are saved in the library, not a separate server-only collection.
- **Create server → Setup scripts** accepts an ordered sequence of saved or
  inline scripts. These execute after the standard software stack and before
  the server is marked ready. A failure stops provisioning. Retrying on the same
  host skips successful steps; provisioning a replacement VM runs them again.
- **Server → Schedulers** accepts a single command, a saved script, or inline
  Bash. Editing an installed job updates the host's cron configuration.

Provisioning and cron jobs store a copy of the selected content. Editing or
removing the library entry does not change that copy. Cron editing offers an
explicit action to copy the latest library version. Execution jobs also capture
content when queued, so later library edits do not change an already queued run.

## Script API

Authenticated requests use the normal bearer token and active `X-Team-ID`.

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/scripts` | Visible library entries |
| POST | `/api/scripts` | Create a library entry |
| GET | `/api/scripts/:id` | Read an accessible script |
| PUT | `/api/scripts/:id` | Update an owned entry |
| DELETE | `/api/scripts/:id` | Delete an owned entry |
| POST | `/api/scripts/:id/execute` | Queue a run on each selected server |
| GET | `/api/scripts/:id/executions` | Execution history scoped to the active team |
| GET | `/api/script-executions/:id` | An accessible execution and its current output |

Pass `summary=true` to omit transcripts from the history list and `server_id` to filter that list before the 200-run limit. Fetch the selected run by ID to read its output. A `batch_id` query returns all accessible runs in that batch.

Create/update fields:

```json
{
  "name": "Install diagnostic tools",
  "run_as": "root",
  "content": "#!/usr/bin/env bash\napt-get update\napt-get install -y jq",
  "team_id": "TEAM_ID"
}
```

`run_as` is `root` or `local` (the server's configured user). Omit `team_id`
for a personal entry. Do not use the obsolete `user` field for library scripts.

Execute request:

```json
{
  "server_ids": ["SERVER_ID"],
  "run_as": "root"
}
```

The optional `run_as` overrides the library default. The response contains
`batch_id` and an `executions` array. Each execution has `id`, `script_id`,
`server_id`, `status`, `exit_code`, `output`, and timestamps. Status progresses
from `pending` to `running`, then `finished` or `failed`.

The worker starts execution without a browser connection. Closing a dialog or
leaving the page does not cancel the run. Opening multiple monitors never starts
additional runs. An arbitrary failed script is not automatically executed again.

## Observing output

Connect to `/scripts/execute?executionId=ID&token=TOKEN&team_id=TEAM_ID` on the
WebSocket origin. This is an observer, not an execution trigger. It replays the
stored transcript, streams changes, and closes after a terminal status.

```json
{"type":"pending","status":"pending"}
{"type":"started","status":"running"}
{"type":"output","output":"Installing packages...\n"}
{"type":"completed","status":"finished","exit_code":0}
```

Output is inside a typed JSON envelope, so JSON printed by the script remains
ordinary output. Observer errors use `{"type":"error","message":"..."}`;
a disconnected observer does not imply the underlying job failed. The UI polls
the execution endpoint as a fallback and replaces its transcript with the stored
snapshot, avoiding duplicated output after reconnects. Persisted output is
limited to 10 MiB per execution.

## Provisioning API

The create-server request optionally includes up to 20 ordered entries:

```json
{
  "provisioning_scripts": [
    {"script_id":"SCRIPT_ID"},
    {
      "name":"Prepare application directory",
      "run_as":"local",
      "content":"mkdir -p ~/apps"
    }
  ]
}
```

Each entry must select `script_id` or provide inline `content`, not both. Saved
entries inherit their name and default run-as setting. Inline scripts default
to root. Content is resolved and authorised before any server is allocated.
Scripts run in isolated Bash processes with failure propagation. Successful
step identifiers are persisted for provisioning retries.

## Cron API

`POST /api/servers/:serverId/crons` and the corresponding update endpoint use
the existing `user` and `expression` fields. Choose exactly one source:

```json
{"user":"root","expression":"0 3 * * *","command":"/usr/local/bin/cleanup"}
```

```json
{"user":"root","expression":"0 3 * * *","script_id":"SCRIPT_ID"}
```

```json
{"user":"root","expression":"0 3 * * *","script_content":"#!/usr/bin/env bash\necho scheduled"}
```

Responses include `source` (`command`, `saved_script`, or `inline_script`),
`script_id`, `script_name`, and `script_content` as applicable. Script bodies are
installed as managed files on the host, not embedded as multiline crontab
commands. Removing the cron job also removes its managed script file.

An update omitting source fields preserves its saved copy. Selecting a new
`script_id` copies that library version; sending `script_content` switches to an
inline script; sending `command` switches to command mode. A schedule-only edit
does not require the original library entry to still exist.

## Template variables

Library, provisioning, and cron scripts resolve these values for their target
server: `{{server_id}}`, `{{server_name}}`, `{{ip_address}}`,
`{{private_ip_address}}`, `{{username}}`, `{{db_password}}`, `{{server_type}}`.
These are textual replacements, not shell escaping. Quote values appropriately
for the Bash code in which they appear. Avoid printing passwords in output.
