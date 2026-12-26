# docker-structs-pg

See [the v0.24.0 indexer release guide](sync-state/docs/v0.24.0.md) for schema pairing, activation at testnet block 4,796,000 and replay checks.

[Docker](https://www.docker.com) container for running the [Structs Postgres Database](https://github.com/playstructs/structs-pg/). 

Docker Hub: [https://hub.docker.com/r/structs/structs-pg/](https://hub.docker.com/r/structs/structs-pg/)

## Structs
In the distant future the species of the galaxy are embroiled in a race for Alpha Matter, the rare and dangerous substance that fuels galactic civilization. Players take command of Structs, a race of sentient machines, and must forge alliances, conquer enemies and expand their influence to control Alpha Matter and the fate of the galaxy.

# How to Build

The server, client, TimescaleDB and pg_cron target PostgreSQL 18. The image
boots the `18/main` cluster for both initialization and normal startup.
Preserve the matched [data and configuration volumes](docs/postgres-volumes.md)
when replacing an existing PostgreSQL 18 container.

The Dockerfile pins the published `structs-pg` commit paired with this writer
so Docker Hub can build it without extra arguments. The build checks the
fetched commit and the complete v0.24 Sqitch plan through `v024-indexer-runtime`.
To test another published schema, pass its full lowercase commit SHA with
`--build-arg STRUCTS_PG_REF=<commit>`.

```sh
git clone git@github.com:playstructs/docker-structs-pg.git
cd docker-structs-pg
docker build --platform linux/amd64 .
```

Publishing `structs-pg` to `main` can trigger live migrations within 120 seconds.
Stage the schema on a release branch and coordinate the writer handoff before
merging. The [release guide](sync-state/docs/v0.24.0.md) covers migration
targets, pinned images and the guild Compose override.

# How to Use this Image

The examples bind PostgreSQL to host loopback. Containers on the Compose
network still connect to `structs-pg:5432`. Check your existing
`DIRECT_POSTGRES_PORT` before recreating the server. A bare port retains
Docker's default binding and can expose the database on every interface.
Set `127.0.0.1:5432` for local access. If remote clients rely on an unset
value, restrict authentication and network access first, then set an
explicit private address and port. The stock image trusts some roles over TLS.

## Quickstart

The following will run the latest Structs postgres database server.

```
docker run -d --rm -p 127.0.0.1:5432:5432 --name=structs_pg structs/structs-pg:latest
```

## Interactive

A good way to run for development and for continual monitoring is to attach to the terminal:

```
docker run -it --rm -p 127.0.0.1:5432:5432 --name=structs_pg structs/structs-pg:latest
```

## Persistent volume

This image provides a persistent volume for `/var/lib/postgresql` if desired. If you wish to maintain the volume after the container is destroyed don't tell Docker to remove it with `--rm`. You can also override it:

```
docker run -d -p 127.0.0.1:5432:5432 -v /some/persistent/path:/var/lib/postgresql --name=structs_pg structs/structs-pg:latest
```

Stacks that also mount `/etc/postgresql` (config volume) must treat **data and config volumes as a pair**—see [docs/postgres-volumes.md](docs/postgres-volumes.md).

## Docker Compose

Use [docker-compose.example.yml](docker-compose.example.yml) for recommended `structs-pg` / `structs-pg-init` settings:

- Supervised entrypoint (`database-start.sh`) instead of a `bash` + `tail -f` wrapper
- `stop_grace_period: 120s` and memory limits aligned with `POSTGRES_MEMORY_MB`
- One-shot init (`SQITCH_INIT_COMPLETE` marker); set `RUN_MIGRATIONS=1` to force sqitch from init

## Operations

| Topic | Doc |
|--------|-----|
| Volume pairing and memory env | [docs/postgres-volumes.md](docs/postgres-volumes.md) |
| Checkpoint / WAL failures, `pg_resetwal` | [docs/postgres-recovery.md](docs/postgres-recovery.md) |
| Automatic main migrations, pinned staging and v0.22 recovery | [docs/v022-migrations.md](docs/v022-migrations.md) |

Environment variables (optional):

| Variable | Default | Purpose |
|----------|---------|---------|
| `POSTGRES_MEMORY_MB` | `8192` | Sets `shared_buffers` ≈ 25% via `conf.d/structs-memory.conf` |
| `POSTGRES_SHARED_BUFFERS` | — | Overrides computed `shared_buffers` (e.g. `2048MB`) |
| `POSTGRES_MAX_WAL_SIZE` | `8GB` | `max_wal_size` via `conf.d/structs-wal.conf`; pg_wal can grow to about this size on disk |
| `POSTGRES_MIN_WAL_SIZE` | `1GB` | `min_wal_size` |
| `POSTGRES_CHECKPOINT_TIMEOUT` | `15min` | `checkpoint_timeout` |
| `POSTGRES_WAL_COMPRESSION` | `lz4` | `wal_compression` (`off`, `pglz`, `lz4`, `zstd`) |
| `POSTGRES_SHUTDOWN_MODE` | `fast` | `pg_ctl stop -m` mode on shutdown |
| `POSTGRES_SHUTDOWN_TIMEOUT` | `115` | Seconds to wait for stop before Docker SIGKILL |
| `RUN_MIGRATIONS` | `0` | Set to `1` on init container to force `sqitch deploy` |

# Administration

Administering the database must be done from within the container. After starting the container you can perform the following to attach to its terminal and access the database:

```
docker ps
[note container id of the structs container]
docker exec -it [container id] /bin/bash
su structs -c "psql structs"
```

# Configuration

## sqitch.conf

The primary configuration is handled in `conf/sqitch.conf`. Update this file prior to building to alter deployment.

# Learn more

- [Structs](https://playstructs.com)
- [Project Wiki](https://watt.wiki)
- [@PlayStructs Twitter](https://twitter.com/playstructs)


# License

Copyright 2021 [Slow Ninja Inc](https://slow.ninja).

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

[http://www.apache.org/licenses/LICENSE-2.0](http://www.apache.org/licenses/LICENSE-2.0)

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

### v0.23.0 planet sector writer

The sector-aware sync-state writer requires structs-pg's
`planet-sector-20261110` migration before startup. Install both before the chain
backfill. See [the writer contract](sync-state/docs/v0.23.0-planet-sector.md).

Influence delivery additionally requires `influence-grass-20261111`. Sync-state
writes complete event frames transactionally after each changed block; deploy the
paired structs-grass outbox publisher to deliver them. Stop the previous writer
while applying this schema/writer upgrade. See `sync-state/docs/influence-20261111.md`.

### v0.23.0 connection capacity maximum writer

The writer now labels grid attribute 15 as `connectionCapacityMaximum`, retains
exact uint64 values, and repairs mislabeled rows even when their value is unchanged.
Deploy structs-pg migration `grid-connection-capacity-maximum-20261114` before
starting this writer. It adds the cap value constraint, legacy SQL ingestion,
label repair, and exact GRASS formatting. `planet-sector-20261110` remains required.

The image build checks for this migration alongside the v0.24 requirements.

Verification: `go test ./...` in `sync-state`; against an isolated migrated DB,
set `INTEGRATION_DATABASE_URL` and run `go test ./internal/events -run
'TestHandler_GridConnectionCapacityMaximum|TestGridCapNotification' -v`.
These tests cover exact values, label repair, idempotent replay, zero/deletion,
invalid values, and real PostgreSQL notification payloads.
