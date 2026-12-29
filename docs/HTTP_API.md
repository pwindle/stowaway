# Local HTTP API

`stowaway serve` listens on 127.0.0.1 only and serves the web UI and this API.
JSON types are the Go structs in `internal/app/types.go`, `internal/repo/types.go`,
`internal/pricing` and `internal/storage/registry.go`; their json tags are the contract.

## Security

The API can read every file in the backup, so the browser is treated as hostile:

- Every request needs a `Host` header of `127.0.0.1:<port>` or `localhost:<port>` (stops DNS rebinding).
- Every `/api/` request needs the session, which has two halves: the cookie `stowaway_session`
  (HttpOnly, SameSite=Strict) and the header `X-Stowaway-Key`. Browsers send cookies to every port
  of 127.0.0.1, so a server of another user on this computer could collect the cookie; it cannot
  collect the key. Opening `/?token=<token>` sets the cookie and redirects to `/#key=<key>`. The
  page moves the key to `localStorage` (which belongs to one port) and removes it from the address.
  Both halves belong together: a key only works with the cookie it was issued with.
  The token is random, single-use, and printed or opened by the CLI. Requests may use
  `Authorization: Bearer <api token>` instead of the session, where the API token is the content of
  `<home>/api-token` (mode 0600).
- Browser downloads cannot send headers. For them the page first asks `POST /api/downloads` for a
  ticketed URL. A ticket replaces only the key (the cookie is still needed), only for GET requests
  to exactly that path and query, for 10 minutes. The event stream is read with `fetch`, not
  `EventSource`, so it needs no ticket.
- Every non-GET request also needs the header `X-Stowaway: 1` and `Content-Type: application/json`,
  and if an `Origin` header is present it must match (stops CSRF).
- Responses carry a strict Content-Security-Policy (`default-src 'self'`, no inline script),
  `X-Frame-Options: DENY`, `Cache-Control: no-store` for the API, `Referrer-Policy: no-referrer`.
- Downloads are always sent as attachments with `X-Content-Type-Options: nosniff`.
- If the browser sends `Sec-Fetch-Site`, `/api/` requests and the login need `same-origin` or `none`
  (other local ports count as "same site" for cookies).
- Request bodies are limited to 1 MB (413). Unknown JSON fields are rejected, and every route that
  lists a body needs one (`{}` for the defaults).
- After 10 failed logins (or bad API tokens) within a minute, further wrong attempts get 429. The
  right API token always works, so another program on this computer cannot lock out the CLI.

While it runs, the service keeps `{"port": .., "pid": ..}` in `<home>/server.json`, with `"host"` if it is not 127.0.0.1.

Errors: status 4xx/5xx with `{"error": "sentence for people", "code": "busy|not_configured|bad_request|not_found|unauthorized|locked|host_key|internal"}`.
For `host_key` there is also `"fingerprint": "SHA256:..."` and `"host"`, so that the UI can ask the user to confirm it and send it back as the `host_key` param.

## Routes

