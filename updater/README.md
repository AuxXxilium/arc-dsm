# Updater

Brings Synology's new PATs into `dsm/` and `files/`. Started by the workflow
"Update Data", or by `./update.sh` (`-dry-run` only shows what would be
done, `-model` and `-version` limit it).

1. The RSS feed and the archive's pages give the PATs of the supported platforms.
2. Every address is asked for its ETag (HEAD) and compared with `index.jsonl`.
   Synology's ETag is made of the file's content, so the same ETag is the same file.
3. Only a PAT that is new, or whose address has another ETag **and** a later date,
   is downloaded. An error, a web page or an older date never counts as swapped.
4. One commit per entry, pushed in groups. A run that was stopped is started again.

Nothing here is ever deleted or overwritten. If Synology swaps a file under the same
address, the `VERSION` in it decides:

- another version: a new entry of that name (`7.4.1-90080-1`); the old one stays for
  the systems that are installed with it.
- the same version, or a name that is taken: no entry. The run's summary lists it
  under "Swapped, please decide" until an entry has the new file's MD5.

`index.jsonl` has one line per address: the MD5, ETag, size and date of the file that
is there. Only the updater reads it. A missing line is made anew, if need be by
downloading that PAT once.

## Modules

`modules/` has DSM's own kernel modules up to the versions of December 2026. New
versions get none: nothing reads them automatically. For arc-modules-source's
`order.py --dsm`, take them out of the PAT, as root:

```
mkdir pat rd hda1
LD_LIBRARY_PATH=extractor extractor/syno_extract_system_patch file.pat pat
(cd rd && xz -dc ../pat/rd.gz | cpio -idm)       # xz reports the signature at the end
(cd hda1 && xz -dc ../pat/hda1.tgz | cpio -idm)  # then usr/lib/modules of rd, hda1 over it
```
