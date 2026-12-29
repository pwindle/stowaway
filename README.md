<p align="center"><img src="internal/web/static/favicon.svg" width="96" height="96" alt="The Stowaway logo: a sealed crate"></p>

<h1 align="center">Stowaway</h1>

Computer backup that encrypts everything before it leaves your machine and stores it with
whichever provider you like. By default it suggests the cheapest one for the amount of data you have.

One program, no account with us, no server of ours. It runs on Windows, macOS, and Linux. On Windows it has
a window of its own. On macOS and Linux it opens a window of Chrome, Edge, Brave, Chromium, or Vivaldi without tabs, or
a page in your browser if you have none of them. There is a command line, too.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/overview-dark.png">
  <img src="docs/images/overview-light.png" alt="The overview page: “Yes. Your files were backed up 2 hours ago.”, with the last and next backup, the space used, and the monthly cost">
</picture>

> **Status: new.** It has a large test suite, but it has only been run against local folders and
> test servers so far, never against a real cloud account, and nobody independent has audited it. Keep
> another backup until you have restored from this one yourself.

## What it does

- **Encrypts first.** File names, folders, and contents are encrypted on your computer. The
  provider sees only the number, size, and time of objects. See [docs/SECURITY.md](docs/SECURITY.md).
- **Works with any storage.** S3 and everything compatible (Backblaze B2, Wasabi, Cloudflare R2,
  IDrive e2, Hetzner, AWS, MinIO, ...), SFTP, WebDAV, local drives and network shares, anything
  rclone supports, and your own [plugins](docs/PLUGINS.md).
- **Finds the cheapest.** A built-in price catalog ranks providers for your amount of data,
  including the traps: minimum sizes, minimum storage times, download fees. It tells you later
  if you could pay less, and moves the backup there.
- **Can survive a provider.** Split a backup over several providers, for example 2+1: any two of
  the three can restore everything, for 1.5 times the storage. If one fails, backups go on, and
  it is repaired or replaced from the others.
- **Keeps a second copy.** For example on a USB drive: it catches up whenever the drive is connected, repairs
  itself, and steps in when the cloud cannot be reached.
- **Leaves out what you do not need, and only that.** It shows what takes the space and leaves out games, AI models,
  caches, or build files with one click, with what that saves a month. It recognises them by content wherever they are,
  but keeps what cannot be downloaded again: saved games, models you trained, wallets. Before you decide it shows
  databases, virtual disks in use, and documents that would be lost. It can also take over the folders and
  exclusions of Backblaze, Duplicati, or Windows File History, and work out from their records how much old versions
  would take.
- **Is as simple as you like.** The simple setup has four short steps in plain words, with instructions for getting an
  account at the provider. The full one lets you compare and change everything. You can switch at any time.
- **Uploads little.** Unchanged data is never sent twice, even if files are moved or renamed. The rest
  is compressed.
- **Keeps history.** From only the newest version to everything forever, with the extra storage it takes. Deleted
  backups can be brought back for a week, single ones can be kept for good, and backups that something else deletes at the
  provider are noticed and put back. You can see which files fill the history, and take them out of old backups.
- **Checks itself.** Every week it downloads a random sample and verifies it. It warns you when backups
  stop, when data is damaged, and when most of your files change at once, as ransomware does.
- **Takes its settings along.** Save them to a file and use them on another computer. Passwords, access keys, and the
  passphrase are never in it.
- **Stays out of the way.** On Windows an icon next to the clock shows whether all is well, starts or pauses backups, and
  opens the page. New versions install themselves if you like, and are taken back if they do not start.

## How it looks

The pictures show made-up files.

**Choosing what to leave out**, with what each choice saves a month:

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/leave-out-dark.png">
  <img src="docs/images/leave-out-light.png" alt="The setup after a scan: installed games, AI models, and other groups with their size and monthly cost, and a warning where something may be yours">
</picture>

**Getting files back** from any point in time:

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/files-dark.png">
  <img src="docs/images/files-light.png" alt="The files page: a timeline of backups, and the files of the chosen one to download or restore">
</picture>

## Start

