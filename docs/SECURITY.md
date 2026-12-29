# Security

By default, kvlite only accepts connections from the same machine, and doesn't ask
for a password. Before you let other machines connect, set a password, and use TLS
if you don't trust the network in between.

Anyone who can run commands can read, change and delete all data. There are no
separate users or permissions.

## Which machines can connect

`--host` (or `KVLITE_HOST`) is the address that the server listens on. With the
default, `localhost`, only programs on the same machine can connect. With
`0.0.0.0`, everyone who can reach the machine can.

The Docker image listens on `0.0.0.0`, because the port is unreachable from outside
of the container otherwise. What matters there is how you publish the port:

```bash
docker run -p 127.0.0.1:6380:6380 kvlite  # only this machine
docker run -p 6380:6380 kvlite            # everyone, even if a firewall such as ufw blocks the port
```

The server logs a warning if it accepts connections from other machines and has no
password. In a container, you can ignore it if the port is published as in the first
line.

## Password

Put the password into a file, or into the environment variable `KVLITE_PASSWORD`:

```bash
./bin/kvlite --host 0.0.0.0 --password-file /etc/kvlite/password
```

If both are set, the file is used. A line break at the end of the file is ignored.
The password isn't a flag itself, because other users of the machine can see those.

Clients can try passwords quickly, so use a long random one, for example from
`openssl rand -base64 32`. Failed attempts are logged with the address of the client.

Connect with the password:

```bash
REDISCLI_AUTH='...' redis-cli -p 6380
```

```go
c, err := client.NewClientWithOptions(client.PoolOptions{
    Addr:     "db.example.com:6380",
    Password: os.Getenv("KVLITE_PASSWORD"),
    TLS:      &tls.Config{}, // leave out without TLS
})
```

Redis client libraries have an option for the password too. If they ask for a user
name, leave it empty or use `default`.

To change the password, restart the server.

## TLS

Without TLS, the password and all data can be read on the way. Give the server a
certificate and its private key as PEM files:

```bash
./bin/kvlite --host 0.0.0.0 --password-file password --tls-cert cert.pem --tls-key key.pem
```

or set `KVLITE_TLS_CERT` and `KVLITE_TLS_KEY`. The server then accepts only TLS
connections, version 1.2 or later. Restart it after you renew the certificate.

With Docker, the files must be readable for the user in the container, which isn't
root. Often, private keys aren't, and the server stops with `permission denied`. You can
run the container as the user that owns them, with a data directory of that user:

```bash
mkdir -p data
docker run -p 6380:6380 --user "$(id -u):$(id -g)" \
  -v "$PWD/data:/app/data" -v "$PWD/tls:/tls:ro" kvlite \
  --host 0.0.0.0 --password-file /tls/password --tls-cert /tls/cert.pem --tls-key /tls/key.pem
```

If the certificate isn't from a public authority, clients need to be told to trust it:

```bash
redis-cli -p 6380 --tls --cacert cert.pem
```

To try it out, create a certificate for `localhost`:

```bash
openssl req -x509 -newkey rsa:2048 -nodes -days 365 -keyout key.pem -out cert.pem \
  -subj /CN=localhost -addext subjectAltName=DNS:localhost,IP:127.0.0.1
```

Certificates for clients aren't supported, so a password is still needed.

## Connection limits

- `--max-connections 1000` refuses connections above this number.
- `--idle-timeout 5m` closes connections that have had no traffic for this long. It is
  off by default. Commands that take longer, and slow downloads, aren't affected.
  Most client libraries reconnect on their own.

Before a client has logged in, its commands are limited to 16 KB, so it can't use much
memory. After that, `--max-memory` limits how much data clients can store. See
[Memory Limit](../README.md#memory-limit).

## Data files

Data is stored unencrypted, in files that only the user running the server can read.
Use an encrypted disk if you need more. kvlite 0.6 and earlier let other users of the
machine read the files, so run `chmod 700` on a data directory from those versions.
