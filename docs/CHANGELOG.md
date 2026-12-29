# Changelog

All notable changes to kvlite will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

---

## [Unreleased]

### Added
- **Memory limit**, with `--max-memory` or `KVLITE_MAX_MEMORY`. When it is reached,
  kvlite removes keys that haven't been used for a long time, or refuses writes
  with `--eviction-policy noeviction`
- `INFO`, `STATS` and `CONFIG GET` show the memory in use, the limit, and how many
  keys were removed

### Changed
- Access statistics need much less memory: about 100 bytes per key, instead of up to
  4 KB for keys that are used often
- Compaction frees keys that were deleted or replaced while it runs earlier
- Memory is freed after deleting many keys
- Expired keys are found without looking at all others. With a million keys that have
  a TTL, all clients had to wait for a quarter of a second or more, every second
- `DBSIZE`, `INFO`, `STATS` and `HEALTH` no longer take longer the more keys there are
- Commands keep running while many keys expire at the same time

---

## [0.7.0] - 2026-12-29

### Added
- **Redis protocol.** `redis-cli` and Redis client libraries now work with kvlite,
  including pipelining, and keys and values can contain any bytes
- `INCRBY`, `DECRBY`, `DBSIZE`, `TYPE`, `ECHO`, `FLUSHDB`, `FLUSHALL`, `UNLINK`,
  and the commands client libraries send when they connect
- `DEL` and `EXISTS` accept multiple keys, and `PING` a message
- `SET` options: `NX`, `XX`, `IFEQ` and `IFNE` to store a value on a condition,
  `EX`, `PX`, `EXAT`, `PXAT` and `KEEPTTL` for the expiration, and `GET`
- `SETNX`, `GETDEL`, `DELEX` (delete on a condition), `PSETEX`, `PEXPIRE`,
  `EXPIREAT`, `PEXPIREAT` and `PTTL`
- **Password**, with `--password-file` or `KVLITE_PASSWORD`, and `AUTH`
- **TLS**, with `--tls-cert` and `--tls-key`
- `--idle-timeout` closes connections that aren't used
- A warning at startup if other machines can connect without a password
- Go client: `Client.Do` runs any command, and `ErrNotFound`
- Go client: `NewClientWithOptions`, and the options `Password`, `TLS` and `Timeout`
- [SECURITY.md](SECURITY.md)

### Changed
- **The old line protocol is gone**, so clients written for it stop working. The
  server sends no greeting, and all replies have the format Redis uses. For
  example, `GET` of a missing key returns nil instead of an error. Lines of text
  are still accepted as commands, but values with spaces need quotes.
- **The Go client must be upgraded together with the server.** `Do` returns
  replies as Go values and error replies as errors, `MGet` returns a map of the
  keys that exist, and `ErrInvalidArgument` is gone because every argument is now
  valid.
- `INFO` uses the format of Redis, and `STATS`, `ANALYZE` and `HOTKEYS` return
  lists instead of text
- `CONFIG GET` returns names and values, and leaves out unknown parameters
- `SYNC` is now `FSYNC`, because `redis-cli` uses `SYNC` for replication
- `TTL` rounds to the nearest second instead of down
- Commands are limited to 64 MB instead of 4 MB
- **New storage format.** Data from 0.5 and 0.6 is imported on the first start,
  and the old files are kept as a backup. Older versions can't read the new
  files. See [STORAGE.md](STORAGE.md).
- Compaction writes the snapshot in the background. Writes used to be blocked
  until it was finished.
- `MSET` and `DEL` change all keys at the same moment, and after a crash either all
  of the changes are there or none
- `EXPIRE` with a TTL that isn't positive deletes the key instead of failing
- Data files can only be read by the user running the server. Run `chmod 700` on a
  data directory from an older version.
- docker-compose publishes the port only to the same machine
- `EXPIRE` and `PERSIST` log only the new expiration, not the whole value
- A clean shutdown flushes the log to disk
- Only one server can use a data directory at a time
- `HEALTH` reports `degraded` if the log has stopped accepting writes
- Building kvlite requires Go 1.27 or later

### Fixed
- `SCAN` skipping keys and returning others twice
- Go client: idle connections that the server had closed being used again, and
  `IdleTimeout` having no effect
- Lock example letting two processes take the same lock
- `INCR` and `DECR` wrapping around at the largest and smallest number
- Keys and values that aren't valid UTF-8 being corrupted by compaction

---

## [0.6.0] - 2026-12-28

### Added
- Comprehensive test suite for all packages
- Example use cases (caching, sessions, rate limiting, locks, counters)
- Complete documentation (README, QUICKSTART, API Reference, Testing Guide)

### Changed
- `INCR`, `DECR` and `APPEND` keep the key's TTL instead of removing it
- `PERSIST` returns `0` for a key that has no TTL, as documented
- TTLs over 100 years are rejected with `-ERR invalid TTL`
- The Go client returns `ErrInvalidArgument` for line breaks in any argument,
  and for whitespace in keys and `MSet` values
- docker-compose stores data in a named volume

### Fixed
- Server crash on `SCAN` with a negative cursor or a very large `COUNT`
- Server freeze on `KEYS`/`SCAN` patterns with many `*`
- Server failing to restart when a value contained a literal `\n` (common in
  JSON), when a record was over 64 KB, or after a crash mid-write
- Old value reappearing after a restart when its replacement had expired
- `EXPIRE` and `PERSIST` being forgotten on restart
- Shutdown hanging while any client was connected
- A panic in one connection stopping the whole server
- Go client `MGet` returning only the first value, and leaving the rest to be
  returned by later commands