**On Windows**, download `stowaway-setup-<version>-windows-amd64.exe` from the
[releases](https://github.com/pwindle/stowaway/releases) and run it. It installs for you only, without an administrator, adds
Stowaway to the start menu, and opens the window that walks you through the setup. Uninstall it in the Windows settings
under *Apps*; settings and backups stay. To make that file yourself, see [docs/RELEASING.md](docs/RELEASING.md).

**From source**, you need [Go](https://go.dev/dl/) 1.27 or later:

```
go build -o stowaway.exe ./cmd/stowaway
```

(On macOS and Linux, leave out `.exe`.) Then open the web page, which walks you through the setup:

```
./stowaway ui
```

Or do the same in the terminal:

```
./stowaway setup
./stowaway backup
./stowaway autostart on
```

You need an account and access keys from the storage provider you choose. Stowaway never creates or pays
for anything on your behalf.

**Write down the recovery key** that setup shows you. Without it or the passphrase, nobody can
read the backup, including you.

## What it costs

List prices per month on 22 December 2026, without VAT. The estimate assumes that 5% of the data changes each
month and one full restore every two years:

| Provider | 500 GB | 900 GB | 2 TB | Good to know |
|---|---|---|---|---|
| Hetzner Storage Box | $3.43 | $3.43 | $11.67 | fixed sizes, unlimited traffic |
| Infomaniak Swiss Backup | $4.02 | $4.02 | $20.00 | fixed sizes; 2 TB costs $8.00 and holds 1.9 TB |
| Tigris Archive | $2.78 | $5.00 | $11.11 | a full restore costs $30 per TB |
| Backblaze B2 | $3.41 | $6.19 | $13.83 | pay by the gigabyte, no minimum |
| IDrive e2 | $6.00 | $6.00 | $12.00 | 1 TB minimum |
| Filen, through rclone | $3.57 | $8.03 | $8.03 | paid by the year |

For comparison, Backblaze Computer Backup costs $8.25 a month for one computer without a size
limit. **Below about 1 TB, storage of your own is cheaper; with much more than 2 TB, that flat rate wins.** What you
get besides is your own keys, your choice of provider, any number of computers, network drives, and as much
history as you like.

The cost page compares what you pay, here for 434 GB of made-up data:

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/cost-dark.png">
  <img src="docs/images/cost-light.png" alt="The cost page: what the backup costs a month, whether switching would save anything, and the prices of flat-rate services">
</picture>

[docs/STORAGE.md](docs/STORAGE.md) compares the other ways: Sia and other crypto storage, cloud drives, and
your own disks.

Prices change. The catalog says when and where each was checked, and some come from secondary
sources, which are marked. `stowaway providers --catalog <file>`
ranks with a newer file.

## Everyday use

```
stowaway status                          is everything all right?
stowaway find invoice                    search all file names in the latest backup
stowaway restore --to D:\restored Documents
stowaway versions plan.docx              older versions of one file
stowaway space                           what takes the space, and what could be left out
stowaway space --fast                    the same in seconds: reads the file table of an NTFS drive
stowaway space --history                 which files fill the history
stowaway trim --dry-run                  take what you leave out now out of old backups too
stowaway undelete <snapshot>             bring a deleted backup back
stowaway keep <snapshot>                 keep a backup whatever the history setting says
stowaway copy add E:\stowaway-copy       keep a second copy there
stowaway config set history month        how long to keep old versions
stowaway cost                            what you pay, and the cheapest alternative
stowaway move                            copy everything to another provider and switch
stowaway replace <destination>           rebuild one provider of a split backup elsewhere
stowaway check --read-data               download and verify everything
```

Every command explains itself with `-h`.

**What to leave out** is a list of patterns:

| Pattern | Leaves out |
|---|---|
| `*.iso`, `node_modules/` | files or folders with such a name, anywhere |
| `C:\Users\me\Videos\*.mkv` | what matches this path; `**` crosses folders |
| `group:games` | a whole group. `stowaway space` lists them |
| `group:games:D:\Old\Skyrim\` | this folder as a game: its saved games stay in the backup |
| `!C:\Program Files\PostgreSQL\18\data` | nothing: this stays in the backup although a folder around it is left out |

What keeps files in the backup ignores upper and lower case on every system. What leaves files out does so on Windows and
macOS only.

**If this computer is lost:** make a recovery kit now, in the setup or in Settings (`stowaway kit kit.txt`). It is one page
with a QR code that says where the backup is, and never holds your passphrase. Keep it somewhere else, for example in a
password manager. Then, on any computer, install Stowaway, choose *Get my files back*, open the kit, and enter your
passphrase or recovery key. Nothing in the backup is changed, and storage keys that can only read are enough. Without a
kit, enter the storage details yourself. In a terminal:

```sh
stowaway setup --restore-only --kit kit.txt --passphrase env:STOWAWAY_PASSPHRASE
stowaway restore --to recovered /
```

Make a new kit after you move the backup to another provider. The passphrase stays the same.

**A new computer that should also be backed up:** choose *connect to an existing backup* in the setup, with the same
storage credentials and your passphrase or recovery key.

## How it is built

| Folder | |
|---|---|
| `cmd/stowaway` | command line |
| `internal/app` | settings, schedule, jobs, alarms |
| `internal/repo` | the backup engine: chunking, packs, snapshots, restore, prune, check |
| `internal/crypto` | keys and encryption |
| `internal/storage` | the storage types, and `spread`, which splits data over several |
| `internal/migrate` | copying a backup to another place, and keeping second copies whole |
| `internal/backblaze`, `internal/duplicati`, `internal/filehistory` | read the settings and records of other backup programs, in the terms of `internal/backupapp` |
| `internal/pricing` | the price catalog and ranking |
| `internal/server`, `internal/web` | the local web page |

[docs/FORMAT.md](docs/FORMAT.md) describes the stored format in enough detail to write an
independent reader. [docs/HTTP_API.md](docs/HTTP_API.md) describes the local API.

Run the tests with `go test ./...`. They need no network and no accounts. After changing the web page, retake the pictures
above with `node --experimental-websocket internal/web/dev/shots.mjs`, which needs Chrome.

## Known limits

- Permissions beyond the basic ones (Windows ACLs, extended attributes) are not backed up.
- There are no Windows shadow copies: files that a program has locked keep their last readable version, and are
  reported. Files of a running database or virtual machine may be copied in the middle of a change. Export databases
  with their own tool.
- A mirror of exactly two providers (1+1) stops backing up while one of them is down, because it could not
  keep its promise of two copies. 2+1 goes on.
- The programs are not signed with a certificate yet, so Windows may warn about the installer.
- The tray icon and updates that install themselves are for Windows only. Elsewhere you are told about new versions.

## License

[MIT](LICENSE)

The words for suggested passphrases are the [large word list of the EFF](https://www.eff.org/dice) by Joseph Bonneau,
unchanged, under [CC BY](https://www.eff.org/copyright).
