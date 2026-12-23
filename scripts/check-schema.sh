#!/bin/sh
# Validate the schema bundled at build time without connecting to a database.
set -eu
cd "${1:?provide a structs-pg checkout}"
for change in v024-foundation v024-provider v024-depot v024-work v024-readiness \
              v024-depot-ledger v024-depot-history v024-signer-era v024-signer-context \
              v024-signer-depot v024-signer-markets v024-signer-gates v024-signer-registration v024-indexing \
              v024-staking-ledger v024-ledger-balances v024-gameplay v024-signer-recovery \
              v024-grid-history v024-validator-claims v024-reactor-readiness \
              v024-device-consent v024-webapp-reads v024-indexer-activity v024-indexer-runtime
do
    if ! grep -Eq "^${change}[[:space:]]" sqitch.plan; then
        echo "Schema is missing Sqitch change ${change}" >&2
        exit 1
    fi
    for action in deploy verify revert; do
        file="${action}/${change}.sql"
        if [ ! -s "${file}" ]; then
            echo "Schema is missing ${file}" >&2
            exit 1
        fi
    done
done
