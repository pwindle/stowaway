# Repository format, version 1

This describes everything Stowaway stores at a provider, in enough detail to
write an independent reader. The code is in `internal/crypto` and `internal/repo`.

## Objects

| Key | Contents | Sealed with |
|---|---|---|
| `config` | repository settings (JSON) | meta key |
| `keys/<id>` | a wrapped copy of the master key (JSON, readable) | see below |
| `data/<xx>/<sha256>` | a pack: many sealed blobs. `<xx>` is the first two hex digits | blob key |
| `index/<id>` | a list of packs and the blobs in them | meta key |
| `trash/<id>` | the same, for packs waiting to be deleted | meta key |
| `snapshots/<id>` | one backup (JSON) | meta key |
| `removed/<id>` | which snapshots were deleted on purpose, and what they were (JSON) | meta key |
| `pins/<snapshot id>` | the snapshot with this ID is kept for good (JSON) | meta key |
| `maps/<id>` | where blobs are, for reading in small parts. Can be missing | meta key |
| `names/m1-<random>`, `names/p1-<half ID>` | the names in the newest snapshot of each computer, for searching. Can be missing | meta key |
| `locks/<id>` | a running operation (JSON) | meta key |
| `locks/init-<id>`, `locks/probe-<id>` | markers of setup and connection tests; ignore them | nothing |

IDs are 16 random bytes in hex. All objects except locks are written once.

What the provider can see: the number, sizes, and times of these objects, and the
KDF settings of the key slots. No names, no dates of files, no computer names.

## Cryptography

- **Master key**: 32 random bytes.
- **Subkeys**: `HKDF-Expand(SHA-256, master, "stowaway/v1/" + purpose, 32)` with the
  purposes `blob-seal`, `meta-seal`, `blob-id`, `chunker`.
- **Sealing**: XChaCha20-Poly1305. A sealed value is `nonce (24) | ciphertext | tag (16)`
  with a random nonce.
- **Associated data** of a blob: `"blob\0" | kind | blob ID`. Of anything else:
  `"meta\0" | purpose | "\0" | name`, where purpose is `config`, `index`, `trash`,
  `snapshot`, `lock`, `map`, `names`, `slot-info`, or `pack-header` (whose name is empty), and name is
  the last part of the object's key.
- **Blob ID**: `HMAC-SHA-256(blob-id key, kind | plaintext)`. Kind is `d` (file data) or
  `t` (directory listing).

### Key slots

A slot holds `version`, `id`, `kind`, `kdf`, `salt`, `wrapped`, and `info`. `wrapped` is
the master key, sealed under a key made from the secret:

| Kind | Secret | Stretched with |
|---|---|---|
| `passphrase` | text, NFKC-normalised UTF-8 | Argon2id; by default 3 passes, 256 MiB, 4 lanes |
| `recovery` | 32 random bytes (22 in the first versions) | HKDF-SHA-256, info `stowaway/v1/slot-wrap` |
| `device` | 32 random bytes | HKDF-SHA-256, info `stowaway/v1/slot-wrap` |

The associated data covers every other field of the slot. `info` is a label, a date, and
a SHA-256 of the rest of the slot, sealed under the meta key. The hash shows that a slot is
damaged to anyone who has opened the repository another way.

A reader must refuse unreasonable Argon2 settings, since they come from the provider before
anything is authenticated. This one allows at most 32 passes and 1 GiB.

A recovery key is written as 56 characters of Crockford's base32 in groups of four:
32 bytes of key, then the first 3 bytes of `SHA-256("stowaway recovery key" | key)`. Old ones have
22 bytes of key, which makes 40 characters.

## Packs

```
sealed blob | sealed blob | ... | sealed header | uint32 header length | "STOWPK01"
```

Integers are big-endian. The pack is named after the SHA-256 of all its bytes, so
anyone can verify it without a key. The header lists, for each blob:
`kind (1) | blob ID (32) | sealed length (4) | plaintext length (4)`.

A blob's plaintext starts with one byte: 0 means the rest is stored as is, 1 means it
is compressed with Zstandard.

A pack holds blobs of one kind. Data packs aim for 32 MiB, packs of listings for 8 MiB.

## Index and trash

```
"SWPL" | version 1 | uint32 packs | pack...
pack: SHA-256 (32) | kind (1) | uint32 size | int64 created | int64 trashed | uint32 blobs | blob...
blob: ID (32) | uint32 sealed length | uint32 plaintext length
```

Times are Unix seconds. Blobs are in pack order, so their offsets are the running sum of
the lengths. `trashed` is 0 in an index. In the trash it is the time the pack was put there;
negative means that the pack is damaged and must not be used for new backups.

A pack in both the index and the trash counts as trashed. A reader must accept both.

The index only saves reading every header. Packs under `data/` that no index mentions are
valid: a reader that misses a blob should read the headers of those packs. An index, trash,
or snapshot object that does not authenticate is reported and left out, so that one damaged
object does not make the rest unreadable. Nothing is deleted while a snapshot is unreadable.

## Maps

