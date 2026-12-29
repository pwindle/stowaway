# Security model

## What Stowaway protects against

**A curious or hacked storage provider.** Everything is encrypted before it leaves your
computer. The provider sees how many objects you store, how large they are, and when they
arrive. It does not see file names, folder structure, contents, or computer names, and it
cannot test whether you have a file it already knows, because content IDs are keyed.

**Quantum computers.** Somebody could copy your backup today and wait for one. It would not help: they break
public key cryptography (RSA, elliptic curves), and a backup uses none. Everything in it is sealed with
XChaCha20-Poly1305 under random 256-bit keys, of which the best known quantum attack leaves the strength of 128 bits. The
connection to the provider also uses a quantum-safe key exchange (ML-KEM) if the provider supports it, for HTTPS
and SFTP. If it does not, the backup stays as safe, as it is sealed before it is sent; only what the
connection itself adds, such as a WebDAV password, could be read later from a recording. A guessable passphrase is
the weak point with or without quantum computers: use the suggested one.

**The fast scan.** To show what takes the space, Stowaway can read the file table (MFT) of an NTFS drive in one go.
Windows allows that to administrators only, because it shows all file names on the drive whatever their
permissions say. So Windows asks you each time, and only then starts a small helper process with administrator rights:

- It opens the drive for reading only, and has no code that writes to a drive.
- It sends names, sizes, dates, and attributes to the Stowaway that asked, through a pipe that other users cannot open, and ends.
  It takes no settings and connects nowhere else.
- Folders that you may not open are left out of the figures, as a backup could not read them.
- The table may be some seconds behind, since Windows writes to it later. So it is used for the figures only. Backups always
  ask Windows for the files, and never run as administrator because of this.
- Anything odd, such as a damaged table, a cloud folder, or a drive with another file system, is measured the normal way.

Allowing it means trusting `stowaway.exe` as an administrator. Keep the file where other programs cannot replace it,
or use the normal scan, which needs no rights at all.

**A provider that alters data.** Every byte is authenticated, and bound to its place, before
it is used. Changed, truncated, or swapped objects cause an error, never wrong files.

**A provider that loses data.** Once a day a backup compares what should be stored with what
is. Lost or damaged objects are uploaded again if the files still exist. A weekly check
downloads a random sample and verifies it. With redundancy, losing a whole provider loses nothing.

**Deleted backups.** Whoever gets into the storage account without the key can delete, but not cover it up: every
deletion by Stowaway leaves an authentic record, so a backup that is gone without one is noticed. It is put back if its
data is still there, or can be brought back from a second copy. Your own mistakes can be undone for 7 days
(`trash_days`): deleted backups, a history setting that was too short, and changes with `stowaway trim`.

**Losing your computer.** The passphrase or the recovery key, plus access to the storage
account, is enough to restore everything on another machine.

## What it does not protect against

- **Losing both the passphrase and the recovery key.** Nobody can reset them.
- **Malware on your computer.** It can read your files directly, as well as this computer's
  key and the storage credentials in the system keychain, and with those it can delete the
  backup. The setting *append only* does not stop it: that only guards against mistakes. What
  does help is at the provider: a versioned bucket with object lock, or credentials that may not
  delete old versions, so that whatever malware deletes can be brought back.
  A second copy on a drive that is usually unplugged helps as well: what disappears from the main backup stays
  there for 30 days more, and longer while an alarm is raised.
  Ransomware that only encrypts your files is noticed: if more than half of them vanish or change in one
  backup, Stowaway raises an alarm and deletes no old backup until you say that it was you.
- **A provider that hides new snapshots** and shows an old, authentic state. You would notice
  that recent backups are missing, but Stowaway cannot prove it.
- **Changes that leave no trace.** A file whose size and times are the same as in the last
  backup is taken to be unchanged. Some programs write that way, for example into databases or disk
  images that stay open. Every file is therefore read again every 30 days (`rehash_days`).
- **Traffic analysis.** Someone watching the provider learns how much you back up and when.
  Uploading a single small file reveals its approximate size.

## Notes

- **Removing a key** (a passphrase, or a stolen laptop's device key) stops it from opening the
  backup from then on. It cannot help if the master key was extracted before. In that case change the
  storage credentials too.
- **Passphrases** are stretched with Argon2id using 256 MiB. A provider can try to guess
  offline, so length matters. The suggested passphrases are eight random
  words of the [EFF word list](https://www.eff.org/dice), about 103 bits of entropy.
- **The local web page** is only reachable from this computer and needs a one-time link that the
  program opens itself. `docs/HTTP_API.md` lists its defences. While the browser starts, the link is on its
  command line, which other users of a Linux computer can see. It expires after 30 seconds there.
- **Notifications** sent to a web address name the kind of problem and this computer, and never
  files, folders, or destinations.
- **Without a system keychain** (for example on a Linux server) the storage credentials and this
  computer's key are in `secrets.json`, readable only by you. The status page says so.
- **Second copies** hold the same encrypted objects as the main backup and open with the same passphrase and
  recovery key. A lost USB drive reveals nothing but sizes and dates.
- **Your own randomness.** Setup in the browser can mix mouse movements and key presses into the keys. They are
  hashed on the page and mixed with the random numbers of the system through HKDF, so they can only add to them.
- **The window on Windows** shows the same page through WebView2, which belongs to Windows. Its files are in the folder
  `window` next to the settings. It only opens `https` addresses of other sites, and those in your browser.
- **Settings files** hold no passphrase, password, or access key. They do name your folders, the storage, and the address
  for notifications, so do not publish them.
- **Recovery kits** hold no passphrase and no recovery key. They say where the backup is, and hold a storage key only if
  you enter one for it. Whoever finds a kit with a key can download the encrypted backup, but not open it. If that key can
  also write, they could delete the backup, so the page tries it and warns. Settings that name a program or a file on
  one computer are never put into a kit, and never taken out of one.
- **Getting files back** (`restore_only`) refuses every write and deletion before it reaches the storage. It adds no key
  for the computer there either; what opens the backup later is kept on that computer.
- **Other backup programs.** The setup page looks whether Backblaze, Duplicati, or File History is here, for which it
  reads what they back up. It takes that over, and reads their logs, databases, or stored versions, only when you ask
  for it. Their files are never changed, nothing of them is sent, and the addresses, accounts, and passwords next to
  these settings are not used.
- **Local cache**: holds the same encrypted objects as the provider. It can be deleted at any time.
- **Not backed up**: Windows access control lists and alternate data streams, macOS extended
  attributes, and Linux ACLs. Files that other programs hold open exclusively are
  kept in their last readable version and reported.

This code has not been audited by an independent party.

## Updates and the installer

An installed copy on Windows replaces itself with new versions. What it accepts:

- A list of versions (`update.json`) that carries two signatures, Ed25519 and ML-DSA-65. Both must be right. The second
  one also holds against quantum computers. The public key is part of the program.
- Files with exactly the size and SHA-256 hash from that list, loaded over https.
- Only versions newer than the one that runs, so nobody can bring back an old fault.

Whoever runs the download server can therefore hold an update back, but not send a false one. Whoever has the secret
signing key can run programs on every computer that updates by itself. It belongs on no server and in no repository.

The request contains no information about you. Turn updates off with `stowaway config set updates off`.

The new program first has to say its version, and then to answer as a running service. If it does not, the previous one
comes back. If the computer dies at the worst moment of the exchange, the launcher repairs it at the next start.

Stowaway is installed for one user, in a folder that this user can write to. That is what lets it update without an
administrator, and it means that a malicious program running as you could replace it, as with most programs installed
this way. Such a program could also read your files directly.
