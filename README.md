# kvlite

[![CI](https://github.com/lofoneh/kvlite/actions/workflows/ci.yml/badge.svg)](https://github.com/lofoneh/kvlite/actions/workflows/ci.yml)
[![Go Version](https://img.shields.io/badge/go-1.27+-00ADD8?logo=go)](https://go.dev/)
[![License](https://img.shields.io/badge/license-MIT-green)](LICENSE)
[![PRs Welcome](https://img.shields.io/badge/PRs-welcome-brightgreen.svg)](CONTRIBUTING.md)

A fast, lightweight in-memory key-value store written in Go with persistence, TTL support, and access-pattern analytics.

## Features

- **Performance**: about 50 ns per in-process GET; about 100k GETs a second over TCP on one connection, or 900k with pipelining (see [Benchmarks](#benchmarks))
- **Persistence**: Write-Ahead Log (WAL) with crash recovery
- **TTL Support**: Per-key expiration with lazy and background cleanup
- **Snapshots**: Point-in-time snapshots for efficient compaction
- **Analytics**: Track access patterns, detect hot keys, suggest TTLs
- **Redis Protocol**: Works with `redis-cli` and Redis client libraries
- **Atomic Operations**: Compare-and-set, compare-and-delete, and all-or-nothing changes to many keys
- **Security**: Password and TLS
- **Zero Dependencies**: Pure Go standard library

## Quick Start

```bash
# Build
make build

# Run server
./bin/kvlite

# Connect with redis-cli, or any Redis client library
redis-cli -p 6380
```

```
127.0.0.1:6380> SET greeting "Hello, World!"
OK
127.0.0.1:6380> GET greeting
"Hello, World!"
```

Tested with go-redis, redis-py, node-redis, ioredis and Jedis. kvlite stores
strings only, and doesn't have transactions, pub/sub or scripts. The
[API Reference](docs/API_REFERENCE.md) lists all commands.

## Installation

### From Source

```bash
git clone https://github.com/lofoneh/kvlite.git
cd kvlite
make build
```

### Docker

```bash
docker build -t kvlite .
docker run -p 127.0.0.1:6380:6380 -v kvlite-data:/app/data kvlite
```

The named volume keeps your data when the container is removed. Before you let other
machines connect, set a password. See [Security](docs/SECURITY.md).

## Commands

### Basic Operations

| Command | Description | Example |
|---------|-------------|---------|
| `SET key value` | Store a value | `SET name Alice` |
| `SET key value NX EX seconds` | Store a value that expires, if there is none | `SET lock me NX EX 30` |
| `SET key value IFEQ old` | Store a value if the current one is `old` | `SET name Bob IFEQ Alice` |
| `GET key` | Retrieve a value | `GET name` |
| `DEL key ...` | Delete keys | `DEL name` |
| `DELEX key IFEQ value` | Delete a key if it has this value | `DELEX lock IFEQ me` |
| `GETDEL key` | Retrieve a value and delete it | `GETDEL token` |
| `EXISTS key` | Check if key exists | `EXISTS name` |
| `KEYS pattern` | List keys matching pattern | `KEYS user:*` |
| `SCAN cursor` | List keys in small steps | `SCAN 0 MATCH user:*` |

### TTL Operations

| Command | Description | Example |
|---------|-------------|---------|
| `SETEX key seconds value` | Set with expiration | `SETEX session 3600 data` |
| `EXPIRE key seconds` | Set TTL on existing key | `EXPIRE name 60` |
| `EXPIREAT key time` | Expire at a Unix time | `EXPIREAT name 1798761600` |
| `TTL key` | Get remaining TTL | `TTL session` |
| `PERSIST key` | Remove TTL | `PERSIST session` |

`PSETEX`, `PEXPIRE`, `PEXPIREAT` and `PTTL` do the same in milliseconds.

### Batch Operations

| Command | Description | Example |
|---------|-------------|---------|
| `MSET k1 v1 k2 v2` | Set multiple keys | `MSET a 1 b 2 c 3` |
| `MGET k1 k2 k3` | Get multiple keys | `MGET a b c` |

### Counter Operations

| Command | Description | Example |
|---------|-------------|---------|
| `INCR key` | Increment by 1 | `INCR counter` |
| `DECR key` | Decrement by 1 | `DECR counter` |
| `INCRBY key n` | Increment by n | `INCRBY counter 10` |
| `DECRBY key n` | Decrement by n | `DECRBY counter 10` |

### String Operations

| Command | Description | Example |
|---------|-------------|---------|
| `APPEND key value` | Append to string | `APPEND msg " world"` |
| `STRLEN key` | Get string length | `STRLEN msg` |

### Server Operations

| Command | Description |
|---------|-------------|
| `PING` | Health check (returns PONG) |
| `INFO` | Server information |
| `DBSIZE` | Number of keys |
| `STATS` | Detailed statistics |
| `HEALTH` | Health check (JSON) |
| `FSYNC` | Force WAL flush |
| `COMPACT` | Force compaction |
| `FLUSHALL` | Delete all keys |
| `QUIT` | Close connection |

### Analytics Operations

| Command | Description | Example |
|---------|-------------|---------|
| `ANALYZE key` | Get key statistics | `ANALYZE popular_key` |
| `HOTKEYS n` | Get top N hot keys | `HOTKEYS 10` |
| `SUGGEST-TTL key` | Get TTL suggestion | `SUGGEST-TTL cache_key` |
| `ANOMALIES` | Detect unusual patterns | `ANOMALIES` |

## Configuration

### Command Line Flags

```bash
./bin/kvlite \
  --host 0.0.0.0 \
  --port 6380 \
  --max-connections 1000 \
  --idle-timeout 5m \
  --max-memory 512mb \
  --eviction-policy allkeys-lru \
  --password-file ./password \
  --tls-cert ./cert.pem --tls-key ./key.pem \
  --wal-path ./data \
  --sync-mode \
  --enable-analytics
```

### Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `KVLITE_HOST` | Bind address | `localhost` |
| `KVLITE_PORT` | Listen port | `6380` |
| `KVLITE_MAX_CONNECTIONS` | Connection limit (0=unlimited) | `0` |
| `KVLITE_MAX_MEMORY` | [Memory limit](#memory-limit), for example `512mb` or `2gb` | unlimited |
| `KVLITE_EVICTION_POLICY` | `allkeys-lru` or `noeviction` | `allkeys-lru` |
| `KVLITE_PASSWORD` | Password that clients must send | none |
| `KVLITE_TLS_CERT` | Certificate file (PEM) | none |
| `KVLITE_TLS_KEY` | Private key file (PEM) | none |

### Memory Limit

All data has to fit into memory. With `--max-memory`, kvlite makes room for new
data when the limit is reached, depending on `--eviction-policy`:

- `allkeys-lru` (default) removes keys that haven't been read or written for a long
  time. Use this for caches.
- `noeviction` keeps everything. Writes that need more memory fail with an `OOM`
  error, while reading and deleting still work. Use this if no data may be lost.

The limit covers keys, values and what is stored about them. The process needs more:
**plan for twice the limit**, for example a container with 1 GB for
`--max-memory 512mb`, and more if many clients read large values at once. If you
lower the limit, the next start still has to load all data before it can remove some.

`INFO memory` shows how much is used, and `evicted_keys` in `INFO stats` how many
keys were removed.

## Architecture

```
┌─────────────────────────────────────────────────────┐
│                    TCP Server                       │
│                   (pkg/api/)                        │
└─────────────────────┬───────────────────────────────┘
                      │
┌─────────────────────▼───────────────────────────────┐
│                     Engine                          │
│                (internal/engine/)                   │
│  ┌─────────┐  ┌─────────┐  ┌─────────┐  ┌──────── ┐ │
│  │  Store  │  │   WAL   │  │Snapshot │  │Analytics│ │
│  └─────────┘  └─────────┘  └─────────┘  └──────── ┘ │
└─────────────────────────────────────────────────────┘
```

### Data Flow

1. **Writes**: Client → API → Engine → WAL → Store
2. **Reads**: Client → API → Engine → Store (with lazy expiration)
3. **Recovery**: Snapshot → WAL Replay → Store

## Examples

See the [examples/](examples/) directory for usage patterns:

### Go Examples
- **[caching/](examples/caching/)** - Cache-aside and write-through patterns
- **[sessions/](examples/sessions/)** - Session management with TTL
- **[rate_limiting/](examples/rate_limiting/)** - Token bucket, leaky bucket
- **[locks/](examples/locks/)** - Distributed locking
- **[counters/](examples/counters/)** - Atomic counters and analytics

### TypeScript Examples
- **[typescript-url-shortener/](examples/typescript-url-shortener/)** - URL shortener API with Express.js demonstrating SET, GET, INCR, TTL, and rate limiting

## Development

```bash
# Run tests
make test

# Run tests with race detector
make test-race

# Run benchmarks
make bench

# Format code
make fmt

# Run linter
make lint

# Full check (fmt + vet + test)
make check
```

## Benchmarks

Measured with `go test -bench . -benchmem` on an Intel Core 7 150U (4 CPUs, Go 1.27, Docker), Dec 2026.
Store and Engine run in-process. The others go over TCP on loopback with one connection: Client sends
one request at a time, and Pipelined 100 at a time.

```
BenchmarkStore_Get              47.5 ns/op     0 B/op    0 allocs/op
BenchmarkStore_Set              65.6 ns/op    24 B/op    1 allocs/op
BenchmarkEngine_Get             46.9 ns/op     0 B/op    0 allocs/op
BenchmarkEngine_Set             1107 ns/op    24 B/op    1 allocs/op   (WAL write)
BenchmarkClient_Get             9533 ns/op   128 B/op    7 allocs/op   (TCP)
BenchmarkClient_Set            11205 ns/op   152 B/op    9 allocs/op   (TCP)
BenchmarkServer_GETPipelined    1107 ns/op    57 B/op    5 allocs/op   (TCP)
```
## Documentation

- [Quick Start Guide](docs/QUICKSTART.md)
- [API Reference](docs/API_REFERENCE.md)
- [Security](docs/SECURITY.md) - Password, TLS and connection limits
- [Storage](docs/STORAGE.md) - Files, durability, backups and upgrading
- [Testing Guide](docs/TESTING.md)
- [Changelog](docs/CHANGELOG.md)

## License

MIT License - see [LICENSE](LICENSE) for details.

## Contributing

Contributions welcome! Please read our:

- [Contributing Guide](CONTRIBUTING.md) - How to contribute
- [Code of Conduct](CODE_OF_CONDUCT.md) - Community guidelines

Whether it's bug reports, feature requests, documentation improvements, or code contributions - we appreciate your help!
