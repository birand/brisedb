# brisedb

Version `0.2.0` adds WAL checkpoints, durable replicated writes, checksummed blob reads, replica resynchronization, and streaming HTTP downloads. Back up data directories before upgrading. The upgraded hash index requires a `0.2.0`-compatible build, and binary replication entries require updated consumers.

A distributed key-value store with volume-based blob storage, replication across multiple machines and drives, and an HTTP API optimised for values between 1 MB and 1 GB. Inspired by [SeaweedFS](https://github.com/seaweedfs/seaweedfs), but simple.

---

## Features

- **Persistent storage** — append-only volume files + WAL for crash recovery
- **On-disk hash index** — O(1) key lookup with 2 disk seeks; keys do not need to fit in RAM
- **Multi-drive support** — spread volumes across multiple local directories
- **Remote volume servers** — blob data can live on separate machines over HTTP
- **Replication** — each blob written to N servers simultaneously; reads auto-failover
- **HTTP blob API** — streaming PUT/GET/DELETE with `Range` header and TTL
- **TCP command protocol** — Redis-inspired text protocol for key management
- **Transactions** — nested `BEGIN` / `COMMIT` / `ROLLBACK` with per-connection isolation
- **TTL / expiry** — `SET key value EX 60`, lazy eviction + background sweep
- **Pub/Sub** — `SUBSCRIBE` / `PUBLISH` / `UNSUBSCRIBE`
- **WAL replication** — stream changes to read-only replicas in real time
- **Compaction** — rewrite index and WAL, discarding deleted and expired entries

---

## Quick start

```bash
# Build everything
go build ./...

# Start a single-node server (TCP :6380, HTTP blob API :6381)
./server --data ./data --http :6381

# Store and retrieve a value via TCP
echo "SET hello world" | nc localhost 6380   # +OK
echo "GET hello"       | nc localhost 6380   # +world

# Store and retrieve a blob via HTTP
curl -X PUT http://localhost:6381/v1/blobs/myfile --data-binary @photo.jpg
curl     http://localhost:6381/v1/blobs/myfile -o photo-copy.jpg
```

---

## Architecture

```
┌─────────────────────────────────────────────────────┐
│                    brisedb master                   │
│                                                     │
│  TCP server (:6380)     HTTP blob API (:6381)       │
│       │                        │                    │
│       └──────────┬─────────────┘                    │
│                  │                                  │
│             BriseDB core                            │
│          ┌────────────────┐                         │
│          │  hash index    │  index.hash (on disk)   │
│          │  WAL           │  wal.log                │
│          │  VolumePool    │                         │
│          └───────┬────────┘                         │
│                  │                                  │
│        ┌─────────┼──────────┐                       │
│   local vol   remote     remote                     │
│   (drives)    server 1   server 2                   │
└─────────────────────────────────────────────────────┘
                   │ HTTP
           ┌───────┴───────┐
      volume-server   volume-server
      (:8081)          (:8082)
```

Each **volume file** (`vol-000001.data`) is an append-only binary file.
A **volume group** (created when replication is enabled) holds N identical copies across N servers — because all members receive the same writes in order, offsets are identical, allowing any member to serve a read.

---

## Binaries

| Binary | Description |
|---|---|
| `./server` | Master node — TCP protocol + optional HTTP blob API |
| `./volume-server` | Standalone blob storage node (HTTP only) |
| `./replica` | Read-only replica that streams WAL from master |
| `./cli` | Interactive REPL for local embedded use |

---

## TCP protocol

Connect with `nc`, `redis-cli -3`, or the Go client (`pkg/client`).

### Key-value

```
SET key value             → +OK
SET key value EX 60       → +OK   (TTL 60 seconds)
GET key                   → +value | +nil
GETB base64-key           → +VALUE <base64-value> | +MISSING
DELETE key                → +OK
TTL key                   → +<seconds> | +-1 (no TTL) | +-2 (not found)
PERSIST key               → +1 | +0
COUNT value               → +<n>   (number of keys whose value equals value)
KEYS pattern              → +<n>
                             +key1
                             +key2 ...
SCAN cursor COUNT n       → +nextCursor n
                             +key1 ...
```

Literal `KEYS` queries use the index directly. Wildcard queries other than `*` return an error if they exceed the matching work limit.

TCP commands default to a 256 KiB limit, excluding the line ending. Set `--tcp-max-command-bytes` on the primary or replica to tune it. An oversized command is rejected and its connection is closed.

Use `GETB` for binary values or to distinguish a stored `nil` from an absent key. It uses standard base64 for the key and value, and is available as Go `GetBytes` and Python `get_bytes`. Legacy text responses reject values containing line breaks or invalid UTF-8. Text `KEYS` and `SCAN` reject a result containing such keys before sending a list header. The HTTP API can still list these keys.

### Transactions

```
BEGIN
SET x 1
SET y 2
COMMIT            → +OK  (records the transaction as one WAL batch)

BEGIN
SET x bad
ROLLBACK          → +OK  (discards all changes)
```

Transactions nest — each `BEGIN` pushes a new savepoint. `COMMIT` merges into the parent transaction or the main store.

TCP and local CLI sessions allow up to 64 nested transactions. `BEGIN` returns an error at the limit and leaves the existing transaction active. Embedded Go callers can use `TryBeginTransaction` to enforce the same limit.

### Pub/Sub

```
SUBSCRIBE news sports      → +SUBSCRIBE news 1
PUBLISH  news "breaking"   → +1
# subscribers receive:       +MESSAGE news breaking
UNSUBSCRIBE news           → +UNSUBSCRIBE news 0
```

### Admin

```
COMPACT    → rewrite index + WAL, reclaim space from deleted/expired keys
VOLINFO    → list volumes: +<id> - <size_bytes>
STOP       → close this connection
```

---

## HTTP blob API

Start the HTTP server with `--http :6381` or set `http_addr` in the config file.

### Endpoints

| Method | Path | Description |
|---|---|---|
| `PUT` | `/v1/blobs/{key}` | Store blob; optional `?ttl=30s` |
| `GET` | `/v1/blobs/{key}` | Retrieve blob; supports `Range` header |
| `HEAD` | `/v1/blobs/{key}` | Metadata only (no body) |
| `DELETE` | `/v1/blobs/{key}` | Remove blob |
| `GET` | `/v1/keys?pattern=*` | List keys matching glob |
| `GET` | `/v1/scan?cursor=0&count=100` | Paginated key scan |
| `GET` | `/v1/status` | Health check + volume IDs and sizes |

The volume-server `/status` endpoint also reports volume IDs and sizes. Storage paths are omitted from both HTTP status responses.

### Examples

```bash
# Store with TTL
curl -X PUT "http://localhost:6381/v1/blobs/session:abc?ttl=1h" \
     --data-binary @token.bin

# Retrieve full blob
curl http://localhost:6381/v1/blobs/session:abc -o token.bin

# Resume a partial download (Range)
curl -H "Range: bytes=1000000-" \
     http://localhost:6381/v1/blobs/bigfile >> partial.bin

# Check metadata without downloading
curl -I http://localhost:6381/v1/blobs/myfile
# X-Brise-Size: 104857600
# X-Brise-TTL: 3542   (remaining seconds; -1 = no expiry)

# List keys
curl "http://localhost:6381/v1/keys?pattern=session:*"
# {"keys":["session:abc","session:xyz"],"count":2}

# Paginated scan
curl "http://localhost:6381/v1/scan?cursor=0&count=100"
# {"next_cursor":100,"keys":[...],"count":100}
```

---

## Multi-machine cluster

### 1. Start volume servers on storage nodes

```bash
# node2
./volume-server --addr :8081 --data /mnt/ssd1

# node3
./volume-server --addr :8082 --data /mnt/ssd2
```

### 2. Configure and start the master

```json
{
  "addr": ":6380",
  "http_addr": ":6381",
  "data_dir": "/var/brisedb",
  "volume_servers": ["http://node2:8081", "http://node3:8082"],
  "replication_factor": 2,
  "max_volume_size": 2147483648
}
```

```bash
./server --config cluster.json
```

With `replication_factor: 2`, every blob is written to 2 backends simultaneously (local + one remote, assigned round-robin per volume group). If a server goes down, reads automatically fail over to the surviving replica.

### 3. Start a read replica (optional)

```bash
./replica --primary localhost:6380 --data /var/brisedb-replica --addr :6382
```

The replica streams changes from the primary and serves read-only queries on its own TCP port. If the primary connection drops, the replica closes its client connections and retries. It reopens its listener after applying a fresh snapshot and removing keys absent from that snapshot.

After a failed primary connection or a disconnect, the replica waits before trying again. The base delay starts at one second and doubles for consecutive retries, up to 30 seconds. The actual wait is randomly chosen from half the base delay up to the full delay. The base resets to one second after the replica has served continuously for at least 30 seconds. The `retry_in` log field records the chosen wait. Shutdown interrupts the wait.

During resynchronization, the read replica reuses local payloads with matching bytes. A TTL-only change updates the index and WAL using the same payload address.

The primary allows eight concurrent replication sessions by default, including connections that are still receiving their snapshot. Set `--tcp-max-replicas` on the primary to change that limit.

The primary captures keys and their volume addresses at the snapshot boundary, then reads and sends one value at a time without populating the blob cache. The replica connection closes if a snapshot record cannot be read. Snapshot metadata and the largest individual record still determine the memory required for a session.

Each replica can queue up to 4,096 live updates. Use `--tcp-max-replica-queue-bytes` on the primary to set the per-replica budget in bytes. Omitting the flag or passing `0` uses 64 MiB. The budget covers encoded payloads both in the queue and being sent. A single larger update is allowed when no other update is pending. Exceeding either limit disconnects the replica so it can resynchronize.

Set `--primary-connect-timeout` on the read replica to limit DNS resolution, TCP connection, and TLS setup. The CLI defaults to 15 seconds. Go callers use `ReplicaOptions.ConnectTimeout`. A value of `0` disables this limit, and negative values are rejected. The caller's context can still cancel the connection attempt or snapshot reads.

Configure snapshot read inactivity with the read replica's `--snapshot-idle-timeout` flag or Go's `ReplicaOptions.SnapshotIdleTimeout`. The CLI defaults to five minutes, and `0` disables the timeout. The Go zero value also disables it, and negative values are rejected. Each socket read that makes progress refreshes the timeout through `+READY`, including during large transfers. It is cleared after `+READY`. Applying snapshot records to disk is outside this read timeout.

The primary sends `!HEARTBEAT` every 15 seconds during the live stream after `+READY`. The first heartbeat activates a 60-second read-inactivity timeout in Go `ReplicaConn`, preserving compatibility with older primaries. Each socket read refreshes the deadline, including during large transfers. The read replica reconnects if the timeout expires. Python clients and older Go stream consumers skip the heartbeat.

Python `ReplicaConn` receives the complete snapshot before returning from its constructor. It stages those records in a temporary file and delivers them before queued live updates, including when the snapshot contains more than 4,096 records. Close the connection to release any unconsumed snapshot file.

Blob uploads are included in snapshots and live replication. The replication protocol sends UTF-8 values in `Value` and other bytes in the base64-encoded `Data` field. Replicas and stream consumers need `Data` support to apply binary entries.

Set the same `BRISEDB_REPLICATION_TOKEN` on the primary server and its read replicas to require authentication for `REPLICATE`. Go stream consumers can use `DialReplicaWithToken` and Python consumers can pass `token=` to `ReplicaConn`.

Set `BRISEDB_VOLUME_TOKEN` on the primary and each volume server to require bearer authentication for volume reads, writes, and status. Use separate high-entropy values for the two tokens. Empty values preserve unauthenticated operation. Tokens are sent over the configured transport, so use a trusted private network or TLS termination for these links.

Set `BRISEDB_TLS_CERT_FILE` and `BRISEDB_TLS_KEY_FILE` to PEM files on each process to enable native TLS on its listeners. On the primary this covers both TCP and the HTTP blob API. Use `https://` volume URLs and set `BRISEDB_VOLUME_CA_FILE` on the primary when volume servers use a private CA. Use `replica --primary-tls` for TLS to the primary, with `--primary-ca` for a private CA. Connect using a hostname or IP covered by the certificate.

Go TCP clients can use `DialTLS`, `DialPubSubTLS`, or `DialReplicaWithOptions`. Python clients accept `tls_context=ssl.create_default_context()`, or a context created with a private CA file through `cafile=`.

Set at least one of `BRISEDB_READ_TOKEN`, `BRISEDB_WRITE_TOKEN`, or `BRISEDB_ADMIN_TOKEN` on the primary to require client authentication for TCP and the blob API. Set the same options on a read replica to protect its TCP listener. Read allows queries and subscriptions. Write also allows mutations, publishing, and transactions. Admin additionally allows `COMPACT`, `VOLINFO`, and `/v1/status`. A protected primary without a replication token disables `REPLICATE`.

TCP clients send `AUTH <token>` once per connection. Go clients use `Client.Auth` or `DialPubSubWithToken`. Python `Client` and `PubSubConn` accept `token=`. HTTP clients send `Authorization: Bearer <token>`. Use TLS when transmitting credentials. When all three client tokens are unset, normal client authentication is disabled.

---

## Configuration reference

All fields are optional; command-line flags override file values.

```json
{
  "addr": ":6380",
  "http_addr": ":6381",
  "data_dir": "brisedb-data",
  "drives": ["/mnt/disk2/volumes", "/mnt/disk3/volumes"],
  "volume_servers": ["http://10.0.0.2:8081"],
  "replication_factor": 2,
  "max_volume_size": 2147483648
}
```

| Field | Default | Description |
|---|---|---|
| `addr` | `:6380` | TCP server listen address |
| `http_addr` | _(disabled)_ | HTTP blob API listen address |
| `data_dir` | `brisedb-data` | Primary data directory |
| `drives` | `[]` | Extra local drive directories for volume files |
| `volume_servers` | `[]` | Remote HTTP volume server base URLs |
| `replication_factor` | `1` | Blob copies per write (1 = no replication) |
| `max_volume_size` | `2147483648` | Max bytes per volume file before rotation (2 GiB) |
| `max_upload_bytes` | `0` | Maximum HTTP blob upload size in bytes, including chunked requests. Zero leaves uploads unlimited. |

Both `server` and `volume-server` accept `--max-upload-bytes`. A request over the configured limit returns HTTP `413`. With replicated volumes, the upload must fit the limits on the primary and its volume servers.

Use `--max-storage-bytes` on a primary, read replica, or volume server to cap the total volume file bytes on that node. Zero disables the quota. Existing bytes, record headers, and outstanding writes count toward the limit. A write that exceeds it returns HTTP `507` or a TCP storage error. Deleting or replacing a key does not reclaim its old volume bytes. The quota excludes the index, WAL, and temporary files.

Use `GET /v1/status?storage=1` for an on-demand estimate of local volume usage. The response includes `volume_bytes`, `live_bytes`, and `reclaimable_bytes`. Concurrent writes can temporarily appear as reclaimable until they reach the index.

After a clean shutdown, run `./cli reclaim-volumes --data brisedb-data` to list non-empty, unreferenced files in the default local volume directory. Add `--apply` to checkpoint the index and WAL and remove those files. The command keeps the current volume and the highest local volume ID, and refuses replicated groups or live records outside the default volume directory. Volumes containing any live record remain in place.

HTTP defaults are 10 seconds for headers, two minutes to read the request, five minutes to write the response, and one minute for idle keep-alive connections. Both commands accept `--http-read-timeout` and `--http-write-timeout`. TCP listeners default to 1,024 concurrent connections, two minutes to read a command, and 30 seconds per response write. Set `--tcp-max-connections` on the primary or read replica to adjust the limit. Established Pub/Sub subscriptions and replication streams can remain idle.

HTTP listeners allow 1,024 concurrent connections by default, including keep-alive connections and TLS handshakes. Set `--http-max-connections` on either server command to adjust the limit. The listener closes excess connections immediately.

Use `./server --fsync always` to sync new payloads on every configured volume copy before syncing the WAL and acknowledging the write. Remote volume servers must support durable-write acknowledgements. The default is `--fsync everysec`. `--fsync no` leaves WAL flushing to the OS during normal operation.

---

## Go client

```go
import "github.com/birand/brisedb/pkg/client"

c, err := client.Dial("localhost:6380")
if err != nil { ... }
defer c.Close()

c.Set("name", "Alice")
val, ok := c.Get("name")      // "Alice", true
c.SetEX("token", "xyz", 60)   // expires in 60 s
c.Delete("name")

// Transactions
c.Begin()
c.Set("x", "1")
c.Set("y", "2")
c.Commit()

// Pub/Sub
sub, _ := c.Subscribe("news")
go func() {
    for msg := range sub {
        fmt.Println(msg.Channel, msg.Payload)
    }
}()
c.Publish("news", "hello")

// WAL replication stream
r, _ := client.DialReplica("localhost:6380")
for entry := range r.Entries() {
    fmt.Println(entry.Type, entry.Key)
}
```

---

## Storage layout

BriseDB creates new storage directories with mode `0700` and new database files with mode `0600`, subject to the process umask. Opening a database does not change the permissions of existing directories or volume files.

Each database directory is owned by one BriseDB process at a time. The operating system releases the lock on close or process exit. Leave `database.lock` in place, and use distinct extra-drive directories for distinct databases.

```
brisedb-data/
├── database.lock       # process ownership lock
├── index.hash          # persistent hash index (key → NeedleAddr)
├── wal.log             # write-ahead log (needle addresses, no values)
├── wal.checkpoint      # clean or interrupted shutdown state
├── vol-registry.json   # volume group registry (globalID → servers)
└── volumes/
    ├── vol-000000.data
    ├── vol-000001.data
    └── ...
```

- **`index.hash`** — open-addressing hash table, append-only. Default 1 M buckets (8 MiB). `COMPACT` rewrites it, removing tombstones and expired entries.
- New writes store a CRC32C checksum in the index and WAL. Full blob reads verify the checksum and try another volume copy on a mismatch. Existing entries remain readable without a checksum, and partial ranges do not validate the full blob. The upgraded index format requires a checksum-aware build.
- Full HTTP downloads bypass the blob cache and stream with bounded memory. For checksummed local blobs, the server verifies the record before streaming it. For a remote copy, the server stages the response in a temporary file before sending it so a failed or corrupt copy can be rejected first.
- **`wal.log`** — one newline-terminated JSON record per standalone SET/DELETE or transaction batch. On open, an unterminated final record is discarded. After an interrupted shutdown, BriseDB rebuilds the hash index from the WAL. `COMPACT` rewrites it to match the live index. Recovery from a WAL containing transaction batches requires a build that supports the `BATCH` record.
- **Volume files** — `[8-byte big-endian size][payload bytes]` per entry. Never overwritten; values accumulate until the file reaches `max_volume_size`, then a new file is created in the same drive.

---

## Benchmarks

One run on Apple M1, macOS, Go 1.23.4, and local storage with the default `FsyncEverySec` mode (`-benchtime=1s`). The benchmarks call the embedded Go API. Throughput is calculated from `ns/op` and covers all workers in parallel benchmarks. Standalone writes queue their WAL entries for background flushing in this mode.

### Hot-path operations

| Benchmark | ops/s | ns/op | allocs/op |
|---|---|---|---|
| Set (single key) | ~68.3 K | 14 641 | 8 |
| Get (existing key) | ~645 K | 1 551 | 3 |
| Get (missing key) | ~45.6 M | 21.91 | 0 |
| Delete | ~1.52 M | 656.4 | 3 |
| SetBlob 1 KiB | ~85.3 K | 11 720 | 8 |
| SetBlob 64 KiB | ~9.23 K | 108 366 | 9 |
| SetBlob 1 MiB | ~643 | 1 555 750 | 11 |
| SetBlobStream 1 KiB | ~97.2 K | 10 292 | 11 |
| SetBlobStream 1 MiB | ~1 654 | 604 506 | 11 |
| GetBlob 1 KiB | ~554 K | 1 806 | 2 |
| GetBlob 64 KiB | ~70.0 K | 14 279 | 2 |
| GetBlob 1 MiB | ~4 708 | 212 409 | 4 |
| GetBlob 1 MiB (cached) | ~1.02 M | 984.4 | 1 |
| Transaction (1 key) | ~83.2 K | 12 015 | 25 |
| Transaction (10 keys) | ~12.8 K | 78 410 | 79 |
| Rollback | ~4.67 M | 214.2 | 6 |
| HashIndex Set | ~292 K | 3 429 | 1 |
| HashIndex Get | ~1.07 M | 937.0 | 1 |
| HashIndex GetMiss | ~148 M | 6.772 | 0 |
| WAL group commit (8 goroutines) | ~106 K | 9 421 | 8 |
| Get (8 goroutines) | ~427 K | 2 343 | 3 |
| Mixed 80% read / 20% write (8 goroutines) | ~425 K | 2 353 | 5 |

### ForEach / Compact — adaptive strategy

`ForEach` selects its scan strategy automatically based on index size:

- **Small index (< 100 K keys):** sequential data-region scan → `map[string]latest` — fastest path, O(N) RAM.
- **Large index (≥ 100 K keys):** bucket-chain traversal — O(max chain depth) RAM (a handful of strings), prevents OOM on large datasets.

| Operation | Keys | Strategy | Allocated bytes/op | Time/op |
|---|---|---|---|---|
| ForEach | 1 K | sequential scan | 155 478 | 0.56 ms |
| ForEach | 10 K | sequential scan | 1 235 400 | 5.62 ms |
| ForEach | 100 K | bucket-chain | 1 516 108 | 59.86 ms |
| Compact | 100 K | bucket-chain | 43 463 162 | 401.84 ms |

Run benchmarks:

```bash
go test ./pkg/brisedb -run '^$' -bench=. -benchtime=1s -benchmem
```

---

## Development

GitHub Actions runs the Go build, vet, and race tests on Linux, plus the Python integration suite on Python 3.10 and 3.12. The Python tests build and start a local Go server.

```bash
# Run all tests
go test ./...

# Verbose output for one package
go test -v ./pkg/brisedb/

# Run a specific test
go test ./pkg/brisedb/ -run TestTransaction

# Build all binaries
go build ./cmd/server/ ./cmd/volume-server/ ./cmd/replica/ ./cmd/cli/
```
