# Storage plugins

A plugin is any program that stores Stowaway's objects somewhere. Stowaway
starts it and talks to it over stdin and stdout. Everything it receives is
already encrypted: it never sees file contents, file names or encryption keys.

Complete examples:

- `examples/plugins/folder.py` (Python 3.9+, standard library only)
- `examples/plugins/go-template/main.go` (Go)

## Frames

Both directions use the same frame:

| bytes | content |
|---|---|
| 4 | header length `H`, unsigned, big-endian |
| `H` | header: one JSON object, UTF-8 |
| `size` | raw body, present only if the header has a `"size"` field |

The body follows the header directly. There are no separators, newlines or
padding. Limits: `H` is 1 to 1,048,576 (1 MiB); `size` is 0 to 1,073,741,824
(1 GiB).

Rules:

- Write nothing but frames to stdout. Send logs to stderr.
- Use binary mode for stdin and stdout, and flush after each reply.
- Read the whole request, body included, before replying.
- One request is in progress per process. Send exactly the reply frames
  described below, and nothing unprompted.
- Ignore header fields you do not know.
- Exit when stdin reaches end of file.

## Operations

Every reply has `"ok"`. A successful reply has `"ok": true`.

| request header | body | successful reply |
|---|---|---|
| `{"op":"init","protocol":1,"config":{...}}` | | `{"ok":true,"protocol":1,"name":"folder"}` |
| `{"op":"put","key":K,"size":N}` | N bytes | `{"ok":true}` |
| `{"op":"get","key":K,"offset":O,"length":L}` | | `{"ok":true,"size":N,"total":T}` then N bytes |
| `{"op":"stat","key":K}` | | `{"ok":true,"info":{"size":S,"mtime":M}}` |
| `{"op":"list","prefix":P}` | | one or more batches, see below |
| `{"op":"delete","key":K}` | | `{"ok":true}` |
| `{"op":"close"}` | | `{"ok":true}`, then exit |

**init** is always the first request of each process. `config` is the JSON
object from the backend settings, or `{}`. `name` must not be empty. Any
`protocol` other than 1 is rejected. Reply within 30 seconds.

**Keys** use only `a-z 0-9 . _ / -`, are at most 512 bytes, never start or end
with `/`, and have no empty, `.` or `..` segments. Check this anyway before
turning a key into a path.

**get**: `length` -1 means "to the end". `total` is the size of the whole
object. `size` must equal `length`, or `total - offset` when `length` is -1.
If the range does not fit inside the object, reply with the code `range`;
never return fewer bytes. A length of 0, and an offset equal to `total` with
length -1, are valid and give an empty body.

**stat** and **list**: `size` is the object's size in bytes (required). `mtime`
is in Unix seconds, may have a fraction, and may be omitted or 0 if unknown.

**list**: reply with batches and mark only the last one `done`:

```
{"ok":true,"entries":[{"key":"data/00/a","size":10,"mtime":1798000000}]}
{"ok":true,"entries":[{"key":"data/00/b","size":12}],"done":true}
```

Return every object whose key starts with `prefix`, compared as plain text
(`data/0` matches `data/00/a`), and no other keys. An empty result is
`{"ok":true,"entries":[],"done":true}`. Keep batches to about 1000 entries so
the header stays under 1 MiB. If anything goes wrong partway, send an error
reply in place of the next batch.

**delete**: deleting a missing object succeeds.

## Errors

```
{"ok":false,"code":"temporary","error":"service returned 503"}
```

An error reply has no body. The process stays in use.

| code | meaning | what Stowaway does |
|---|---|---|
| `not_exist` | the object is not there (`get`, `stat`) | reports it missing; no retry |
| `range` | the requested range does not fit | fails; no retry |
| `permanent` | retrying cannot help: bad credentials, no bucket, quota full | fails; no retry |
| `temporary` | anything else | retries with backoff |

An unknown code counts as `temporary`. Do not use `not_exist` for "I could not
find out": an unreachable service is `temporary`.

## Worked example

Reading the object `config`, which holds the 5 bytes `hello`.

Request: header of 50 (`0x32`) bytes, no body.

```
00 00 00 32
{"op":"get","key":"config","offset":0,"length":-1}
```

Reply: header of 30 (`0x1e`) bytes, then the 5 body bytes.

```
00 00 00 1e
{"ok":true,"size":5,"total":5}
68 65 6c 6c 6f
```

The line breaks above are for reading only; they are not sent. Do not rely on
the order of fields or on the spacing of the JSON Stowaway sends: parse it.

## The contract

A plugin that breaks these rules can lose backups.

1. **Put is atomic.** A reader sees the old object, no object, or the complete
   new one, even if your program is killed halfway. It can be killed at any
   moment. For files, write a temporary file, flush it to disk, then rename it
   over the target. Do not let temporary files appear in listings.
2. **`ok` means stored.** Reply to `put` only once the service has confirmed
   the whole object.
3. **Listings are complete or fail.** Never skip a folder or page you could not
   read and then send `done`. Stowaway treats unlisted objects as not there.
4. **Reads are exact.** Return exactly the requested bytes or an error.
5. **Processes are interchangeable.** Several run at once and any of them may
   be replaced, so keep state in the storage service, not in memory.
6. Treat `config` as secret: do not log it. Stowaway removes its string values
   of four or more characters from error messages, but that is a safety net.

If a plugin crashes, sends an invalid or wrong-sized frame, or a request is
cancelled, Stowaway kills the process and everything it started (a job object
on Windows, a process group on Unix), returns a retryable error that quotes the
end of stderr, and starts a new process for the next request. A wrong protocol
version is permanent.

## Registering a plugin

Use the storage type `plugin` ("Custom plugin (any program)").

| setting | |
|---|---|
| `command` | required: the executable to run |
| `args` | optional: a JSON array of strings |
| `config` | optional secret: a JSON object, sent only over stdin |
| `processes` | number of processes, 1 to 64, default 4 |

The program is run directly, without a shell. A script therefore needs its
interpreter as the command; Windows batch files are refused. Put no secrets in
`args`, which other programs on the computer can see.

```
command    C:\Python314\python.exe
args       ["C:\\plugins\\folder.py"]
config     {"root": "D:\\backups"}
```

## Testing a plugin

Run Stowaway's conformance suite, `internal/storage/storagetest`, against your
plugin with a test like this one, placed in a new directory inside the module.
Point it at an empty, disposable destination.

```go
package myplugin_test

import (
	"context"
	"testing"

	"stowaway/internal/storage"
	_ "stowaway/internal/storage/pluginstore"
	"stowaway/internal/storage/storagetest"
)

func TestPlugin(t *testing.T) {
	b, err := storage.Open(context.Background(), storage.Config{
		Type: "plugin",
		Params: map[string]string{
			"command": "python",
			"args":    `["C:\\plugins\\mine.py"]`,
		},
		Secrets: map[string]string{"config": `{"root":"C:\\scratch\\empty"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	storagetest.Run(t, b)
}
```

Run it with `go test -timeout 180s -v ./path/to/it/`. The suite covers round
trips, ranges, missing objects, listing, overwriting and concurrency. It cannot
check atomicity or behaviour when your service fails partway through a listing;
review those by hand (kill the process during a large upload, then read the
object).
