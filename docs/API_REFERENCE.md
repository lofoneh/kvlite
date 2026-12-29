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

For the protocol itself, and for connecting without a Redis client, see
[Protocol](#protocol).

---

## String Commands

### SET

Store a value. This replaces an existing value and removes its TTL.

```
SET key value
```

Keys and values can contain any bytes. Options such as `EX` and `NX` are not
supported yet; use [`SETEX`](#setex) to set a TTL.

**Returns:** `OK`

```
> SET greeting "Hello World"
OK
```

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

Store multiple values.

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

Retrieve multiple values.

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

### SETEX

Store a value that expires.

```
SETEX key seconds value
```

**Returns:** `OK`

**Errors:** `ERR invalid expire time` if `seconds` isn't positive, or is over 100
years

```
> SETEX session 3600 user123
OK
```

---

### EXPIRE

Set the TTL of an existing key.

```
EXPIRE key seconds
```

**Returns:** `1` if the TTL was set, `0` if the key doesn't exist

**Errors:** `ERR invalid expire time` if `seconds` isn't positive, or is over 100
years

```
> EXPIRE name 60
(integer) 1
> EXPIRE missing 60
(integer) 0
```

---

### TTL

Get the remaining time to live.

```
TTL key
```

**Returns:** The number of seconds, rounded to the nearest one, or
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

Delete keys. `UNLINK`, `DELETE` and `MDEL` do the same.

```
DEL key [key ...]
```

**Returns:** The number of keys that were deleted

```
> DEL a b missing
(integer) 2
```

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

Get information about the server, and choose the version of the protocol.

```
HELLO [2 | 3 [SETNAME name]]
```

**Returns:** Names and values, including `server`, `version` and `proto`

**Errors:** `NOPROTO unsupported protocol version`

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

The sections are `server`, `clients`, `persistence`, `stats` and `keyspace`.
`redis_version` is the version of Redis that clients should treat kvlite as;
kvlite's own version is in `kvlite_version`.

```
> INFO server
# Server
redis_version:6.0.0
redis_mode:standalone
kvlite_version:0.6.0
...
```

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
 5) "wal_size"
 6) (integer) 2048
 7) "wal_entries"
 8) (integer) 15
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

The parameters are `host`, `port` and `max_connections`. For Redis tools there
are also `maxclients`, `appendonly` and `save`.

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
| `ERR invalid expire time` | The TTL isn't positive, or is over 100 years |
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
  arguments.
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
