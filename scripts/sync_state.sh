#!/usr/bin/env bash

# Sync the local Structs DB block-by-block from a CometBFT RPC endpoint.
#
# Unlike update-cache (which snapshots current entity state via the LCD), this
# tool walks blocks in order and routes events directly to structs.* via
# in-process Go handlers (replacing the legacy cache.* SQL triggers).
#
# At startup the tool runs:
#   - read-only checks of the Sqitch-managed schema and writer grants
#   - doctor    (RPC node compatibility, trigger-vs-flag matrix, writer lock)
# then enters the ingest loop.
#
# Subcommands (default = ingest):
#   sync-state                  -- tip-follow ingest
#   sync-state ingest           -- explicit alias
#   sync-state bootstrap        -- operator-only schema setup, then exit
#   sync-state doctor           -- run all checks and exit
#   sync-state list-handlers    -- print the registered event handlers
#   sync-state verify           -- run data-quality checks, write a report
#   sync-state reprocess-errors -- replay unresolved handler_error_log rows
#   sync-state init-genesis     -- load genesis ledger credits
#   sync-state reconcile-current-block -- repair the exact indexed boundary
#   sync-state influence-refresh -- refresh bounded influence chart history (DB owner)
#
# Influence requires structs-pg influence-grass-20261111 before this writer.
# Exact raid/membership history starts at the verified cutover boundary. See
# sync-state/docs/influence-20261111.md for contest creation and recovery.
#
# Configuration (env vars; all optional):
#
#   --- RPC + DB ---
#   STRUCTS_RPC_URL           default http://structsd:26657
#   DATABASE_URL              default built from PG* env vars
#   PGSSLMODE                 default disable; set to require for the SSL listener
#   SYNC_STATE_DB_MAX_CONNS   default 4 (budget alongside update-cache + webapp)
#
#   --- ingest knobs ---
#   SYNC_START_HEIGHT         default 0 (resume after sync_state.sync_cursor,
#                              or node's earliest height on a new index).
#                              Cannot skip blocks after a saved cursor.
#                              Ignored (with a warning) when at or below the
#                              cursor unless SYNC_ALLOW_REPLAY=true.
#   SYNC_ALLOW_REPLAY         default false (true => allow re-ingesting heights
#                              already indexed; duplicates legacy ledger rows
#                              unless derived tables were cleared first)
#   SYNC_STOP_HEIGHT          default 0 (follow tip forever)
#   SYNC_BATCH_SIZE           default 200 (streaming fetch window)
#   SYNC_STATE_BULK_WINDOW    default 500 (blocks per catch-up transaction)
#   SYNC_STATE_STATEMENT_TIMEOUT       default 60s per streaming SQL statement
#   SYNC_STATE_BULK_STATEMENT_TIMEOUT  default 5m per bulk SQL statement
#   Testnet block 4796000 runs alone with the longer timeout. A streaming
#   timeout of 0 leaves the PostgreSQL session setting unchanged, including H.
#   SYNC_PARALLELISM          default 8
#   SYNC_POLL_INTERVAL        default 3s   (private RPC); 30s recommended for public RPC
#   SYNC_HTTP_TIMEOUT         default 30s
#   SYNC_HTTP_RETRIES         default 5
#   SYNC_LOG_EVERY            default 100
#   SYNC_SLOW_BLOCK_THRESHOLD default 500ms (phase timings; 0s disables)
#   SYNC_ONE_SHOT             default false (true => exit when caught up)
#
#   --- safety / ownership ---
#   SYNC_STATE_MIRROR_RAW         binary default true, guild Compose default
#                                    false (mirror raw rows to sync_state.raw_*)
#   SYNC_STATE_STRICT_UNKNOWN     default false (true => unknown composite_keys
#                                    are fatal; useful in CI)
#   SYNC_STATE_SKIP_DOCTOR        default false (skip RPC + trigger probes;
#                                    writer lock is always acquired)
#
#   --- LCD startup sweeps ---
#   At ingest startup, before the first block:
#   - structs.player.guild_rank is reconciled against the LCD player
#     snapshot (EventPlayer historically dropped guildRank).
#   - structs.planet_attribute is re-seeded from the LCD store (heals
#     missed EventPlanetAttribute ranges, e.g. ore-clock cutover).
#   Both are no-ops once in sync and degrade to a warning if the LCD
#   is unreachable.
#   SYNC_STATE_PLAYER_RANK_SWEEP         default true (false => skip)
#   SYNC_STATE_PLANET_ATTRIBUTE_SWEEP    default true (false => skip)
#   STRUCTS_API_URL               default http://structsd:1317 (LCD base;
#                                    shared with update-cache)
#   PAGE_LIMIT                    default 10000 (LCD pagination.limit per page)
#
# Upstream node requirements (verified by doctor):
#   app.toml      pruning = "nothing", min-retain-blocks = 0
#   config.toml   [storage] discard_abci_responses = false
#                 [tx_index] indexer = "kv"   (or "psql"; not "null")
#
# Extra args are passed through to the binary.

echo "Syncing Structs DB block-by-block from CometBFT RPC"
exec /usr/local/bin/sync-state "$@"
