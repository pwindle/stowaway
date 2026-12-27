# Where to store a home backup

What was compared for one home computer with up to 2 TB, on 22 December 2026. Prices are per month, without
VAT, converted at EUR 1 = USD 1.0707. `stowaway providers --size 700GB` gives the current ranking for any
size; this page explains what is not in that list, and why.

## Short version

| You have | Cheapest sensible choice | About |
|---|---|---|
| under 500 GB | Tigris Archive or Backblaze B2, paid by the gigabyte | $2 to $3 |
| 500 to 900 GB | Hetzner Storage Box, 1 TB | $3.43 |
| 1 to 1.9 TB | Infomaniak Swiss Backup 2 TB, or Filen 2 TB | $8 |
| much more | Backblaze Computer Backup ($8.25, one computer, no limit) | $8.25 |

Add a **second copy on a drive at home** (`stowaway copy add E:\stowaway-copy`). It costs nothing if you have
the drive, restores at the speed of the drive, and still helps if the provider closes your account.
A drive at home alone is not enough: fire, theft, and ransomware reach it together with the computer.

## Crypto and decentralised storage

For one home computer only a few come close to the price of ordinary storage, and none of those has a long record.

| Network | Per TB | Usable with Stowaway | Verdict |
|---|---|---|---|
| Sia, run by yourself | about $3 with threefold redundancy, plus fees | yes, through renterd's S3 gateway | You run a synced node and keep a wallet filled with Siacoin. If the contracts lapse because the computer was off or the wallet was empty, **the data is gone**. A backup should not depend on that. |
| Sia Storage (hosted) | $14.99 flat for 5 TB | yes, through the s3d gateway | No wallet and no node, but dearer than the others below 2 TB. The gateway keeps its file list on your computer, which is what you want to protect in the first place. |
| Fil One (Filecoin) | $5.99, minimum $5.99 | yes, plain S3 | The simplest one. Young, and publishes no durability figure, so it is listed but never chosen by itself. |
| Hippius (Bittensor) | $6, no minimum, free downloads | yes, plain S3 | The cheapest one that is easy to use, payable by card. Started in 2025, promises no durability, and does not say what happens to the data when the balance runs out. Listed, but never chosen by itself. At most for a second copy. |
| Storj | $7, minimum $5 | yes, plain S3 | In bankruptcy proceedings since July 2026, with its storage business up for auction. Do not start there now. |
| Filebase, Akave | $15 | yes, plain S3 | Fine, but twice the price. |
| Jackal | about $15 | no | Dearer, and no S3 or rclone access was found. |
| Walrus | about $104 | no | Too expensive. |
| DIG Network (Chia) | about $650 | no | Made for publishing websites: about $1 a year for each piece of at most 128 MB, and every change needs a new one. Still in alpha. |
| Autonomi | paid once, no reliable price found | no | Permanent: old versions can never be deleted, and every change is a new payment. |
| Arweave | about $21,000 once | no | Permanent by design: nothing can be deleted. Not for backups. |

Sources: docs.sia.tech, sia.storage, filone.com/pricing, hippius.com/pricing, docs.hippius.com, storj.dev, docs.dig.net,
github.com/DIG-Network/digs, docs.autonomi.com, docs.wal.app and ardrive.io, and rootdata.com for Jackal, read on the date
above. Prices in coins move: Siacoin lost two thirds of its value within a year.

**Renting out your own spare disk space** (a Storj node, or hosting for Sia) brings a few dollars a month at best for
a few terabytes, needs a computer that never sleeps, and pays little in the first months. It does not
pay for a backup.

## Cloud drives you may already pay for

Google One, OneDrive, Dropbox, pCloud, and Jottacloud can be used through [rclone](https://rclone.org). If you
already have 1 or 2 TB there that you do not use, that is the cheapest storage of all. Otherwise they cost $7
to $11 a month for 2 TB and slow down programs that make many requests. Read their terms on automated use first.

## Your own hardware

An external drive of 5 to 8 TB costs roughly $25 to $35 per terabyte once. About 1 to 2 in 100 drives fail each
year. Kept at a relative's home and reached over SFTP, it replaces a provider, as long as a computer
there is running. Tape and archival discs are not worth it at this size.

## What to watch for

- **Cheap to store, expensive to get back.** Glacier Instant Retrieval stores 700 GB for $3.63 a month, but
  one full restore costs about $69.
- **Fixed sizes.** A full 1 TB box stops backups, so Stowaway counts on 95% of it and warns from 85% on.
- **Old versions take space, too,** and can take more than the files themselves if large ones change daily. Choose
  how much to keep in the setup, or later with `stowaway config set history month` (or `none`, `year`, `long`,
  `forever`). `stowaway import --history` measures it from the records of Backblaze, Duplicati, or File History, if you have
  one of them.