- Analytics memory growing with every key ever requested
- Integration test port validation (allow port 0 for random assignment)
- Test timeout issues with server shutdown
- Example build error (redundant newline)

---

## [0.5.0] - Analytics & Smart Scheduling

### Added
- **AI-Powered Analytics** (`internal/analytics/`)
  - Key access pattern tracking (reads, writes, timestamps)
  - Hot key detection with configurable thresholds
  - Cold key identification for cleanup optimization
  - TTL suggestions based on access patterns
  - Anomaly detection for unusual access behavior
  - Circular buffer for efficient history storage

- **Smart Compaction Scheduling**
  - Load-aware compaction timing
  - Avoids compaction during peak usage
  - Configurable scheduling parameters

- **New Commands**
  - `ANALYZE key` - Get detailed key statistics
  - `HOTKEYS n` - List top N most accessed keys
  - `SUGGEST-TTL key` - Get TTL recommendation
  - `ANOMALIES` - Detect unusual access patterns

- **Configuration**
  - `--enable-analytics` flag to activate analytics
  - Analytics data included in `STATS` output

---

## [0.4.0] - TTL Support

### Added
- **TTL Manager** (`internal/ttl/`)
  - Per-key expiration times
  - Background expiration worker
  - Lazy expiration on access
  - Configurable check intervals
  - Expiration statistics tracking

- **New Commands**
  - `SETEX key seconds value` - Set with expiration
  - `EXPIRE key seconds` - Add TTL to existing key
  - `TTL key` - Get remaining time-to-live
  - `PERSIST key` - Remove TTL from key

- **TTL Persistence**
  - TTL values stored in WAL
  - Survives server restarts
  - Automatic cleanup of expired keys on recovery

### Changed
- Store entries now include optional expiration timestamp
- Engine coordinates TTL manager lifecycle

---

## [0.3.0] - Snapshots & Compaction

### Added
- **Snapshot System** (`internal/snapshot/`)
  - Point-in-time snapshots of entire store
  - JSON-based snapshot format
  - Atomic writes with temp file rename
  - Automatic snapshot on compaction

- **WAL Compaction**
  - Automatic compaction when thresholds exceeded
  - Manual compaction via `COMPACT` command
  - Configurable size and entry limits
  - Background compaction worker

- **New Commands**
  - `COMPACT` - Force WAL compaction
  - `STATS` - Detailed server statistics

- **Recovery Improvements**
  - Load from snapshot first
  - Replay WAL entries after snapshot
  - Faster recovery for large datasets

### Changed
- Recovery now uses snapshot + WAL replay strategy
- Added compaction statistics to server info

---

## [0.2.0] - Persistence Layer

### Added
- **Write-Ahead Log (WAL)** (`internal/wal/`)
  - Append-only log format
  - CRC32 checksums for data integrity
  - Automatic corruption detection
  - Configurable file location

- **Engine Layer** (`internal/engine/`)
  - Coordinates in-memory store and WAL
  - WAL-first writes for durability
  - Automatic crash recovery on startup
  - Replays WAL to restore state

- **New Commands**
  - `SYNC` - Force WAL flush to disk
  - `INFO` - Now includes WAL size

- **Configuration**
  - `--wal-path` flag for WAL directory
  - `--sync-mode` flag for synchronous writes
  - `KVLITE_WAL_PATH` environment variable

### Changed
- API server now uses Engine instead of Store directly
- DELETE and CLEAR commands return errors on failure

### Performance
- SET: ~2µs/op (includes WAL write, async mode)
- GET: ~25ns/op (unchanged, memory-only)
- Recovery: ~10,000 ops/sec

---

## [0.1.0] - Initial Release

### Added
- **Thread-Safe In-Memory Store** (`internal/store/`)
  - `sync.RWMutex` for concurrent access
  - Zero-allocation operations
  - GET, SET, DELETE, CLEAR operations

- **TCP Server** (`pkg/api/`)
  - Text-based protocol (Redis-like)
  - Concurrent client handling
  - Graceful shutdown support
  - Connection limiting

- **Commands**
  - `SET key value` - Store a key-value pair
  - `GET key` - Retrieve a value
  - `DELETE key` - Remove a key
  - `EXISTS key` - Check if key exists
  - `CLEAR` - Remove all keys
  - `KEYS pattern` - List keys matching pattern
  - `INFO` - Server statistics
  - `PING` - Health check
  - `QUIT` - Close connection

- **Configuration** (`internal/config/`)
  - Command-line flags: `--host`, `--port`, `--max-connections`
  - Environment variables support
  - Validation and defaults

- **Build & Deployment**
  - Makefile with common tasks
  - Dockerfile for containerization
  - docker-compose.yml for deployment

- **Testing**
  - Comprehensive unit tests
  - Concurrent access tests
  - Benchmark suite

### Performance
- SET: ~40ns/op (25M ops/sec)
- GET: ~22ns/op (45M ops/sec)
- Concurrent: ~85ns/op (12M ops/sec)
- Zero allocations per operation

---

## Roadmap

### Completed
- [x] Core in-memory store with TCP server
- [x] Persistence with Write-Ahead Log (WAL)
- [x] WAL compaction and snapshots
- [x] TTL (time-to-live) support
- [x] Analytics and smart scheduling
- [x] Comprehensive tests and documentation

- [x] Redis protocol
- [x] Authentication and TLS

### Future
- [ ] Pub/Sub messaging
- [ ] Lua scripting (EVAL)
- [ ] Cluster mode / replication
- [ ] Data structures (lists, sets, hashes)

---

## Contributors
- Jeffery Asamani (@lofoneh)

## License
MIT License - See LICENSE file for details