| Method and path | Body or query | Response |
|---|---|---|
| POST /api/login-link | API token only, not the session | `{"url": ".."}`, a fresh login URL, valid 2 minutes; for the CLI. With `?browser=1` (the link is passed to a browser at once) it is valid 30 s on Linux, where other users can read command lines |
| GET /api/status | | app.Status; `problem_codes` runs parallel to `problems`, with one `destination_down` per member that is down, in the order of `members` |
| GET /api/events | | Server-Sent Events; `event:` is Event.Type, `data:` is Event.Data |
| GET /api/config | | app.Config (never contains secrets) |
| PUT /api/config | app.Config | app.Config |
| GET /api/storage-types | | []storage.Type |
| GET /api/suggest | | `{"sources": [..], "passphrase": "..", "default_excludes": [..], "exclude_groups": [repo.ExcludeGroup], "home": "..", "history": [app.HistoryChoice], "default_history": "long", "backup_apps": [{"id":"backblaze","name":"Backblaze","logs":true}]}` (`home`: the user's home folder; `backup_apps`: other backup programs here that Stowaway can read, with the IDs `backblaze`, `file-history` and `duplicati`; `logs`: there are records that show how often files change; `hint`: what to do so that there are) |
| GET /api/fs?path= | | `{"path": "..", "parent": "..", "entries": [{"name","path","dir","size"}]}`; an empty path lists drives or `/`. For the folder picker |
| POST /api/recommend | app.RecommendRequest | app.Recommendation |
| POST /api/scan | `{"sources":[..],"excludes":[..]}` | app.ScanResult (can take a while; ends when the client disconnects) |
| POST /api/usage | `{"sources":[..],"excludes":[..],"fast":bool}` | app.Usage: what takes the space, by exclude group and by folder. Groups are measured even if the excludes name them; `bytes` is what a backup would hold. `suggestions` are things that belong to a group by their content; add their `pattern` to the excludes to leave them out. `personal_files` of both may be the user's own, with `why`: `database`, `disk`, `work`, `changed`. `saving_usd` is per month, by group ID and by pattern. Can take a minute. With `fast` it reads the file tables of the NTFS drives instead, for which Windows asks the user; `fast` in the answer says whether that was done, `fast_error` why not. Later requests without `fast` use the same tables for 10 minutes; `"fast":false` goes back to the normal scan |
| GET /api/backup-apps/{id} | | backupapp.Settings: the folders and exclusions of that app, `own` being those that the user added; 404 if there is none |
| GET /api/backup-apps/{id}/progress | | `{"done":n,"total":n}`: how many bytes of the records the request below has read; the total is 0 while it is not known, and both are if none runs |
| POST /api/backup-apps/{id}/history | `{"sources":[..],"excludes":[..]}` (no sources: all that the app has) | backupapp.History, from the records of the app: `old_versions` has the bytes that old versions would take at most, one number per entry of `history` in `/api/suggest`. Can take a minute |
| POST /api/test-destination | app.DestinationInput, and `"read_only": true` to write nothing there | `{"ok": true, "exists": false}` |
| POST /api/kit | `{"secrets": {"<destination>": {..}}}`: sign-in details to include, best ones that can only read. They are tried out first. May be empty | app.Kit: the recovery kit |
| POST /api/kit/read | `{"text": ".."}`, the code of a kit or the whole file | app.KitContents. Nothing is contacted |
| POST /api/passphrase | `{"entropy":".."}` | `{"passphrase":".."}`: another suggestion. `entropy`, anything hard to guess, is mixed into the random numbers of the system; it may be missing |
| GET /api/settings-file | | app.SettingsFile: the settings of this computer to keep or take elsewhere, without secrets |
| POST /api/settings-file | app.SettingsFile | `{"settings": app.Config, "missing": [..]}`: checked, but nothing is changed. `missing` are folders that this computer does not have |
| POST /api/setup | app.SetupRequest (`entropy` is mixed into the new keys; `restore_only` with `existing` writes nothing to the storage) | app.SetupResult |
| PUT /api/destinations/{name}/secrets | `{"secrets": {..}}` | `{"ok": true}` |
| GET /api/cost | | app.CostReport |
| GET /api/jobs | | []app.Job |
| GET /api/jobs/{id} | | app.Job |
| POST /api/jobs/{id}/cancel | | `{"ok": true}` |
| POST /api/backup | `{"force": false}` | app.Job |
| POST /api/restore | repo.RestoreOptions subset: `{"snapshot_id","paths":[..],"target","overwrite","dry_run"}`, and `"from"`: the name of a copy to read from | app.Job |
| POST /api/check | `{"read_data": true, "sample_mb": 256}` (0 = everything) | app.Job |
| POST /api/prune | `{"dry_run": false}` | app.Job |
| POST /api/heal | `{"verify": false}` | app.Job |
| POST /api/move | `{"destinations": [app.DestinationInput], "redundancy": {..}}` | app.Job |
| POST /api/replace | `{"name": "<destination>", "with": app.DestinationInput}` | app.Job; only for redundant sets |
| POST /api/copies | app.DestinationInput | `{"ok": true}`: a complete second backup is kept there from now on |
| DELETE /api/copies/{name} | | `{"ok": true}`; forgets the copy, deletes nothing there |
| POST /api/copies/sync | `{"name": "", "verify": false}` | app.Job; `""`: all copies. `verify` reads everything there and replaces what is damaged |
| POST /api/copies/adopt | `{"name": ".."}` | app.Job; brings backups that vanished from the main backup back from this copy. For the problem `copy_has_more` |
| POST /api/copies/let-go | `{"name": ".."}` | `{"ok": true}`; gives up on them instead |
| POST /api/vanished/dismiss | | `{"ok": true}`; for the problem `backups_vanished` |
| POST /api/retention/preview | repo.Policy | app.RetentionPreview: how many backups the policy would delete now |
| GET /api/history/usage | | repo.HistoryUsage: which files fill the history. Can take a minute |
| POST /api/history/strip/preview | `{"excludes":[..]}` | app.StripPreview: what taking these out of the old backups would free |
| POST /api/history/strip | `{"excludes":[..]}` | app.Job; refused if `append_only` is set or an alarm is raised |
| POST /api/alarm/dismiss | | `{"ok": true}`; for the problem `suspicious_change` |
| POST /api/notify/test | app.Notify | `{"ok": true}` once the message was sent |
| POST /api/downloads | `{"path": "/api/snapshots/{id}/file?path=.."}` (or `/zip?..`) | `{"url": ".."}`, the same with a ticket |
| POST /api/pause | `{"paused": true}` | `{"ok": true}` |
| GET /api/autostart, PUT /api/autostart | `{"enabled": true}` | `{"enabled": true}` |
| GET /api/update | | server.UpdateStatus: `version`, `available` (a newer one), `can_install`, `busy` (`waiting`, `downloading`, `installing`), `waiting` (why it has not installed itself yet: the `page` is open, a `job` is running, or it is put off until `later`), `failed` (a version that was taken back). `source` is false if this copy was built without a place to get updates from |
| POST /api/update/check | | server.UpdateStatus after looking now |
| POST /api/update/install | | server.UpdateStatus; the service ends and starts again as the new version, and opens a new page |
| POST /api/quit | API token only, not the session | `{"ok": true}`; ends the service. Running jobs are cancelled |
| GET /api/snapshots | | []repo.Snapshot, newest first |
| DELETE /api/snapshots/{id} | full ID; 403 if `append_only` is set | `{"ok": true}` |
| GET /api/snapshots/removed | | []repo.Removed: deleted snapshots that can still be brought back |
| POST /api/snapshots/restore | `{"ids": [..]}` (full IDs) | `{"ok": true}`; brings them back and pins them |
| POST /api/snapshots/{id}/pin | `{"on": true}` | `{"ok": true}`; keeps a snapshot whatever the policy says |
| GET /api/snapshots/{id}/ls?path=/ | | []repo.Entry |
| GET /api/snapshots/{id}/search?q= | | []repo.Entry, the best matches first, at most 1000 |
| GET /api/snapshots/{id}/file?path= | supports Range | the file, as an attachment |
| GET /api/snapshots/{id}/zip?path=&path= | | a zip of the selected paths, streamed |
| GET /api/snapshots/{id}/diff?with={older id} | | []repo.DiffEntry |
| GET /api/versions?path= | | []repo.FileVersion |
| GET /api/keys | | []repo.KeyInfo |
| POST /api/keys | `{"kind":"passphrase","label","passphrase"}` or `{"kind":"recovery"}` | `{"key": repo.KeyInfo, "recovery_key": ".."}` |
| DELETE /api/keys/{id} | 400 for the key this computer uses | `{"ok": true}` |
