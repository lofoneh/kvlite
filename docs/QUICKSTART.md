# Quick Start Guide

Get up and running with kvlite in under 5 minutes.

## Prerequisites

- Go 1.27 or later
- Make (optional, for build commands)

## Installation

### Option 1: Build from Source

```bash
# Clone the repository
git clone https://github.com/lofoneh/kvlite.git
cd kvlite

# Build the server
make build
# or: go build -o bin/kvlite ./cmd/kvlite

# Run the server
./bin/kvlite
```

### Option 2: Docker

```bash
# Build image
docker build -t kvlite .

# Run container (the named volume keeps data when the container is removed)
docker run -p 127.0.0.1:6380:6380 -v kvlite-data:/app/data kvlite
```

## Connect to the Server

kvlite speaks the Redis protocol, so Redis tools and client libraries work with it.

### Using redis-cli

```bash
redis-cli -p 6380
```

If you don't have it, you can run it with Docker:

```bash
docker run -it --rm --network host redis redis-cli -p 6380
```

### Using Go

```go
package main

import (
    "fmt"
    "github.com/lofoneh/kvlite/pkg/client"
)

func main() {
    c, _ := client.NewClient("localhost:6380")
    defer c.Close()

    c.Set("greeting", "Hello, World!")
    value, _ := c.Get("greeting")
    fmt.Println(value) // Hello, World!

    c.Do("EXPIRE", "greeting", "60") // any other command
}
```

`Get` returns `client.ErrNotFound` if the key doesn't exist. Other Go clients,
such as [go-redis](https://github.com/redis/go-redis), work too.

### Using Node.js/TypeScript

```typescript
import { createClient } from 'redis'; // npm install redis

const client = createClient({ url: 'redis://localhost:6380' });
await client.connect();

await client.set('greeting', 'Hello from TypeScript!');
console.log(await client.get('greeting'));
```

For a complete example with Express.js, see
[typescript-url-shortener](../examples/typescript-url-shortener/).

### Using Python

```python
import redis  # pip install redis

r = redis.Redis(port=6380, decode_responses=True)
r.set("greeting", "Hello from Python!")
print(r.get("greeting"))
```

### Using netcat or telnet

This works for simple commands. See
[Without a Redis client](API_REFERENCE.md#without-a-redis-client).

```bash
nc localhost 6380
```

## Basic Operations

The examples below show what `redis-cli` prints.

```
> SET name "Alice Smith"
OK
> GET name
"Alice Smith"
> EXISTS name
(integer) 1
> DEL name
(integer) 1
> GET name
(nil)
```

## Working with TTL (Time-To-Live)

```
> SET session user123 EX 60       # expires after 60 seconds
OK
> TTL session
(integer) 58
> EXPIRE session 120              # change the TTL of an existing key
(integer) 1
> PERSIST session                 # remove it
(integer) 1
> TTL session                     # -1: no TTL, -2: no such key
(integer) -1
```

## Changing a Value Only If ...

```
> SET job:7 worker-1 NX           # only if there is no value yet
OK
> SET job:7 worker-2 NX
(nil)
> SET job:7 done IFEQ worker-1    # only if this is the current value
OK
```

## Many Keys at Once

```
> MSET user:1 Alice user:2 Bob
OK
> MGET user:1 user:2 user:3
1) "Alice"
2) "Bob"
3) (nil)
> KEYS user:*
1) "user:2"
2) "user:1"
> DEL user:1 user:2
(integer) 2
```

## Counters

```
> INCR pageviews
(integer) 1
> INCRBY pageviews 10
(integer) 11
> DECR pageviews
(integer) 10
```

## Server and Analytics

```
> PING
PONG
> DBSIZE
(integer) 1
> HOTKEYS 1                       # the most used key, its reads and its writes
1) 1) "pageviews"
   2) (integer) 0
   3) (integer) 3
```
## Configuration Options

### Start with Custom Port

```bash
./bin/kvlite --port 7000
```

### Disable Analytics

```bash
./bin/kvlite --enable-analytics=false
```

### Accept Connections from Other Machines

Set a password first. [Security](SECURITY.md) explains this, and how to use TLS.

```bash
./bin/kvlite --host 0.0.0.0 --password-file ./password
```

### Custom Data Directory

```bash
./bin/kvlite --wal-path /var/data/kvlite
```

### All Options

```bash
./bin/kvlite --help
```

## Next Steps

- Read the [API Reference](API_REFERENCE.md) for all commands
- Check out [examples/](../examples/) for usage patterns
- See [TESTING.md](TESTING.md) for running tests

## Troubleshooting

### Connection Refused

Make sure the server is running:
```bash
./bin/kvlite
```

### Port Already in Use

Use a different port:
```bash
./bin/kvlite --port 6381
```

### Data Not Persisting

Check if the WAL directory is writable:
```bash
ls -la ./data/
```