A map holds the same as some index objects, arranged so that a reader needs only small parts of it. With one, a phone can
open a folder after reading some 100 KB, where the index of half a million files is about 20 MB.

```
"SWMP" | version 1 | uint32 header length | sealed header | sealed block | sealed block | ...
header:     uint32 n | n index IDs (16) | uint32 n | n blocks: kind (1) | first (16) | uint32 entries
pack block: SHA-256 (32) | uint32 size
blob block: blob ID, first half (16) | uint32 pack | uint32 offset | uint32 sealed length | uint32 plaintext length
```

Blocks follow each other in the order of the header and have at most 2048 entries, so 64 KiB. Kind `p` lists packs and comes first;
`t` and `d` list blobs, sorted by ID. `pack` counts through all pack blocks. The name for the associated data of block `i` is
`<id>.<i>`, counted from 0.

To find a blob, read the start of each map, then the one block of its kind that can hold the ID, then the pack block. If a map is
missing, damaged, or does not list the blob, use the index: maps are only made from it, and nothing is deleted because of them.

After a backup or prune, a map is written for the index objects that no map covers. It takes in smaller ones, so there are only
ever a few. A map that names an index object that is gone is out of date and is deleted.

## Names

To search by name, a device needs all names in a snapshot and nothing else. Each backup keeps those of the newest snapshot of
its computer:

```
names/m1-<random>:   JSON {"host", "snapshot", "time", "tree", "parts": ["p1-...", ...]}
names/p1-<half ID>:  uint32 length | records, compressed like a blob
record:              type (1) | uvarint length | name
```

Type 0 is a folder with its full path, and the records after it are what is in it: 1 file, 2 folder, 3 link, 4 other. Folders are
in the order of a walk from the top. A part ends after 2048 names or more, where a hash of folder and name says so, or after 32768.
It is called after the first half of the blob ID (kind `n`) of its records. So a backup in which few names changed writes one
or two new parts, and a device reads only those.

A list is only valid for a snapshot with the same `tree`. If there is none, or a part is missing or damaged, read the listings
instead. Sizes and dates are only in the listings.

## Chunking

FastCDC with a gear table derived from the `chunker` subkey: entry `i` is the first
8 bytes of `SHA-256(subkey | uint64 i)`. Chunks are 512 KiB to 8 MiB, 2 MiB on average.

## Snapshots and listings

A snapshot names the blob ID of its root listing. A listing is a JSON object with `nodes`
(sorted by name) or, above 4 MiB, `parts`: the IDs of chunks that together form the JSON.
The fields of a node are documented in `internal/repo/tree.go`.

Paths start at `/`. `C:\Users\me` becomes `/C/Users/me`, `\\nas\files` becomes `/UNC/nas/files`.

The `excludes` of a snapshot are the patterns the user chose. `group:games` and the like stand for the lists in
`internal/repo/groups.go`; they are kept for information and are not needed to read anything.

`pinned` in a snapshot object means nothing: only an object under `pins/` counts, because snapshot objects never change.

### Deleted snapshots

Before snapshots are deleted, a record under `removed/` is written:

```json
{"time": "..", "host": "..", "snapshots": [the deleted snapshots], "replaced": {"<old id>": "<new id>"}, "old": {"<id>": "<time>"}}
```

It has two uses. Within the grace period the snapshots can be brought back from it, and prune keeps their data
until then. And it proves that they were deleted on purpose: a snapshot that a computer knew and that is gone
*without* a record was deleted by something that does not have the key. It is put back, and the user is told.

`replaced` is set if old snapshots were rewritten without some files. After 35 days records are merged into one that
only has `old`: the IDs and when they were deleted. Those are forgotten after 3 years.

## Order of operations

- **Backup** writes packs, then the index that lists them, then the snapshot, then maps and names.
- **Delete snapshots** writes the record under `removed/`, then deletes the snapshots. Bringing one back writes the pin,
  then the snapshot, then takes it out of the record.
- **Rewrite snapshots** (`trim`) writes the new listings and their index, compares every new snapshot with its original
  (only files that match may be missing), writes the new snapshots, and only then deletes the old ones as above.
- **Prune** copies what is still needed out of wasteful packs, writes a new index, writes the
  trash record, and removes the old index objects. A later prune deletes packs whose grace
  period has passed, after checking again that no snapshot needs them. If one does, the
  pack goes back into the index.

An interruption at any point leaves a repository in which every snapshot is complete.
The tests stop both operations after every single write to verify this.

## Second copies

A copy holds the same objects under the same names as the main backup, so it is a repository by itself. It is
filled in the order packs, index, snapshots, keys, and `config` last. During a backup new packs are written to both
places; everything else follows afterwards. If the main backup is spread over several providers, the copy still
holds whole objects. Objects that the main backup no longer has are removed from the copy after 30 days, and only
if a check of the main backup finds nothing missing.

## Several providers

With redundancy, `internal/storage/spread` wraps each object before it is stored: `data/` and
`index/` are split with Reed-Solomon coding, everything else is copied in full. The byte
layout is described at the top of `spread.go`.
