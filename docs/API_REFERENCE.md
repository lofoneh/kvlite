# API Reference

Complete reference for all kvlite commands.

## Connection

kvlite speaks the Redis protocol (RESP), so you can use `redis-cli` or any Redis
client library:

```bash
redis-cli -p 6380
```

The examples on this page show what `redis-cli` prints. Command names can be
written in any case.

If the server has a password, enter `AUTH password` first, or set the environment
variable `REDISCLI_AUTH`. See [Security](SECURITY.md).

For the protocol itself, and for connecting without a Redis client, see
[Protocol](#protocol).

---

## String Commands

### SET

Store a value. This replaces an existing value and removes its TTL.

```
SET key value [NX | XX | IFEQ expected | IFNE expected] [GET]
    [EX seconds | PX milliseconds | EXAT time | PXAT time | KEEPTTL]
```

Keys and values can contain any bytes.

| Option | Meaning |
|--------|---------|
| `NX` | Only store the value if the key doesn't exist |
| `XX` | Only store the value if the key exists |
| `IFEQ expected` | Only store the value if the current one is `expected` |
| `IFNE expected` | Only store the value if the current one isn't `expected`, or the key doesn't exist |
| `GET` | Return the old value |
| `EX`, `PX` | Expire after this many seconds or milliseconds |
| `EXAT`, `PXAT` | Expire at this Unix time in seconds or milliseconds |
| `KEEPTTL` | Keep the current TTL |

No other client can change the key between the check and the change.

**Returns:** `OK`, or nil if the condition isn't met. With `GET`, the old value, or
nil if there was none, whether or not the new one was stored.

**Errors:** `ERR invalid expire time in 'set' command` if the time isn't positive,
or is over 100 years away

```
> SET greeting "Hello World"
OK
> SET greeting "Hi" NX
(nil)
> SET session user123 EX 3600
OK
```

#### Example: a lock

```
> SET lock:report worker-1 NX EX 30             # take it, for up to 30 seconds
OK
> SET lock:report worker-2 NX EX 30             # nobody else can
(nil)
> SET lock:report worker-1 IFEQ worker-1 EX 30  # keep it for longer
OK
> DELEX lock:report IFEQ worker-1               # release it, if it's still ours
(integer) 1
```

Use a value that is unique to each attempt. [examples/locks](../examples/locks/)
has the complete code in Go.

---

### SETNX

Store a value if the key doesn't exist, like `SET key value NX`.

```
SETNX key value
```

**Returns:** `1` if the value was stored, `0` if not

---

### GET

Retrieve a value.

```
GET key
```

**Returns:** The value, or nil if the key doesn't exist

```
> GET greeting
"Hello World"
> GET missing
(nil)
```

---

### GETDEL

Retrieve a value and delete the key.

```
GETDEL key
```

**Returns:** The value, or nil if the key doesn't exist

---

### APPEND

Add to the end of a value, or store it if the key doesn't exist. An existing TTL
is kept.

```
APPEND key value
```

**Returns:** The new length of the value in bytes

```
> SET msg Hello
OK
> APPEND msg " World"
(integer) 11
```

---

### STRLEN

Get the length of a value in bytes.

```
STRLEN key
```

**Returns:** The length, or `0` if the key doesn't exist

---

### MSET

Store multiple values. Other clients see either all of them or none, and so does
the server after a crash.

```
MSET key value [key value ...]
```

**Returns:** `OK`

```
> MSET a 1 b 2 c 3
OK
```

---

### MGET

Retrieve multiple values, all from the same moment.

```
MGET key [key ...]
```

**Returns:** A list with one item for each key, in the same order. It is nil for
keys that don't exist.

```
> MGET a missing c
1) "1"
2) (nil)
3) "3"
```

---

## Counter Commands

### INCR, DECR, INCRBY, DECRBY

Add to or subtract from a number. A key that doesn't exist counts as `0`. An
existing TTL is kept.

```
INCR key
DECR key
INCRBY key amount
DECRBY key amount
```

**Returns:** The new value

**Errors:**
- `ERR value is not an integer or out of range` if the value or the amount is not
  a 64-bit integer
- `ERR increment or decrement would overflow`

```
> INCR counter
(integer) 1
> INCRBY counter 10
(integer) 11
> DECR counter
(integer) 10
```

---

## Expiration Commands

### SETEX, PSETEX

Store a value that expires, like `SET` with `EX` or `PX`.

```
SETEX key seconds value
PSETEX key milliseconds value
```

**Returns:** `OK`

**Errors:** `ERR invalid expire time in 'setex' command` if the TTL isn't positive,
or is over 100 years

```
> SETEX session 3600 user123
OK
```

---

### EXPIRE, PEXPIRE, EXPIREAT, PEXPIREAT

Set when an existing key expires, as a TTL or a Unix time. If that isn't in the
future, the key is deleted.

```
EXPIRE key seconds
PEXPIRE key milliseconds
EXPIREAT key time
PEXPIREAT key time-in-milliseconds
```

**Returns:** `1` if the key exists, `0` if not

**Errors:** `ERR invalid expire time in 'expire' command` if it is over 100 years
away

```
> EXPIRE name 60
(integer) 1
> EXPIRE missing 60
(integer) 0
```

---

### TTL, PTTL

Get the remaining time to live, in seconds or milliseconds.

```
TTL key
PTTL key
```

**Returns:** The time, rounded to the nearest second or millisecond, or
- `-1` if the key has no TTL
- `-2` if the key doesn't exist

```
> TTL session
(integer) 3598
```

---

### PERSIST

Remove the TTL of a key.

```
PERSIST key
```

**Returns:** `1` if the TTL was removed, `0` if the key doesn't exist or has no TTL

---

## Key Commands

### DEL

Delete keys, all at the same moment. `UNLINK`, `DELETE` and `MDEL` do the same.

```
DEL key [key ...]
```

**Returns:** The number of keys that were deleted

```
> DEL a b missing
(integer) 2
```

---

### DELEX

Delete a key if it has a certain value, or doesn't have it.

```
DELEX key [IFEQ expected | IFNE expected]
```

**Returns:** `1` if the key was deleted, `0` if not

---

### EXISTS

Check whether keys exist.

```
EXISTS key [key ...]
```

**Returns:** The number of keys that exist. A key given twice counts twice.

---

### TYPE

Get the type of a key.

```
TYPE key
```

**Returns:** `string`, the only type in kvlite, or `none` if the key doesn't exist

---

### KEYS

List all keys that match a pattern. This looks at every key while writes wait, so
prefer [`SCAN`](#scan) if there are many.

```
KEYS pattern
```

In a pattern, `*` matches anything and `?` matches one character.

**Returns:** A list of keys, in no particular order

```
> KEYS user:*
1) "user:2"
2) "user:1"
```

---

### SCAN

List keys in small steps, without holding up other clients for long.

```
SCAN cursor [MATCH pattern] [COUNT count]
```

Start with cursor `0`. Each reply contains the cursor for the next call, and the
last one contains `0`. `COUNT` is roughly how many keys to look at in each step
(default: 10).

A step can return fewer keys than that, or none, if they don't match the pattern.
Only a cursor of `0` means that you are done.

Every key that exists from the first call to the last is returned exactly once.
Keys that are added or removed in between may be missing. Cursors aren't valid
after the server restarts.

**Returns:** The next cursor and a list of keys

```
> SCAN 0 MATCH user:* COUNT 100
1) "212"
2) 1) "user:2"
> SCAN 212 MATCH user:* COUNT 100
1) "0"
2) 1) "user:1"
```

`redis-cli -p 6380 --scan --pattern 'user:*'` does all steps for you.

---

### DBSIZE

Count all keys.

```
DBSIZE
```

**Returns:** The number of keys

---

### FLUSHALL

Delete all keys. `FLUSHDB` and `CLEAR` do the same.

```
FLUSHALL
```

**Returns:** `OK`

---

## Connection Commands

### AUTH

Log in, if the server has a [password](SECURITY.md#password). Before that, only
`AUTH`, `HELLO` and `QUIT` work.

```
AUTH [username] password
```

The only user name is `default`.

**Returns:** `OK`

**Errors:** `WRONGPASS invalid username-password pair or user is disabled.`

---

### PING

Check that the server responds.

```
PING [message]
```

**Returns:** `PONG`, or the message

---

### ECHO

```
ECHO message
```

**Returns:** The message

---

### HELLO

Get information about the server, and choose the version of the protocol. It can
also log in and set the name of the connection.

```
HELLO [2 | 3 [AUTH username password] [SETNAME name]]
```

**Returns:** Names and values, including `server`, `version` and `proto`

**Errors:** `NOPROTO unsupported protocol version`, and those of [`AUTH`](#auth)

---

### CLIENT

```
CLIENT ID
CLIENT GETNAME
CLIENT SETNAME name
CLIENT SETINFO attribute value
```

`SETINFO` is accepted because client libraries send it, but does nothing.

---

### SELECT

Accepted for compatibility. The only database is `0`.

```
SELECT 0
```

---

### QUIT

Close the connection after sending all replies.

```
QUIT
```

**Returns:** `OK`

---

## Server Commands

### INFO

Get information about the server, in the format Redis uses.

```
INFO [section ...]
```

The sections are `server`, `clients`, `memory`, `persistence`, `stats` and
`keyspace`.
`redis_version` is the version of Redis that clients should treat kvlite as;
kvlite's own version is in `kvlite_version`.

```
> INFO server
# Server
redis_version:6.0.0
redis_mode:standalone
kvlite_version:0.7.0
...
```

`used_memory` in the `memory` section is an estimate of what keys and values need,
in bytes. This is what `--max-memory` limits. `used_memory_rss` is the memory of the
whole process. `evicted_keys` in the `stats` section counts the keys that were
removed because of the limit since the server started.

---

### STATS

Get statistics as names and numbers. `reads` and `writes` are only included if
analytics is enabled.

```
> STATS
 1) "keys"
 2) (integer) 5
 3) "connections"
 4) (integer) 1
 5) "memory"
 6) (integer) 720
 7) "memory_limit"
 8) (integer) 536870912
 9) "evicted"
10) (integer) 0
...
```

---

### HEALTH

Get the health of the server as JSON. The status is `degraded` if the log has
stopped accepting writes.

```
$ redis-cli -p 6380 --raw HEALTH
{"status":"healthy","keys":5,"connections":1,"wal_size":2048,"wal_healthy":true}
```

---

### FSYNC

Flush the log to disk, so that everything written so far survives a power
failure.

```
FSYNC
```

**Returns:** `OK`

---

### COMPACT

Compact the log now, which creates a snapshot. Other clients can keep reading and
writing while it runs. See [Storage](STORAGE.md#compaction).

```
COMPACT
```

**Returns:** `OK`

---

### CONFIG GET

Get configuration values. Settings can't be changed while the server runs.

```
CONFIG GET parameter [parameter ...]
```

The parameters are `host`, `port`, `max_connections`, `maxmemory` (in bytes, 0 means
unlimited) and `maxmemory-policy`. For Redis tools there are also `maxclients`,
`appendonly` and `save`.

**Returns:** Names and values. Unknown parameters are left out.

```
> CONFIG GET port
1) "port"
2) "6380"
```

---

### COMMAND

`COMMAND COUNT` returns the number of commands. `COMMAND` and `COMMAND DOCS` are
accepted because `redis-cli` sends them, but the reply is empty.

---

## Analytics Commands

These reply with `ERR analytics is not enabled` if the server was started with
`--enable-analytics=false`.

### ANALYZE

Get access statistics for a key.

```
ANALYZE key
```

**Returns:** Names and values, or nil if the key hasn't been used

```
> ANALYZE popular_key
1) "reads"
2) (integer) 150
3) "writes"
4) (integer) 10
5) "last_access"
6) "2026-12-29T10:30:00Z"
7) "created"
8) "2026-12-01T00:00:00Z"
```

---

### HOTKEYS

Get the most used keys.

```
HOTKEYS [count]
```

**Returns:** A list of up to `count` items (default: 10), each with the key, its
reads and its writes

```
> HOTKEYS 2
1) 1) "popular_key"
   2) (integer) 150
   3) (integer) 10
2) 1) "another_key"
   2) (integer) 100
   3) (integer) 5
```

---

### SUGGEST-TTL

Get a TTL that fits how a key is used.

```
SUGGEST-TTL key
```

**Returns:** The TTL in seconds, or nil if there is no suggestion

---

### ANOMALIES

Find keys that are used in an unusual way.

```
ANOMALIES
```

**Returns:** A list of keys

---

## Errors

| Error | Meaning |
|-------|---------|
| `ERR unknown command 'X'` | There is no such command |
| `ERR wrong number of arguments for 'x' command` | Too few or too many arguments |
| `ERR syntax error` | Unknown or incomplete options |
| `ERR value is not an integer or out of range` | A number was expected |
| `ERR invalid expire time in 'x' command` | The time isn't positive, or is over 100 years away |
| `OOM command not allowed when used memory > 'maxmemory'.` | The [memory limit](../README.md#memory-limit) was reached and `--eviction-policy` is `noeviction`, or the command alone needs more than the limit |
| `NOAUTH Authentication required.` | The server has a password. Use [`AUTH`](#auth) first. |
| `WRONGPASS ...` | The user name or password is wrong |
| `ERR max number of clients reached` | The connection limit was reached. The connection is closed. |
| `ERR Protocol error: ...` | The server received something that isn't RESP. The connection is closed. |

---

## Protocol

kvlite implements versions 2 and 3 of [RESP](https://redis.io/docs/latest/develop/reference/protocol-spec/).
Connections start with version 2, and clients can switch with
[`HELLO`](#hello). In version 3, missing values are sent as nulls, and names and
values as maps.

- **Pipelining:** You can send many commands without waiting for replies, which is
  much faster than one at a time.
- **Limits:** A command can be up to 64 MB in total, with up to 1,048,576
  arguments. Until the client has logged in, it is 16 KB and 10 arguments.
- **Not supported:** transactions (`MULTI`), pub/sub, scripts, and data types
  other than strings.

### Without a Redis client

The server also accepts commands as lines of text, up to 16 KB long. Put
arguments that contain spaces in quotes. Inside double quotes you can use
escapes: `\n`, `\r`, `\t`, `\"`, `\\` and `\xff`.

```
$ nc localhost 6380
SET greeting "Hello World"
+OK
GET greeting
$11
Hello World
```

Replies start with `+` for a status, `-` for an error, `:` for a number, `$` for
the length of a value on the next line (`$-1` if missing), and `*` for the length
of a list.

Don't build such lines from user input in a program: a line break in a value would
start a new command. Client libraries send the length of every argument, so they
don't have this problem.
