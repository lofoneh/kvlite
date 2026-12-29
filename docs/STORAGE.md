# Storage

How kvlite keeps data on disk, how to back it up, and what to do if a file is damaged.

## Files

The data directory (`--wal-path`, default `./data`) contains:

| File | Contents |
|------|----------|
| `kvlite.snap` | All keys at the time of the last compaction |
| `kvlite-0000000001.wal`, ... | Write-ahead log: every change since the snapshot, in numbered segments |
| `kvlite.lock` | Prevents two servers from using the same directory. Safe to ignore. |

On startup, kvlite loads the snapshot and replays the log on top of it.

## Durability

Every write goes to the log before it is applied in memory.

| Mode | Server crashes or is killed | Power failure or OS crash |
|------|-----------------------------|---------------------------|
| Default | Nothing is lost | The most recent writes can be lost |
| `--sync-mode` | Nothing is lost | Nothing is lost, but writes are much slower |

`FSYNC` flushes everything written so far, in either mode. A clean shutdown does too.

## Compaction

Compaction runs when the log reaches `--max-wal-entries` or `--max-wal-size`, or on `COMPACT`:

1. Start a new log segment and note the current entries. Writes pause briefly for this.
2. Write a new snapshot next to the old one, while reads and writes continue.
3. Replace the old snapshot, then delete the older log segments.

If the server stops at any point, the next start has either the old snapshot with all log segments, or the new one.

During a compaction, the disk needs room for both snapshots.

## Backup and restore

Stop the server and copy the whole data directory. To restore, put the copy in place and start the server.

Don't copy only `kvlite.snap`: without the log segments it refers to, the server refuses to start rather than silently lose the changes in them.

## Upgrading from 0.5 or 0.6

The first start imports the old files automatically. It keeps them as `kvlite.wal.imported` and `kvlite.snapshot.imported`; delete them when you no longer need them.

To go back to the old version, stop the server, move `kvlite.snap` and `kvlite-*.wal` to another directory, and remove `.imported` from the old names. Changes made since the upgrade are not in the old files.

If the directory has data from both versions, for example because an old version was started after the import, kvlite refuses to start. Move the files you don't want elsewhere.

Values that weren't valid UTF-8 may already have been damaged by a compaction in the old version. The import can't repair those.

## Damaged files

An incomplete record at the very end of the log is normal after a crash. kvlite removes it and logs a message.

Any other damage stops the server from starting, because skipping it could silently lose data. The error names the file and the position. Restore a backup if you have one. Otherwise, you can keep everything before the damage:

1. Copy the data directory somewhere safe.
2. Truncate the file to the size given in the error message, e.g. `truncate -s 12345 kvlite-0000000007.wal`.
3. Remove any segments with a higher number, since they build on the lost changes.

This doesn't work for `kvlite.snap`, which has to be complete.

## File format

All fixed-size integers are little-endian. Checksums are CRC-32C.

**Frame** (used in both files). The operations in a frame are recovered together or not at all.

| Field | Size |
|-------|------|
| Payload length | 4 bytes |
| Checksum of the payload | 4 bytes |
| Checksum of the 8 bytes above | 4 bytes |
| Payload: one or more operations | up to 512 MB |

**Operation:** a kind byte, then its fields. Strings are a varint length and raw bytes; expiries are varint Unix nanoseconds, 0 for none.

| Kind | Fields |
|------|--------|
| 1 Set | key, value, expiry |
| 2 Delete | key |
| 3 Clear | |
| 4 Expire | key, expiry |

**Log segment:** `KVLWAL`, a zero byte, the format version (3), the segment number (8 bytes), then frames.

**Snapshot:** `KVLSNP`, a zero byte, the format version (3), the first log segment to replay (8 bytes), the number of keys (8 bytes), the creation time in Unix nanoseconds (8 bytes), a checksum of all of that (4 bytes), then frames of Set operations.
