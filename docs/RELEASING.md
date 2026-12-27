# Publishing a version

Until the first step is done, Stowaway works, but copies of it do not look for updates.

Do this before the first release: a copy that was built without the key can never update itself.

## Once

1. **Make the signing key.** The secret half goes into a file outside of this folder. Keep a copy of it offline:
   without it no installed copy can ever be updated again, and whoever steals it can run programs on all of them.

       go run ./tools/release keygen C:\path\outside\stowaway-release.key

   This also fills `internal/update/key.pub`, which belongs into the repository.
2. **Where updates come from** is in `internal/update/feed.txt`: the releases of this repository. Any other place that
   serves files over https would do as well.
3. For the workflow in `.github/workflows/release.yml`: put the content of the secret file into the repository secret
   `STOWAWAY_RELEASE_KEY`.

## Each time

    go run ./tools/release build -version 0.2.0 -key C:\path\outside\stowaway-release.key -notes "What is new."

`dist` then holds `stowaway-setup-<version>-windows-<arch>.exe` to download, the programs that updates load, programs
for Linux and macOS, and `update.json`. Publish all of them together. With the workflow, pushing a tag such as `v0.2.0`
does the same and makes a draft release; installed copies hear of it once you publish that draft. The tag needs a text:
its first line is the title, and what follows after an empty line says what is new.

## Code signing

Windows warns about programs that few people have run yet. A certificate puts a name on them. It does not end the
warnings at once: that takes a reputation, which grows with downloads. Give the command that signs one file, and all
programs and the installer are signed with it:

    go run ./tools/release build -version 0.2.0 -sign "signtool sign /fd sha256 /tr http://timestamp.digicert.com /td sha256 /a"

This is separate from the signature of updates, which always protects them.
